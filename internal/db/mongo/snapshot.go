// Snapshot primitives for the MongoDB driver. Mirrors the MySQL +
// Postgres `SnapshotCreate` / `SnapshotRestore` shape so the prepare
// orchestrator can treat Mongo with the same cache-hit / cold-build
// flow.
//
// Implementation: per-collection `$out` aggregation copies documents
// to the destination database; index definitions are then copied via
// listIndexes + createIndexes. No subprocess dependencies on
// mongodump / mongorestore — all wire-level work goes through the
// existing v2 driver.

package mongo

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"golang.org/x/sync/errgroup"

	"github.com/stubbedev/treeman/internal/db/adapter"
)

// EngineVersion returns the buildInfo.version field for the
// connected cluster — used in the snapshot fingerprint so a server
// upgrade invalidates cached templates.
func (d *Driver) EngineVersion(ctx context.Context) (string, error) {
	res := d.Client.Database("admin").RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}})
	if err := res.Err(); err != nil {
		return "", err
	}
	var out struct {
		Version string `bson:"version"`
	}
	if err := res.Decode(&out); err != nil {
		return "", err
	}
	return out.Version, nil
}

// DatabaseExists reports whether `name` is in the cluster's database
// list. Used by the cache-hit path to confirm a cached template DB
// is still live in mongo (the SQLite snapshot row only proves it was
// created at some point, not that it still exists).
func (d *Driver) DatabaseExists(ctx context.Context, name string) (bool, error) {
	names, err := d.Client.ListDatabaseNames(ctx, bson.D{{Key: "name", Value: name}})
	if err != nil {
		return false, err
	}
	if slices.Contains(names, name) {
		return true, nil
	}
	return false, nil
}

// SnapshotCreate copies every collection (data + indexes) from
// `source` into a freshly-created `template` database. Idempotent —
// pre-existing `template` is dropped first. Index creation is best-
// effort: if the underlying collection had ad-hoc indexes that the
// destination already auto-creates (e.g. `_id_`), the duplicate-key
// is swallowed.
func (d *Driver) SnapshotCreate(ctx context.Context, source, template string) error {
	if source == template {
		return fmt.Errorf("snapshot create: source and template must differ (%q)", source)
	}
	if err := d.Client.Database(template).Drop(ctx); err != nil {
		return fmt.Errorf("drop template %s: %w", template, err)
	}
	return d.cloneDatabase(ctx, source, template)
}

// SnapshotRestore copies `template` → `target`. Idempotent: any
// pre-existing target is dropped first. Mirrors SnapshotCreate in
// the opposite direction.
func (d *Driver) SnapshotRestore(ctx context.Context, template, target string) error {
	if template == target {
		return fmt.Errorf("snapshot restore: template and target must differ (%q)", template)
	}
	if err := d.Client.Database(target).Drop(ctx); err != nil {
		return fmt.Errorf("drop target %s: %w", target, err)
	}
	return d.cloneDatabase(ctx, template, target)
}

// DropSnapshot drops the named template database. Used by the
// snapshot GC sweep. Also reaps the cached dump archive (best-effort).
func (d *Driver) DropSnapshot(ctx context.Context, template string) error {
	archiveErr := d.dropArchive(ctx, template)
	if err := d.Client.Database(template).Drop(ctx); err != nil {
		return errors.Join(fmt.Errorf("drop template %s: %w", template, err), archiveErr)
	}
	return archiveErr
}

// DropDatabase drops EXACTLY the named database — never a prefix match.
// Unlike DropMatching (which reaps every db whose name starts with the
// given prefix), this touches only the single name given. branch_scoped
// teardown/reset/empty must use it so dropping a bare active namespace
// can't take out sibling worktrees' prefixed databases.
func (d *Driver) DropDatabase(ctx context.Context, name string) error {
	return d.Client.Database(name).Drop(ctx)
}

// DropDatabases drops exactly the named databases, a bounded few at a
// time and each admitted by admit, and returns the ones it dropped.
func (d *Driver) DropDatabases(ctx context.Context, names []string, admit adapter.Gate) ([]string, error) {
	return adapter.DropEach(ctx, names, adapter.DropLimit, admit, d.DropDatabase)
}

// cloneViaOut is the wire-protocol clone — the fallback cloneDatabase
// uses when the in-container mongodump/mongorestore tools aren't
// available (see dumprestore.go). Lists source collections, fans out the
// per-collection $out clones (limit 6 — same as DropMatching), copies
// indexes.
func (d *Driver) cloneViaOut(ctx context.Context, source, dest string) error {
	srcDB := d.Client.Database(source)
	colls, err := srcDB.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		return fmt.Errorf("list collections in %s: %w", source, err)
	}
	if len(colls) == 0 {
		// Empty source — create the dest database by inserting +
		// dropping a sentinel doc. Mongo doesn't have an explicit
		// "create database" op; lazy creation on first write is
		// the documented pattern.
		sentinel := d.Client.Database(dest).Collection("_treeman_init")
		if _, err := sentinel.InsertOne(ctx, bson.D{{Key: "_treeman", Value: 1}}); err != nil {
			return fmt.Errorf("seed empty dest %s: %w", dest, err)
		}
		if err := sentinel.Drop(ctx); err != nil {
			return fmt.Errorf("drop the seed collection from empty dest %s: %w", dest, err)
		}
		return nil
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(6)
	for _, coll := range colls {
		g.Go(func() error {
			return d.cloneCollection(gctx, source, dest, coll)
		})
	}
	return g.Wait()
}

// cloneCollection copies one collection's documents (via `$out`) and
// then its index definitions (via listIndexes + createIndexes).
// `$out` already creates the destination collection; index creation
// then layers user-defined indexes on top.
func (d *Driver) cloneCollection(ctx context.Context, source, dest, coll string) error {
	srcDB := d.Client.Database(source)
	pipeline := mongo.Pipeline{
		bson.D{{
			Key: "$out", Value: bson.D{
				{Key: "db", Value: dest},
				{Key: "coll", Value: coll},
			},
		}},
	}
	cur, err := srcDB.Collection(coll).Aggregate(ctx, pipeline)
	if err != nil {
		return fmt.Errorf("$out %s.%s → %s.%s: %w", source, coll, dest, coll, err)
	}
	if err := cur.Close(ctx); err != nil {
		return fmt.Errorf("close $out cursor for %s.%s: %w", source, coll, err)
	}
	return copyIndexes(ctx, srcDB.Collection(coll), d.Client.Database(dest).Collection(coll))
}

// copyIndexes replays the source's listIndexes specs onto the
// destination through a raw createIndexes command. Each spec is kept as
// listed — partialFilterExpression, expireAfterSeconds of any numeric
// type, collation, text weights and every other option — minus `ns`,
// the bookkeeping field older servers report and createIndexes refuses.
// Whitelisting options by Go type dropped whatever didn't match: under
// the v2 driver nested documents decode as bson.D, so a partial unique
// index came back as a full unique one. `_id_` exists on every new
// collection and is skipped.
func copyIndexes(ctx context.Context, src, dst *mongo.Collection) error {
	cur, err := src.Indexes().List(ctx)
	if err != nil {
		return fmt.Errorf("list indexes: %w", err)
	}
	defer func() { _ = cur.Close(ctx) }()

	var specs bson.A
	for cur.Next(ctx) {
		var spec bson.D
		if err := cur.Decode(&spec); err != nil {
			return fmt.Errorf("decode index: %w", err)
		}
		if indexName(spec) == "_id_" {
			continue
		}
		specs = append(specs, slices.DeleteFunc(spec, func(e bson.E) bool { return e.Key == "ns" }))
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("list indexes: %w", err)
	}
	if len(specs) == 0 {
		return nil
	}
	cmd := bson.D{{Key: "createIndexes", Value: dst.Name()}, {Key: "indexes", Value: specs}}
	if err := dst.Database().RunCommand(ctx, cmd).Err(); err != nil && !isIndexConflict(err) {
		return fmt.Errorf("createIndexes on %s: %w", dst.Name(), err)
	}
	return nil
}

func indexName(spec bson.D) string {
	for _, e := range spec {
		if e.Key == "name" {
			name, _ := e.Value.(string)
			return name
		}
	}
	return ""
}

// isIndexConflict reports whether `err` is the "index already
// exists with the same name and options" CommandError code 85.
func isIndexConflict(err error) bool {
	if ce, ok := errors.AsType[mongo.CommandError](err); ok {
		return ce.Code == 85 || ce.Code == 86 // IndexOptionsConflict / IndexKeySpecsConflict
	}
	return false
}
