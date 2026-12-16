package prepare

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"lukechampine.com/blake3"

	"github.com/stubbedev/treeman/internal/config"
	dbes "github.com/stubbedev/treeman/internal/db/es"
	dbmongo "github.com/stubbedev/treeman/internal/db/mongo"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	dbpostgres "github.com/stubbedev/treeman/internal/db/postgres"
	dbredis "github.com/stubbedev/treeman/internal/db/redis"
	dbs3 "github.com/stubbedev/treeman/internal/db/s3"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/gitcmd"
	"github.com/stubbedev/treeman/internal/migrations/runner"
	"github.com/stubbedev/treeman/internal/progress"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

// ─── engine-agnostic namespace adapter ──────────────────────────────
//
// A "namespace" is the unit a branch-scoped database swaps. For
// name-scoped engines (mysql/postgres/mongo) it's a database name; for
// prefix-scoped engines (redis/es) it's a key/index prefix. Every
// driver already exposes the four primitives below — the adapter just
// erases the name-vs-prefix distinction so the swap orchestrator is
// written once.

// nsDriver is the slice of an engine driver the swap lifecycle needs.
// Capture/Restore treat their SOURCE argument read-only and drop only
// the TARGET, so the active namespace is never lost without first being
// captured.
type nsDriver interface {
	Exists(ctx context.Context, ns string) (bool, error)
	Capture(ctx context.Context, active, durable string) error // active → durable
	Restore(ctx context.Context, durable, active string) error // durable → active (drops active first)
	// RestoreParent fills `active` from a parent LIVE namespace, excluding
	// anything that belongs to a deeper worktree namespace nested under the
	// parent prefix (`srcKeep`; nil = copy everything). Name-scoped engines
	// copy an EXACT database and ignore srcKeep; prefix-scoped engines need
	// it because a bare main-worktree parent prefix nests every sibling
	// worktree's `<prefix>_<slug>_*` data.
	RestoreParent(ctx context.Context, parent, active string, srcKeep func(string) bool) error
	Empty(ctx context.Context, active string) error // reset active to an empty, present namespace
	Drop(
		ctx context.Context,
		ns string,
	) error // remove the namespace entirely (EXACT for name-scoped; prefix for prefix-scoped)
	DropDurable(ctx context.Context, durable string) error
	// Watermark returns a sound, monotonic, per-namespace write-counter
	// token for `ns`. Unchanged between two calls ⇒ provably no writes to
	// `ns` in between (counters only increase, so a write can't hide). ""
	// means the engine exposes no sound cheap signal — the caller must NOT
	// skip a capture. Any probe error also returns "".
	Watermark(ctx context.Context, ns string) (string, error)
}

// bsScope distinguishes how an engine carves up isolation.
type bsScope int

const (
	scopeName   bsScope = iota // active namespace = rendered name_template (DB name)
	scopePrefix                // active namespace = rendered key_prefix (key/index prefix)
)

// branchEngine bundles a connected adapter with its scope so the
// orchestrator can resolve active + durable namespace names.
type branchEngine struct {
	drv        nsDriver
	scope      bsScope
	engine     string
	connection string
}

// durable derives the treeman-managed namespace that holds `branch`'s
// data for this `active` namespace. Deterministic (a hash of the pair),
// so the engine itself is the source of truth for "does this branch's
// copy exist" — no SQLite bookkeeping required. The marker prefix is
// disjoint from both the active namespace and the fingerprint-template
// namespace (`_tm_`/`tm_`) so a Capture/Restore drop never collides.
func (b *branchEngine) durable(active, branch string) string {
	h := bsHash(active + "|" + branch)
	switch {
	case b.scope == scopePrefix && b.engine == "redis":
		return "_tmbs:" + h + ":"
	case b.scope == scopePrefix && b.engine == "s3":
		// Durable is a sibling bucket. Bucket names are dns-safe: no `_`,
		// no leading/trailing hyphen — `tmbs-<16hex>` (21 chars) fits the
		// 3-63 lowercase rule.
		return "tmbs-" + h
	case b.scope == scopePrefix: // elasticsearch — index names can't start with `_`
		return "tmbs_" + h + "_"
	default:
		return "_tmbs_" + h
	}
}

// parentSeedHint appends actionable guidance to a parent-seed failure.
// Seeding a branch_scoped DB from its parent branch's LIVE database is
// a whole-database copy. Postgres implements that copy as
// `CREATE DATABASE … TEMPLATE parent`, which the server refuses while
// any other session is connected to `parent` ("is being accessed by
// other users") — the common case when the app or another worktree is
// pointed at the base-branch DB. Surface the fix rather than leaking the
// raw driver error.
func parentSeedHint(engine string, err error) string {
	if engine != "postgres" || err == nil {
		return ""
	}
	if strings.Contains(err.Error(), "being accessed by other users") {
		return " (postgres copies the parent db with CREATE DATABASE … TEMPLATE, " +
			"which fails while other sessions are connected to it — close connections " +
			"to the base-branch database, or set `dump.path` so seeding uses the dump instead)"
	}
	return ""
}

func bsHash(s string) string {
	sum := blake3.Sum256([]byte(s))
	const hexDigits = "0123456789abcdef"
	out := make([]byte, 0, 16)
	for _, b := range sum[:8] {
		out = append(out, hexDigits[b>>4], hexDigits[b&0x0f])
	}
	return string(out)
}

// ─── per-engine adapters ──────────────────────────────────────

// rowSampler is the optional nsDriver capability behind capture/restore
// verification (#41). RowCountSample picks a namespace's smallest
// non-empty tables (by catalog estimate) with their exact counts;
// RowCountsFor takes exact counts of NAMED tables in another namespace.
// Engines without it skip verification — the capability is opt-in per
// engine.
type rowSampler interface {
	RowCountSample(ctx context.Context, ns string) (map[string]int64, error)
	RowCountsFor(ctx context.Context, ns string, tables []string) (map[string]int64, error)
}

// captureVerified captures active → durable and VERIFIES the copy
// before the caller records it as the branch's durable: a copy that
// came back schema-only or partial (source sample non-empty, copy's
// counts zero) is dropped and reported as a failed capture. Without
// this, a capture that silently lost its rows — the #41 corruption,
// where a mysql durable held 244 tables and zero rows — became the
// branch's ONLY durable and every resume/seed propagated the empty DB.
func captureVerified(ctx context.Context, drv nsDriver, active, durable string) error {
	if err := captureRetrying(ctx, drv, active, durable); err != nil {
		return err
	}
	srcSample, ok := sampleRows(ctx, drv, active)
	if !ok {
		return nil
	}
	if !sampleHasRows(srcSample) {
		return nil // source itself has no rows — an empty copy is correct
	}
	if bad, why := sampleMissingRows(ctx, drv, durable, srcSample); bad {
		_ = drv.DropDurable(ctx, durable)
		return fmt.Errorf(
			"capture %s → %s verified EMPTY (%s) — dropped the bad copy instead of recording it; treat this as a capture failure and investigate the engine",
			active,
			durable,
			why,
		)
	}
	return nil
}

// sampleRows fetches a namespace's row-count sample when the driver
// supports it. ok=false (engine without the capability, or a probe
// error) means the caller must skip verification, not fail the capture.
func sampleRows(ctx context.Context, drv nsDriver, ns string) (map[string]int64, bool) {
	rs, ok := drv.(rowSampler)
	if !ok {
		return nil, false
	}
	sample, err := rs.RowCountSample(ctx, ns)
	if err != nil || len(sample) == 0 {
		return nil, false
	}
	return sample, true
}

func sampleHasRows(sample map[string]int64) bool {
	for _, n := range sample {
		if n > 0 {
			return true
		}
	}
	return false
}

// sampleMissingRows reports whether the copy's row counts contradict a
// non-empty source sample: any sampled table with zero rows in the copy
// proves the capture lost data (the source only grows during a copy, so
// a healthy copy has at least the sampled counts). The copy's tables
// are counted EXACTLY by name — the copy's own catalog estimates can
// be stale right after a clone, so they must not decide anything.
func sampleMissingRows(ctx context.Context, drv nsDriver, ns string, srcSample map[string]int64) (bool, string) {
	rs, ok := drv.(rowSampler)
	if !ok {
		return false, ""
	}
	tables := make([]string, 0, len(srcSample))
	for table, src := range srcSample {
		if src > 0 {
			tables = append(tables, table)
		}
	}
	if len(tables) == 0 {
		return false, ""
	}
	copyCounts, err := rs.RowCountsFor(ctx, ns, tables)
	if err != nil {
		return false, ""
	}
	for _, table := range tables {
		if copyCounts[table] == 0 {
			return true, fmt.Sprintf("table %q: source %d rows, copy 0", table, srcSample[table])
		}
	}
	return false, ""
}

type moveJournal = func(ctx context.Context, record []byte) error

type namespaceMover interface {
	Move(ctx context.Context, active, durable string, journal moveJournal) error
	RecoverMove(ctx context.Context, active string, record []byte) error
}

var (
	errMoveUnsupported = errors.New("the namespace cannot be moved, only copied")
	errMoveStranded    = errors.New("the data now lives in the durable copy, but the move did not finish")
)

// ─── per-engine adapters ────────────────────────────────────

type mysqlNS struct{ d *dbmysql.Driver }

func (a mysqlNS) Move(ctx context.Context, active, durable string, journal moveJournal) error {
	err := a.d.MoveDatabase(ctx, active, durable, journal)
	if errors.Is(err, dbmysql.ErrNotMovable) {
		return fmt.Errorf("%w: %w", errMoveUnsupported, err)
	}
	if e, ok := errors.AsType[*dbmysql.IncompleteMoveError](err); ok && e.At == e.To {
		return fmt.Errorf("%w: %w", errMoveStranded, err)
	}
	return err
}

func (a mysqlNS) RecoverMove(ctx context.Context, active string, record []byte) error {
	return a.d.RecoverMove(ctx, active, record)
}

func (a mysqlNS) Exists(ctx context.Context, ns string) (bool, error) {
	return a.d.DatabaseExists(ctx, ns)
}

func (a mysqlNS) Capture(ctx context.Context, active, durable string) error {
	return a.d.SnapshotCreate(ctx, active, durable)
}

func (a mysqlNS) Restore(ctx context.Context, durable, active string) error {
	return a.d.SnapshotRestore(ctx, durable, active)
}

func (a mysqlNS) RestoreParent(ctx context.Context, parent, active string, _ func(string) bool) error {
	return a.d.SnapshotRestore(ctx, parent, active)
}

func (a mysqlNS) Empty(ctx context.Context, active string) error {
	// EXACT drop, not DropMatching: a branch_scoped DB never fans out
	// into a clone family, and the active name (bare on the main
	// worktree) is a prefix of sibling worktrees' DBs.
	if err := a.d.DropDatabase(ctx, active); err != nil {
		return err
	}
	return a.d.EnsureDB(ctx, active)
}

func (a mysqlNS) Drop(ctx context.Context, ns string) error {
	return a.d.DropDatabase(ctx, ns)
}

func (a mysqlNS) DropDurable(ctx context.Context, durable string) error {
	return a.d.DropSnapshot(ctx, durable)
}

func (a mysqlNS) Watermark(ctx context.Context, ns string) (string, error) {
	// Per-database when performance_schema tracks table writes; else the
	// driver falls back to a server-wide counter (sound, coarser).
	return a.d.WriteWatermark(ctx, ns)
}

type postgresNS struct{ d *dbpostgres.Driver }

func (a postgresNS) Exists(ctx context.Context, ns string) (bool, error) {
	return a.d.DatabaseExists(ctx, ns)
}

func (a postgresNS) Capture(ctx context.Context, active, durable string) error {
	return a.d.SnapshotCreate(ctx, active, durable)
}

func (a postgresNS) Restore(ctx context.Context, durable, active string) error {
	return a.d.SnapshotRestore(ctx, durable, active)
}

func (a postgresNS) RestoreParent(ctx context.Context, parent, active string, _ func(string) bool) error {
	return a.d.SnapshotRestore(ctx, parent, active)
}

func (a postgresNS) Empty(ctx context.Context, active string) error {
	// EXACT drop, not DropMatching — see mysqlNS.Empty.
	if err := a.d.DropDatabase(ctx, active); err != nil {
		return err
	}
	return a.d.EnsureDB(ctx, active)
}

func (a postgresNS) Drop(ctx context.Context, ns string) error {
	return a.d.DropDatabase(ctx, ns)
}

func (a postgresNS) DropDurable(ctx context.Context, durable string) error {
	return a.d.DropSnapshot(ctx, durable)
}

func (a postgresNS) Watermark(ctx context.Context, ns string) (string, error) {
	return a.d.WriteWatermark(ctx, ns)
}

type mongoNS struct{ d *dbmongo.Driver }

func (a mongoNS) Exists(ctx context.Context, ns string) (bool, error) {
	return a.d.DatabaseExists(ctx, ns)
}

func (a mongoNS) Capture(ctx context.Context, active, durable string) error {
	return a.d.SnapshotCreate(ctx, active, durable)
}

func (a mongoNS) Restore(ctx context.Context, durable, active string) error {
	return a.d.SnapshotRestore(ctx, durable, active)
}

func (a mongoNS) RestoreParent(ctx context.Context, parent, active string, _ func(string) bool) error {
	return a.d.SnapshotRestore(ctx, parent, active)
}

func (a mongoNS) Empty(ctx context.Context, active string) error {
	// EXACT drop, not DropMatching — see mysqlNS.Empty. Mongo creates
	// databases lazily on first write, so a dropped name is "empty".
	return a.d.DropDatabase(ctx, active)
}

func (a mongoNS) Drop(ctx context.Context, ns string) error {
	return a.d.DropDatabase(ctx, ns)
}

func (a mongoNS) DropDurable(ctx context.Context, durable string) error {
	return a.d.DropSnapshot(ctx, durable)
}

func (a mongoNS) Watermark(ctx context.Context, ns string) (string, error) {
	// No sound, cheap, per-database write counter in mongo (opcounters
	// are server-wide and reset on restart; db.stats sizes can net to
	// zero after offsetting writes). Decline to skip captures.
	return "", nil
}

// redisNS adapts the Redis driver. `keep` plays the same sibling-
// exclusion role as esNS.keep (see its doc): on the main worktree the
// bare, slug-free active prefix is a prefix of every linked worktree's
// `<prefix>_<slug>_*` keys, so every op that enumerates or drops the
// active prefix must spare sibling-owned keys. nil = keep everything. The
// durable copy is hash-derived and never collides, so DropDurable stays
// unfiltered.
type redisNS struct {
	d    *dbredis.Driver
	keep func(string) bool
}

func (a redisNS) Exists(ctx context.Context, ns string) (bool, error) {
	return a.d.PrefixExistsFiltered(ctx, ns, a.keep)
}

func (a redisNS) Capture(ctx context.Context, active, durable string) error {
	return a.d.SnapshotCreateFiltered(ctx, active, durable, a.keep)
}

func (a redisNS) Restore(ctx context.Context, durable, active string) error {
	return a.d.SnapshotRestoreFiltered(ctx, durable, active, a.keep)
}

func (a redisNS) RestoreParent(ctx context.Context, parent, active string, srcKeep func(string) bool) error {
	return a.d.SnapshotRestoreSrcFiltered(ctx, parent, active, srcKeep, a.keep)
}

func (a redisNS) Empty(ctx context.Context, active string) error {
	_, err := a.d.DropPrefixFiltered(ctx, active, a.keep)
	return err
}

func (a redisNS) Drop(ctx context.Context, ns string) error {
	_, err := a.d.DropPrefixFiltered(ctx, ns, a.keep)
	return err
}

func (a redisNS) DropDurable(ctx context.Context, durable string) error {
	return a.d.DropSnapshot(ctx, durable)
}

func (a redisNS) Watermark(ctx context.Context, ns string) (string, error) {
	// No sound, cheap, per-prefix write counter in redis. Decline to
	// skip captures.
	return "", nil
}

// esNS adapts the Elasticsearch driver. `keep`, when non-nil, excludes
// indices owned by a sibling worktree's slug from every operation that
// enumerates or drops the active prefix. It is load-bearing on the main
// worktree, whose branch_scoped active prefix is bare (slug-free) and so
// is a prefix of every linked worktree's `<prefix>_<slug>_*` indices —
// without the filter, an Empty/Drop/Restore at the repo root would wipe
// sibling worktrees' live data and Exists would bleed into them. This is
// the prefix-engine analogue of mysql/postgres EXACT-name scoping. The
// durable copy is hash-derived and never collides, so DropDurable stays
// unfiltered.
type esNS struct {
	d    *dbes.Driver
	keep func(string) bool
}

func (a esNS) Exists(ctx context.Context, ns string) (bool, error) {
	m, err := a.d.ListMatching(ctx, ns)
	if err != nil {
		return false, err
	}
	for _, n := range m {
		if a.keep == nil || a.keep(n) {
			return true, nil
		}
	}
	return false, nil
}

func (a esNS) Capture(ctx context.Context, active, durable string) error {
	return a.d.SnapshotCreateFiltered(ctx, active, durable, a.keep)
}

func (a esNS) Restore(ctx context.Context, durable, active string) error {
	return a.d.SnapshotRestoreFiltered(ctx, durable, active, a.keep)
}

func (a esNS) RestoreParent(ctx context.Context, parent, active string, srcKeep func(string) bool) error {
	return a.d.SnapshotRestoreSrcFiltered(ctx, parent, active, srcKeep, a.keep)
}

func (a esNS) Empty(ctx context.Context, active string) error {
	_, err := a.d.DropMatchingFiltered(ctx, active, a.keep)
	return err
}

func (a esNS) Drop(ctx context.Context, ns string) error {
	_, err := a.d.DropMatchingFiltered(ctx, ns, a.keep)
	return err
}

func (a esNS) DropDurable(ctx context.Context, durable string) error {
	return a.d.DropSnapshot(ctx, durable)
}

func (a esNS) Watermark(ctx context.Context, ns string) (string, error) {
	// Filter to THIS worktree's indices: on a bare main-worktree prefix the
	// unfiltered sum would include sibling worktrees' writes and falsely
	// mark the active dirty.
	return a.d.WriteWatermarkFiltered(ctx, ns, a.keep)
}

// s3NS adapts the S3 driver. Unlike redis/es, S3 branch ops act on
// EXACT buckets (the active worktree bucket and a per-branch durable
// bucket are independent buckets), so there is no sibling-prefix
// nesting and no `keep` filter — S3 behaves like the name-scoped
// engines. Capture/Restore/RestoreParent all reduce to a whole-bucket
// server-side copy.
type s3NS struct{ d *dbs3.Driver }

func (a s3NS) Exists(ctx context.Context, ns string) (bool, error) {
	return a.d.BucketExists(ctx, ns)
}

func (a s3NS) Capture(ctx context.Context, active, durable string) error {
	return a.d.CopyBucket(ctx, active, durable)
}

func (a s3NS) Restore(ctx context.Context, durable, active string) error {
	return a.d.CopyBucket(ctx, durable, active)
}

func (a s3NS) RestoreParent(ctx context.Context, parent, active string, _ func(string) bool) error {
	return a.d.CopyBucket(ctx, parent, active)
}

func (a s3NS) Empty(ctx context.Context, active string) error {
	return a.d.Empty(ctx, active)
}

func (a s3NS) Drop(ctx context.Context, ns string) error {
	// EXACT bucket drop, not the prefix reap — a branch-scoped active
	// bucket name can be a prefix of sibling worktrees' buckets.
	return a.d.DropBucket(ctx, ns)
}

func (a s3NS) DropDurable(ctx context.Context, durable string) error {
	return a.d.DropBucket(ctx, durable)
}

func (a s3NS) Watermark(ctx context.Context, ns string) (string, error) {
	return a.d.WriteWatermark(ctx, ns)
}

// branchScopeFor reports the scope + canonical engine label for a
// configured engine, ok=false for unrecognised engines.
func branchScopeFor(eng string) (bsScope, string, bool) {
	fam, ok := engine.Canonical(eng)
	if !ok {
		return scopeName, eng, false
	}
	if fam.Scope() == engine.ScopePrefix {
		return scopePrefix, string(fam), true
	}
	return scopeName, string(fam), true
}

// siblingKeep returns a predicate that excludes names owned by another
// worktree's slug, or nil when there are no siblings (keep everything).
// Prefix-scoped adapters use it so a bare main-worktree active prefix
// never enumerates or drops sibling worktrees' `<prefix>_<slug>_*`
// namespace. Name-scoped engines ignore it (they drop EXACT names).
func siblingKeep(siblings []string) func(string) bool {
	if len(siblings) == 0 {
		return nil
	}
	return func(n string) bool { return !nameOwnedByOtherSlug(n, siblings) }
}

// connectBranchEngine dials `engine` and wraps it in a branchEngine.
// Used by `treeman db reset`, which connects fresh (the prepare path
// builds the adapter from its already-connected driver instead). The
// returned close func releases the connection.
//
// `siblings` are the other worktrees' slugs; for prefix-scoped engines
// they build the sibling-exclusion filter (see esNS.keep) so an op on a
// bare main-worktree active prefix spares sibling-owned indices/keys.
// Pass nil when the caller only touches hash-derived durable namespaces
// (reap, status), which never collide.
//
// Unrecognised engines return (nil, no-op, nil) so iteration over a
// mixed-engine config can skip non-participating entries quietly,
// BUT log a warning so a typo'd engine name doesn't disappear
// without a trace. Same observability principle as TeardownDatabases'
// unknown-engine arm.
func connectBranchEngine(
	ctx context.Context,
	cfg *config.Config,
	st *store.Store,
	eng string,
	connection string,
	siblings []string,
	minPhysicalCloneBytes *int64,
) (*branchEngine, func(), error) {
	be, closeEng, err := dialBranchEngine(ctx, cfg, st, eng, connection, siblings, minPhysicalCloneBytes)
	if be != nil {
		be.connection = connection
	}
	return be, closeEng, err
}

//nolint:cyclop // per-family dial dispatch; extracting each arm just relocates the branches
func dialBranchEngine(
	ctx context.Context,
	cfg *config.Config,
	st *store.Store,
	eng string,
	connection string,
	siblings []string,
	minPhysicalCloneBytes *int64,
) (*branchEngine, func(), error) {
	scope, label, ok := branchScopeFor(eng)
	if !ok {
		slog.Warn("connect branch engine: skipping unrecognised engine",
			"engine", eng, "allowed", engine.KnownList())
		return nil, func() {}, nil
	}
	switch label {
	case "mysql":
		mc, rerr := cfg.Connections.ResolveMysql(connection)
		if rerr != nil || mc == nil {
			return nil, func() {}, errors.New("connections.mysql not configured")
		}
		drv, err := dbmysql.Connect(ctx, *mc)
		if err != nil {
			return nil, func() {}, err
		}
		drv.SetPhysicalCloneMinBytes(minPhysicalCloneBytes)
		drv.RecordStagesIn(st.RestoreStageLedger(engine.FamilyMySQL))
		return &branchEngine{drv: mysqlNS{drv}, scope: scope, engine: label}, func() { _ = drv.Close() }, nil
	case "postgres":
		pc, rerr := cfg.Connections.ResolvePostgres(connection)
		if rerr != nil || pc == nil {
			return nil, func() {}, errors.New("connections.postgres not configured")
		}
		drv, err := dbpostgres.Connect(ctx, *pc)
		if err != nil {
			return nil, func() {}, err
		}
		return &branchEngine{drv: postgresNS{drv}, scope: scope, engine: label}, func() { _ = drv.Close() }, nil
	case "mongodb":
		mc, rerr := cfg.Connections.ResolveMongodb(connection)
		if rerr != nil || mc == nil {
			return nil, func() {}, errors.New("connections.mongodb not configured")
		}
		drv, err := dbmongo.Connect(ctx, *mc)
		if err != nil {
			return nil, func() {}, err
		}
		return &branchEngine{drv: mongoNS{drv}, scope: scope, engine: label}, func() { _ = drv.Close(ctx) }, nil
	case "redis":
		rc, rerr := cfg.Connections.ResolveRedis(connection)
		if rerr != nil || rc == nil {
			return nil, func() {}, errors.New("connections.redis not configured")
		}
		drv, err := dbredis.Connect(ctx, *rc)
		if err != nil {
			return nil, func() {}, err
		}
		return &branchEngine{
			drv:    redisNS{d: drv, keep: siblingKeep(siblings)},
			scope:  scope,
			engine: label,
		}, func() { _ = drv.Close() }, nil
	case "elasticsearch":
		ec, rerr := cfg.Connections.ResolveElasticsearch(connection)
		if rerr != nil || ec == nil {
			return nil, func() {}, errors.New("connections.elasticsearch not configured")
		}
		drv, err := dbes.Connect(ctx, *ec)
		if err != nil {
			return nil, func() {}, err
		}
		return &branchEngine{drv: esNS{d: drv, keep: siblingKeep(siblings)}, scope: scope, engine: label}, func() {}, nil
	case "s3":
		return connectS3Branch(ctx, cfg, scope, label)
	default:
		return nil, func() {}, nil
	}
}

// connectS3Branch dials S3 for the branch-swap lifecycle. Extracted from
// connectBranchEngine's switch to keep that function under the
// complexity gate. S3 ops are exact-bucket, so no sibling-keep filter
// (see s3NS).
func connectS3Branch(ctx context.Context, cfg *config.Config, scope bsScope, label string) (*branchEngine, func(), error) {
	if cfg.Connections.S3 == nil {
		return nil, func() {}, errors.New("connections.s3 not configured")
	}
	drv, err := dbs3.Connect(ctx, *cfg.Connections.S3)
	if err != nil {
		return nil, func() {}, err
	}
	return &branchEngine{drv: s3NS{drv}, scope: scope, engine: label}, func() {}, nil
}

// activeNamespace renders the branch-INDEPENDENT active namespace for a
// branch-scoped database: the DB name / key prefix the app connects to,
// which must stay stable as the branch changes underneath it. It keys
// off the worktree's registered slug (not the current branch) so an
// in-worktree `git checkout` doesn't rename the database, and a moved
// worktree keeps it (#238).
//
// For the main worktree the caller passes a `cfg`/`d` that already has
// the main_worktree overlay applied (a bare, slug-free template), so
// the rendered name is constant regardless of the slug.
func activeNamespace(d config.DatabaseConfig, scope bsScope, worktreeSlug string, redisDBRange slug.RedisDBRange) (string, error) {
	tmpl := d.NameTemplate
	if scope == scopePrefix {
		tmpl = d.KeyPrefix
	}
	return template.Render(tmpl, template.FromSlug(slug.Slug{Value: worktreeSlug}, redisDBRange))
}

// branchScopedArgs bundles the inputs to runBranchScoped. The adapter
// (`eng`) is built from the prepare path's already-connected driver, so
// no second connection is opened. `loadDump` is optional — engines
// without a static-dump path (e.g. redis) pass nil.
type branchScopedArgs struct {
	cfg          *config.Config
	d            config.DatabaseConfig
	dbIdx        int
	tplCtx       template.Context
	worktreePath string
	st           *store.Store
	repoID       int64
	worktreeID   int64
	inheritedEnv map[string]string

	// migrateFP is the content fingerprint of this database's migration
	// inputs (migrations + lockfile + commands + engine version), used to
	// skip a redundant migrate when a resumed branch's inputs are
	// unchanged since its durable copy was last migrated. Empty disables
	// the skip (always migrate) — the safe default for callers that don't
	// supply it.
	migrateFP string

	eng *branchEngine
	// loadDump loads one static fallback dump entry into the active
	// namespace. seedFresh calls it once per resolved dumpFile so the
	// per-entry SourceDB (mongo namespace remap) is honoured.
	loadDump func(ctx context.Context, active string, dump dumpFile) error
	// resolveParent, when non-nil, overrides the default git-upstream +
	// store base-branch resolver. Only tests set it; production leaves it
	// nil so `fill` uses resolveBaseSourceDB.
	resolveParent func(ctx context.Context, branch string) (string, bool, error)
	// resolveMainFn, when non-nil, overrides the main-worktree last-resort
	// seed resolver (mainWorktreeBaseDB). Only tests set it.
	resolveMainFn func(ctx context.Context, branch string) (string, bool, error)
	// resolveBaseBranchFn, when non-nil, overrides the git base-branch
	// resolver used by the durable-snapshot seed fallback. Only tests set
	// it; production leaves it nil so `baseBranchDurable` uses
	// resolveBaseBranch.
	resolveBaseBranchFn func(ctx context.Context, branch string) string
	// resolveDefaultBranchFn, when non-nil, overrides the origin/HEAD
	// default-branch resolver used by `adoptBranch`. Only tests set it.
	resolveDefaultBranchFn func(ctx context.Context) string
	// migrateFn, when non-nil, replaces the migrate step runner. Only
	// tests set it.
	migrateFn func(ctx context.Context, active string) error
}

// runBranchScoped is the unified swap lifecycle for one branch-scoped
// database. It runs on every prepare (create + HEAD-switch finalize):
//
//   - active doesn't exist → seed it (this branch's durable copy, else
//     the base branch's live data, else the base branch's durable
//     snapshot, else dump, else empty).
//   - active exists but unmarked → adopt: back it up as this branch's
//     durable copy, leave the data in place (first-enable / migrating
//     an existing DB into the branch-scoped world).
//   - active exists, marked for a DIFFERENT branch → SWAP: capture the
//     old branch's data into its durable copy, then fill active with
//     this branch's data (durable resume, else parent, else leave the
//     just-captured data as the branch point for a new branch).
//   - active exists, marked for THIS branch → no-op (just migrate).
//
// Migrate runs afterward (idempotent). The `seed:` step runs only when
// the active namespace was built empty/from-dump — never after a
// durable/parent restore, which would double-insert.
func runBranchScoped(ctx context.Context, a branchScopedArgs) (Outcome, error) {
	started := time.Now()
	active, err := activeNamespace(a.d, a.eng.scope, a.tplCtx.Slug, a.tplCtx.RedisDBRange)
	if err != nil {
		return Outcome{}, fmt.Errorf("render active namespace: %w", err)
	}
	branch, err := a.st.WorktreeBranch(ctx, a.worktreeID)
	if err != nil {
		return Outcome{}, fmt.Errorf("read the branch of worktree %d: %w", a.worktreeID, err)
	}
	if branch == "" {
		branch = "_detached"
	}

	old, hasOld, err := a.st.GetActiveBranch(ctx, a.worktreeID, active)
	if err != nil {
		return Outcome{}, err
	}
	exists, err := a.eng.drv.Exists(ctx, active)
	if err != nil {
		return Outcome{}, err
	}

	a.event(ctx, store.EvtPrepareStart, fmt.Sprintf("engine=%s active=%s branch=%s branch_scoped", a.eng.engine, active, branch), nil)

	builtEmpty := false
	var decision string
	switch {
	case !exists:
		// Fresh: nothing in the active slot. Seed this branch's data.
		builtEmpty, decision, err = a.seedFresh(ctx, active, branch)
		if err == nil {
			err = a.markActive(ctx, active, branch)
		}
		if err != nil {
			return Outcome{}, err
		}

	case !hasOld:
		// Active exists but treeman never recorded who owns it — adopt
		// the current contents. (First-enable on a pre-existing DB.)
		decision, err = a.adoptExisting(ctx, active, branch)
		if err == nil {
			err = a.markActive(ctx, active, branch)
		}
		if err != nil {
			return Outcome{}, err
		}

	case old != branch:
		// Branch switch. Preserve the OLD branch's data, then fill the
		// active slot with THIS branch's data.
		decision, err = a.swapBranch(ctx, active, old, branch)
		if err != nil {
			return Outcome{}, err
		}

	default:
		// old == branch: same branch already loaded. Nothing to swap, and
		// the marker already names it — rewriting it would reset the
		// clean bit that recordClean carries forward on a noop.
		decision = "noop"
	}

	migrated, builtEmpty, decision, err := a.migrateStep(ctx, active, branch, builtEmpty, decision)
	if err != nil {
		return Outcome{}, err
	}
	seeded := false
	if a.d.Seed != nil && builtEmpty {
		if err := a.runStep(ctx, runner.FromSeed(*a.d.Seed), active, "seed"); err != nil {
			return Outcome{}, err
		}
		seeded = true
	}

	// Lever-1 bookkeeping: record whether `active` now mirrors `branch`'s
	// durable copy so the next swap can skip a redundant capture.
	if err := a.recordClean(ctx, active, branch, decision, migrated, seeded); err != nil {
		return Outcome{}, err
	}

	ms := time.Since(started).Milliseconds()
	a.event(ctx, store.EvtPrepareEnd,
		fmt.Sprintf("branch_scoped decision=%s active=%s branch=%s duration=%dms", decision, active, branch, ms),
		map[string]string{"duration_ms": strconv.FormatInt(ms, 10), "decision": decision})

	return Outcome{Engine: a.eng.engine, SourceDB: active, Decision: decision}, nil
}

// seedFresh handles the `!exists` arm of runBranchScoped: the active
// slot is empty, so seed this branch's data (durable / live parent /
// base-branch durable snapshot via fill, else dump, else empty).
// Returns (builtEmpty, decision). Extracted verbatim from
// runBranchScoped's `case !exists` block.
func (a branchScopedArgs) seedFresh(ctx context.Context, active, branch string) (bool, string, error) {
	builtEmpty, src, err := a.seedFreshFrom(ctx, active, branch, true)
	if err != nil {
		return false, "", err
	}
	if err := a.inheritMigrated(ctx, active, branch, src); err != nil {
		return false, "", err
	}
	return builtEmpty, seedDecision(src.how), nil
}

func seedDecision(how string) string { return "seed:" + how }

// seedFreshFrom is seedFresh with the durable-resume source optional:
// useDurable=false skips this branch's own durable copy and seeds from
// the parent / base snapshot / dump / empty chain only.
func (a branchScopedArgs) seedFreshFrom(ctx context.Context, active, branch string, useDurable bool) (bool, fillSource, error) {
	src, filled, ferr := a.fill(ctx, active, branch, useDurable)
	if ferr != nil {
		return false, fillSource{}, ferr
	}
	if filled {
		return false, src, nil
	}
	if err := a.eng.drv.Empty(ctx, active); err != nil {
		return false, fillSource{}, fmt.Errorf("empty active %s: %w", active, err)
	}
	dumps, derr := dumpsReady(a.d.Dump, a.worktreePath)
	if derr != nil {
		return false, fillSource{}, derr
	}
	if len(dumps) == 0 || a.loadDump == nil {
		return true, fillSource{how: "empty"}, nil
	}
	for _, dr := range dumps {
		if err := a.loadDump(ctx, active, dr); err != nil {
			return false, fillSource{}, fmt.Errorf("load dump %s: %w", dr.Path, err)
		}
		progress.Report(ctx)
	}
	return true, fillSource{how: "dump"}, nil
}

type fillSource struct {
	how        string
	migratedFP string
}

func (a branchScopedArgs) inheritMigrated(ctx context.Context, active, branch string, src fillSource) error {
	if src.migratedFP == "" {
		return a.st.ClearBranchMigrated(ctx, a.worktreeID, active, branch)
	}
	if err := a.st.SetBranchMigrated(ctx, a.worktreeID, active, branch, src.migratedFP); err != nil {
		return fmt.Errorf("record the migrated fingerprint %s of %s (branch %q) inherited from its %s source: %w",
			src.migratedFP, active, branch, src.how, err)
	}
	return nil
}

func (a branchScopedArgs) liveSource(ctx context.Context, how, ns string) (fillSource, error) {
	fp, _, err := a.st.ActiveMigratedFP(ctx, a.repoID, ns)
	if err != nil {
		return fillSource{}, err
	}
	return fillSource{how: how, migratedFP: fp}, nil
}

// adoptExisting handles the `!hasOld` arm of runBranchScoped: the active
// namespace holds data treeman never recorded an owner for. Back it up as a
// durable copy and leave the data in place. The label the backup gets is
// `branch` for a linked worktree, the default branch for the main checkout
// — see adoptBranch.
func (a branchScopedArgs) adoptExisting(ctx context.Context, active, branch string) (string, error) {
	label, err := a.adoptBranch(ctx, branch)
	if err != nil {
		return "", err
	}
	if err := a.captureDurable(ctx, active, label); err != nil {
		return "", fmt.Errorf("adopt-capture %s: %w", active, err)
	}
	if label != branch {
		// The active slot mirrors durable(label), NOT durable(branch) — a
		// distinct decision keeps recordClean from marking it clean
		// against a durable copy that doesn't exist.
		return "adopt:" + label, nil
	}
	return "adopt", nil
}

// swapBranch handles the `old != branch` arm of runBranchScoped: a
// branch switch. It preserves the OLD branch's data into its durable
// copy, advances the marker, then fills the active slot with THIS
// branch's data. Returns the decision. Extracted verbatim from
// runBranchScoped's `case old != branch` block.
func (a branchScopedArgs) swapBranch(ctx context.Context, active, old, branch string) (string, error) {
	// Lever 1: skip capturing old → durable(old) when `active` provably
	// still mirrors that durable copy. Sound because the watermark is a
	// monotonic write counter — an unchanged value cannot hide a write.
	w := a.worktreeEngine()
	redundant, err := w.captureRedundant(ctx, active, old)
	if err != nil {
		return "", err
	}
	if redundant {
		w.captureSkipped(ctx, active, old)
	} else if err := a.captureDurable(ctx, active, old); err != nil {
		return "", fmt.Errorf("capture old branch %q: %w", old, err)
	}
	// Advance the marker to the NEW branch the instant old's data is
	// safe in its durable copy — BEFORE fill mutates the active slot.
	// If the daemon dies mid-fill, the next prepare sees old==branch
	// and takes the noop path instead of re-capturing the (now
	// new-branch) active back into durable(old) and clobbering it.
	// The trade-off is a possibly-stale active on crash, recoverable
	// with `treeman db reset`; no durable copy is ever destroyed.
	if err := a.st.SetActiveBranch(ctx, a.repoID, a.worktreeID, active, branch, a.eng.engine); err != nil {
		return "", fmt.Errorf("record active-branch marker (pre-fill): %w", err)
	}
	src, filled, ferr := a.fill(ctx, active, branch, true)
	if ferr != nil {
		return "", ferr
	}
	if !filled {
		// No durable copy and no resolvable parent: the data we just
		// captured (old branch's state) IS the branch point for a
		// new branch forked off old. Leave it in place.
		return "swap:branch-point", nil
	}
	if err := a.inheritMigrated(ctx, active, branch, src); err != nil {
		return "", err
	}
	return "swap:" + src.how, nil
}

// migrateNeeded reports whether the branch_scoped migrate step must run.
// It runs when the active namespace was just built empty/from-dump
// (builtEmpty), when no prior migrated-fingerprint is recorded for this
// branch (hasPrev=false), when the recorded fingerprint differs from the
// current inputs, or when the current fingerprint is empty (no inputs to
// trust). Otherwise the resumed durable copy is already at head — skip.
func migrateNeeded(builtEmpty, hasPrev bool, prevFP, curFP string) bool {
	if builtEmpty || curFP == "" || !hasPrev {
		return true
	}
	return prevFP != curFP
}

// captureSkippable reports whether the outgoing branch's capture can be
// safely skipped: `active` is known to mirror that branch's durable copy
// (prevClean), the durable copy still exists, and a freshly probed
// watermark is non-empty and equals the one recorded when the mirror was
// established (proving zero writes since). A "" watermark — an engine
// without a sound signal, or a probe error — is never skippable.
func captureSkippable(prevClean, durableExists bool, prevWM, curWM string) bool {
	return prevClean && durableExists && curWM != "" && curWM == prevWM
}

type worktreeEngine struct {
	eng        *branchEngine
	st         *store.Store
	repoID     int64
	worktreeID int64
}

func (a branchScopedArgs) worktreeEngine() worktreeEngine {
	return worktreeEngine{eng: a.eng, st: a.st, repoID: a.repoID, worktreeID: a.worktreeID}
}

// captureRedundant probes the live state to decide whether `active` may
// skip being captured into durable(old). Any probe error falls back to
// "not redundant" (capture), so a transient failure never risks data loss.
func (w worktreeEngine) captureRedundant(ctx context.Context, active, old string) (bool, error) {
	prevClean, prevWM, ok, err := w.st.GetActiveBranchClean(ctx, w.worktreeID, active)
	if err != nil {
		return false, fmt.Errorf("read the clean marker of %s: %w", active, err)
	}
	if !ok || !prevClean {
		return false, nil
	}
	dur := w.eng.durable(active, old)
	durExists, err := w.eng.drv.Exists(ctx, dur)
	if err == nil {
		var curWM string
		if curWM, err = w.eng.drv.Watermark(ctx, active); err == nil {
			return captureSkippable(prevClean, durExists, prevWM, curWM), nil
		}
	}
	w.writeEvent(ctx, store.LevelWarn, store.EvtBranchVerifyWarn,
		fmt.Sprintf("engine=%s active=%s branch=%s could not prove the capture redundant (%v); capturing", w.eng.engine, active, old, err),
		map[string]string{"durable": dur, "branch": old, "error": err.Error()})
	return false, nil
}

func (w worktreeEngine) captureSkipped(ctx context.Context, active, branch string) {
	w.writeEvent(ctx, store.LevelInfo, store.EvtBranchCaptureSkip,
		fmt.Sprintf("engine=%s active=%s branch=%s capture skipped (no writes since resume)", w.eng.engine, active, branch),
		map[string]string{"old_branch": branch})
}

func (w worktreeEngine) writeEvent(ctx context.Context, level, typ, msg string, extra map[string]string) {
	fields := map[string]string{"engine": w.eng.engine, "mode": "branch_scoped"}
	maps.Copy(fields, extra)
	_ = w.st.WriteEvent(ctx, level, typ, msg, w.repoID, w.worktreeID, "", 0, fields)
}

// recordClean writes the lever-1 bookkeeping at the end of a prepare:
// whether `active` currently mirrors `branch`'s durable copy, plus the
// watermark observed now. Clean is true only when the data came straight
// from a durable restore (resume) or an adopt with no migrate/seed/write
// since — and only when the engine exposes a sound watermark. A `noop`
// (same branch already loaded) carries the prior clean state forward iff
// the watermark is unchanged. Everything else is recorded dirty.
func (a branchScopedArgs) recordClean(ctx context.Context, active, branch, decision string, migrated, seeded bool) error {
	set := func(clean bool, watermark string) error {
		if err := a.st.SetActiveBranchClean(ctx, a.repoID, a.worktreeID, active, branch, a.eng.engine, clean, watermark); err != nil {
			return fmt.Errorf("record the clean marker of %s (branch %q): %w", active, branch, err)
		}
		return nil
	}
	if migrated || seeded {
		return set(false, "")
	}
	if decision == "noop" {
		prevClean, prevWM, ok, err := a.st.GetActiveBranchClean(ctx, a.worktreeID, active)
		if err != nil {
			return fmt.Errorf("read the clean marker of %s: %w", active, err)
		}
		if ok && prevClean {
			if w, werr := a.eng.drv.Watermark(ctx, active); werr == nil && w != "" && w == prevWM {
				return set(true, prevWM)
			}
		}
		return set(false, "")
	}
	if decision == "adopt" || isResume(decision) {
		if w, werr := a.eng.drv.Watermark(ctx, active); werr == nil && w != "" {
			return set(true, w)
		}
	}
	return set(false, "")
}

type fillStep func(ctx context.Context, active, branch string) (fillSource, bool, error)

// fill populates `active` with `branch`'s data. Order: the branch's own
// durable copy (resume) → the base branch's live namespace (seed from the
// upstream checkout) → the base branch's freshest durable SNAPSHOT (seed
// from a parked base, e.g. `develop` that lives only as a ref) → the main
// worktree's live namespace (parent-main; branch-agnostic last resort).
// filled=false means no source was available and the caller decides the
// fallback (empty). useDurable=false skips the resume source (see
// reseedPastDurable).
func (a branchScopedArgs) fill(ctx context.Context, active, branch string, useDurable bool) (fillSource, bool, error) {
	sources := []fillStep{a.fillFromParent, a.fillFromBaseSnapshot, a.fillFromMain}
	if useDurable {
		sources = append([]fillStep{a.fillFromResume}, sources...)
	}
	for _, source := range sources {
		src, filled, err := source(ctx, active, branch)
		if err != nil || filled {
			return src, filled, err
		}
	}
	return fillSource{}, false, nil
}

func (a branchScopedArgs) fillFromResume(ctx context.Context, active, branch string) (fillSource, bool, error) {
	resumed, err := a.resumeDurableVerified(ctx, active, branch)
	if err != nil || !resumed {
		return fillSource{}, false, err
	}
	fp, _, err := a.st.BranchDurableMigratedFP(ctx, a.repoID, a.eng.durable(active, branch))
	if err != nil {
		return fillSource{}, false, err
	}
	return fillSource{how: "resume", migratedFP: fp}, true, nil
}

func (a branchScopedArgs) fillFromParent(ctx context.Context, active, branch string) (fillSource, bool, error) {
	parent, ok, err := a.parentDB(ctx, branch)
	if err != nil || !ok {
		return fillSource{}, false, err
	}
	return a.fillFromLive(ctx, active, "parent", parent)
}

// The base branch's live DB is unavailable — its worktree was torn
// down, or the base (e.g. `develop`) exists only as a ref while the
// main checkout sits on another branch. Seed from the freshest durable
// SNAPSHOT of the base branch instead of cold-building an empty schema.
// migrate then applies only the new branch's own added migrations on
// top (incremental), so a branch off develop still inherits develop's
// data without a dump.
func (a branchScopedArgs) fillFromBaseSnapshot(ctx context.Context, active, branch string) (fillSource, bool, error) {
	snap, ok, err := a.baseBranchDurable(ctx, branch)
	if err != nil || !ok {
		return fillSource{}, false, err
	}
	if err := a.eng.drv.Restore(ctx, snap.DurableName, active); err != nil {
		return fillSource{}, false, fmt.Errorf("seed %q from base branch %q durable snapshot %q: %w",
			active, snap.Branch, snap.DurableName, err)
	}
	if err := a.st.TouchBranchDurable(ctx, a.repoID, snap.DurableName); err != nil {
		return fillSource{}, false, fmt.Errorf("record use of durable %q: %w", snap.DurableName, err)
	}
	return fillSource{how: "parent-snapshot", migratedFP: snap.MigratedFP}, true, nil
}

// Last resort: the main worktree's live DB. It holds whatever branch
// the repo root is on, so it ranks below the base's own snapshot.
func (a branchScopedArgs) fillFromMain(ctx context.Context, active, branch string) (fillSource, bool, error) {
	mainDB, ok, err := a.mainFallbackDB(ctx, branch)
	if err != nil || !ok {
		return fillSource{}, false, err
	}
	return a.fillFromLive(ctx, active, "parent-main", mainDB)
}

func (a branchScopedArgs) fillFromLive(ctx context.Context, active, how, ns string) (fillSource, bool, error) {
	if ns == "" || ns == active {
		return fillSource{}, false, nil
	}
	if exists, _ := a.eng.drv.Exists(ctx, ns); !exists {
		return fillSource{}, false, nil
	}
	src, err := a.liveSource(ctx, how, ns)
	if err != nil {
		return fillSource{}, false, err
	}
	if err := a.seedParentVerified(ctx, ns, active); err != nil {
		return fillSource{}, false, err
	}
	return src, true, nil
}

// resumeDurableVerified restores `branch`'s durable copy into `active`
// and reports whether the resume stands. A durable that holds only a
// schema (the #41 corruption: the copy silently lost every row) must
// not be resumed — its empty DB would propagate to this worktree and
// every child seeded from it. Such a durable is dropped (namespace +
// tracking row) and false is returned so fill falls through to parent
// seeding. Verification is best-effort: engines without row-count
// samples always resume.
func (a branchScopedArgs) resumeDurableVerified(ctx context.Context, active, branch string) (bool, error) {
	dur := a.eng.durable(active, branch)
	if ok, _ := a.eng.drv.Exists(ctx, dur); !ok {
		return false, nil
	}
	if err := retryTransient(ctx, func() error { return a.eng.drv.Restore(ctx, dur, active) }); err != nil {
		// A broken restore must not fail the whole prepare — the parent
		// and snapshot paths below may still fill the namespace.
		a.event(ctx, store.EvtBranchVerifyWarn,
			fmt.Sprintf("restore durable %s failed (%v); trying parent seeding", dur, err),
			map[string]string{"durable": dur, "branch": branch})
		return false, nil
	}
	srcSample, ok := sampleRows(ctx, a.eng.drv, dur)
	if !ok || !sampleHasRows(srcSample) {
		return true, nil
	}
	bad, why := sampleMissingRows(ctx, a.eng.drv, active, srcSample)
	if !bad {
		return true, nil
	}
	a.event(ctx, store.EvtBranchVerifyWarn,
		fmt.Sprintf("durable %s for branch %q verified EMPTY (%s) — dropping it and falling back to parent seeding", dur, branch, why),
		map[string]string{"durable": dur, "branch": branch})
	if err := a.dropTrackedDurable(ctx, dur, branch); err != nil {
		return false, err
	}
	return false, nil
}

func (a branchScopedArgs) dropTrackedDurable(ctx context.Context, dur, branch string) error {
	if err := a.eng.drv.DropDurable(ctx, dur); err != nil {
		a.warn(ctx, store.EvtBranchVerifyWarn,
			fmt.Sprintf("drop durable %s for branch %q failed (%v); its tracking row stays so the reapers retry it", dur, branch, err),
			map[string]string{"durable": dur, "branch": branch, "error": err.Error()})
		return nil
	}
	if err := a.st.DeleteBranchDurable(ctx, a.repoID, dur); err != nil {
		return fmt.Errorf("forget dropped durable %q: %w", dur, err)
	}
	return nil
}

// seedParentVerified copies the parent branch's live namespace into
// `active` and REFUSES to hand back a schema-only copy when the parent
// has rows (#41): an empty copy would seed the branch with nothing.
func (a branchScopedArgs) seedParentVerified(ctx context.Context, parent, active string) error {
	keep, err := a.parentSourceKeep(ctx, parent)
	if err != nil {
		return err
	}
	if err := retryTransient(ctx, func() error { return a.eng.drv.RestoreParent(ctx, parent, active, keep) }); err != nil {
		return fmt.Errorf("seed %q from parent branch's live db %q: %w%s",
			active, parent, err, parentSeedHint(a.eng.engine, err))
	}
	srcSample, ok := sampleRows(ctx, a.eng.drv, parent)
	if !ok || !sampleHasRows(srcSample) {
		return nil
	}
	bad, why := sampleMissingRows(ctx, a.eng.drv, active, srcSample)
	if !bad {
		return nil
	}
	a.event(ctx, store.EvtBranchVerifyWarn,
		fmt.Sprintf("parent seed %q → %q came back EMPTY (%s) — refusing to use it", parent, active, why),
		map[string]string{"parent": parent})
	return fmt.Errorf(
		"parent seed %q produced an empty database (%s) — the copy lost its rows; re-run after investigating the engine",
		parent, why)
}

// adoptBranch returns the branch label the adopt arm hangs the FIRST
// durable copy on. For a linked worktree that's the checked-out branch.
// The MAIN checkout is special: its pre-existing active namespace holds
// the shared base dataset — it predates durable copies entirely — not the
// work of whatever feature branch happens to be checked out when durable
// copies get switched on. Labelling it with that feature branch is what we
// must avoid: the base data becomes the feature's durable copy, both
// reapers drop it once the branch is gone, and the default branch is left
// with no durable copy to resume — so switching to it keeps whatever the
// feature left behind instead of the base data.
//
// Labelling it with the default branch instead means the feature keeps the
// live active namespace it is already using, and the first switch to the
// default branch restores the base dataset it was captured from.
//
// Returns `branch` unchanged when this isn't the main worktree, when the
// default branch is already checked out, or when the default branch can't
// be resolved to a LOCAL ref — ReapOrphanDurables drops any durable whose
// branch isn't a local ref, so a fabricated label would be reaped.
func (a branchScopedArgs) adoptBranch(ctx context.Context, branch string) (string, error) {
	row, err := a.st.LookupMainWorktree(ctx, a.repoID)
	if err != nil {
		return "", fmt.Errorf("look up the main worktree of repo %d: %w", a.repoID, err)
	}
	if row.ID == 0 || row.ID != a.worktreeID {
		return branch, nil
	}
	def := a.defaultBranch(ctx, row.Path)
	if def == "" || def == branch {
		return branch, nil
	}
	return def, nil
}

// defaultBranch resolves the repo's default branch from origin/HEAD in the
// main checkout, requiring a matching local ref. Tests inject
// resolveDefaultBranchFn; production leaves it nil.
func (a branchScopedArgs) defaultBranch(ctx context.Context, mainPath string) string {
	if a.resolveDefaultBranchFn != nil {
		return a.resolveDefaultBranchFn(ctx)
	}
	if mainPath == "" {
		return ""
	}
	ref, err := gitcmd.String(ctx, mainPath, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil || ref == "" {
		return ""
	}
	def := gitcmd.StripRemotePrefix(ctx, mainPath, ref)
	if def == "" || !gitcmd.Exists(ctx, mainPath, "refs/heads/"+def) {
		return ""
	}
	return def
}

// baseBranchName resolves the local branch the new worktree's branch_scoped
// seed should inherit from (e.g. `develop`). Tests override via
// resolveBaseBranchFn; production uses the git-upstream + main-worktree
// resolver shared with resolveBaseSourceDB.
func (a branchScopedArgs) baseBranchName(ctx context.Context, branch string) (string, error) {
	if a.resolveBaseBranchFn != nil {
		return a.resolveBaseBranchFn(ctx, branch), nil
	}
	repoRoot, err := a.repoPath(ctx)
	if err != nil {
		return "", err
	}
	return resolveBaseBranch(ctx, a.st, repoRoot, a.repoID, branch)
}

// baseBranchDurable finds the freshest existing durable snapshot of the base
// branch for THIS logical database (databases[dbIdx]), to seed a branch
// forked off it when the base branch's LIVE database isn't available to
// copy. It scopes candidates to dbIdx by forward-computing, for every
// worktree (and the main overlay), the durable name that branch would carry
// — `durable(active, base)` — so durables of sibling databases that merely
// share a name prefix (e.g. the test DB) are never matched. Among existing
// candidates it picks the most-recently-used. Not found when no base
// branch resolves or no snapshot exists.
func (a branchScopedArgs) baseBranchDurable(ctx context.Context, branch string) (store.BranchDurableRow, bool, error) {
	base, err := a.baseBranchName(ctx, branch)
	if err != nil {
		return store.BranchDurableRow{}, false, err
	}
	if base == "" || base == branch {
		return store.BranchDurableRow{}, false, nil
	}
	rows, err := a.st.ListWorktreesForRepo(ctx, a.repoID)
	if err != nil {
		return store.BranchDurableRow{}, false, fmt.Errorf("list the worktrees of repo %d: %w", a.repoID, err)
	}
	mainCfg := *a.cfg
	config.ApplyMainWorktreeOverlay(&mainCfg)
	candidates := map[string]struct{}{}
	for _, wt := range rows {
		// Deleted worktrees stay in the scan: teardown keeps branch
		// durables alive precisely so a later worktree can seed from
		// them, and their stored path still renders the active name the
		// durable was hashed under.
		dbForWt := a.d
		if wt.IsMain && a.dbIdx < len(mainCfg.Databases) {
			dbForWt = mainCfg.Databases[a.dbIdx]
		}
		act, aerr := activeNamespace(dbForWt, a.eng.scope, wt.Slug, a.cfg.RedisDBRange())
		if aerr != nil {
			continue
		}
		candidates[a.eng.durable(act, base)] = struct{}{}
	}
	if len(candidates) == 0 {
		return store.BranchDurableRow{}, false, nil
	}
	durs, err := a.st.ListBranchDurables(ctx, a.repoID)
	if err != nil {
		return store.BranchDurableRow{}, false, fmt.Errorf("list the durable copies of repo %d: %w", a.repoID, err)
	}
	var best store.BranchDurableRow
	found := false
	for _, d := range durs {
		if d.Engine != a.eng.engine || d.Branch != base {
			continue
		}
		if _, ok := candidates[d.DurableName]; !ok {
			continue
		}
		if found && d.LastUsedAt <= best.LastUsedAt {
			continue
		}
		if ex, _ := a.eng.drv.Exists(ctx, d.DurableName); !ex {
			continue
		}
		best, found = d, true
	}
	return best, found, nil
}

// parentSourceKeep returns a predicate excluding keys/indices that belong
// to a worktree namespace nested STRICTLY under `parent`, so a parent-seed
// copies only the parent worktree's OWN data. It matters when `parent` is a
// bare main-worktree prefix (a prefix of every linked worktree's
// `<prefix>_<slug>_*` data); without it a feature branch would be seeded
// with every sibling worktree's data too. Returns nil for name-scoped
// engines (exact-db copy, no nesting) or when nothing nests under `parent`.
func (a branchScopedArgs) parentSourceKeep(ctx context.Context, parent string) (func(string) bool, error) {
	if a.eng.scope != scopePrefix {
		return nil, nil
	}
	wts, err := a.st.ListWorktreesForRepo(ctx, a.repoID)
	if err != nil {
		return nil, fmt.Errorf("list the worktrees of repo %d to scope the parent seed from %q: %w", a.repoID, parent, err)
	}
	mainCfg := *a.cfg
	config.ApplyMainWorktreeOverlay(&mainCfg)
	var deeper []string
	for _, wt := range wts {
		if wt.Deleted {
			continue
		}
		dbForWt := a.d
		if wt.IsMain && a.dbIdx < len(mainCfg.Databases) {
			dbForWt = mainCfg.Databases[a.dbIdx]
		}
		p, perr := activeNamespace(dbForWt, a.eng.scope, wt.Slug, a.cfg.RedisDBRange())
		if perr != nil || p == parent || !strings.HasPrefix(p, parent) {
			continue
		}
		deeper = append(deeper, p)
	}
	if len(deeper) == 0 {
		return nil, nil
	}
	return func(name string) bool {
		for _, p := range deeper {
			if strings.HasPrefix(name, p) {
				return false
			}
		}
		return true
	}, nil
}

func (a branchScopedArgs) repoPath(ctx context.Context) (string, error) {
	p, err := a.st.RepoPath(ctx, a.repoID)
	if err != nil {
		return "", fmt.Errorf("read the path of repo %d: %w", a.repoID, err)
	}
	return p, nil
}

// markActive records `branch` as the owner of `active`. Seed and adopt
// call it after filling; swapBranch advances the marker itself before
// its fill (crash safety), and a noop already has it.
func (a branchScopedArgs) markActive(ctx context.Context, active, branch string) error {
	if err := a.st.SetActiveBranch(ctx, a.repoID, a.worktreeID, active, branch, a.eng.engine); err != nil {
		return fmt.Errorf("record active-branch marker: %w", err)
	}
	return nil
}

// parentDB resolves the live database to seed `branch` from. Production
// uses the git-upstream + store resolver; tests inject `resolveParent` to
// drive `fill`'s parent path deterministically without a git repo.
func (a branchScopedArgs) parentDB(ctx context.Context, branch string) (string, bool, error) {
	if a.resolveParent != nil {
		return a.resolveParent(ctx, branch)
	}
	repoRoot, err := a.repoPath(ctx)
	if err != nil {
		return "", false, err
	}
	return resolveBaseSourceDB(ctx, a.st, a.cfg, repoRoot, a.repoID, a.dbIdx, a.eng.scope, branch)
}

// mainFallbackDB resolves the main worktree's live database as fill's
// last-resort seed source. Tests that inject resolveParent own the
// whole live-source resolution, so the production fallback is skipped
// for them unless resolveMainFn is also set.
func (a branchScopedArgs) mainFallbackDB(ctx context.Context, branch string) (string, bool, error) {
	if a.resolveMainFn != nil {
		return a.resolveMainFn(ctx, branch)
	}
	if a.resolveParent != nil {
		return "", false, nil
	}
	repoRoot, err := a.repoPath(ctx)
	if err != nil {
		return "", false, err
	}
	return mainWorktreeBaseDB(ctx, a.st, a.cfg, repoRoot, a.repoID, a.dbIdx, a.eng.scope, branch)
}

// migrateStep runs the branch_scoped migrate when migrateNeeded says so
// and records the migrated fingerprint. A failure on a just-resumed
// durable falls back to reseedPastDurable, which can change builtEmpty
// and the decision; both are returned alongside whether a migrate ran.
func (a branchScopedArgs) migrateStep(
	ctx context.Context,
	active, branch string,
	builtEmpty bool,
	decision string,
) (bool, bool, string, error) {
	if a.d.Migrate == nil {
		return false, builtEmpty, decision, nil
	}
	prevFP, hasPrev, err := a.st.GetBranchMigrated(ctx, a.worktreeID, active, branch)
	if err != nil {
		return false, builtEmpty, decision, fmt.Errorf("read the migrated fingerprint of %s (branch %q): %w", active, branch, err)
	}
	if !migrateNeeded(builtEmpty, hasPrev, prevFP, a.migrateFP) {
		a.event(ctx, store.EvtMigrateSkip,
			fmt.Sprintf("engine=%s active=%s branch=%s migrate skipped (inputs unchanged)", a.eng.engine, active, branch),
			map[string]string{"fingerprint": a.migrateFP})
		return false, builtEmpty, decision, nil
	}
	if err := a.migrate(ctx, active); err != nil {
		// A migrate whose command did not resolve never touched the
		// data: neither the durable nor the database is at fault, so
		// re-seeding would discard the branch's data and the reset hint
		// would point the user at the wrong fix.
		if runner.IsCommandNotFound(err) {
			return false, builtEmpty, decision, err
		}
		// Only a migrate that genuinely failed on just-resumed data
		// indicts the durable. An abort (teardown, watchdog) or a dropped
		// engine connection says nothing about it, and re-seeding on one
		// could discard the branch's data over a blip.
		if !isResume(decision) || isCancellation(err) || isTransientConn(err) {
			return false, builtEmpty, decision, fmt.Errorf("%w%s", err, resetHint(a.eng.engine))
		}
		builtEmpty, decision, err = a.reseedPastDurable(ctx, active, branch, err)
		if err != nil {
			return false, builtEmpty, decision, fmt.Errorf("%w%s", err, resetHint(a.eng.engine))
		}
	}
	// Record the fingerprint only when we have one; an empty
	// fingerprint can never be matched, so the next prepare
	// re-migrates (correct — we couldn't prove it was at head).
	if a.migrateFP != "" {
		if err := a.st.SetBranchMigrated(ctx, a.worktreeID, active, branch, a.migrateFP); err != nil {
			a.warn(
				ctx,
				store.EvtMigrateSkip,
				fmt.Sprintf(
					"engine=%s active=%s branch=%s migrated, but recording its fingerprint failed (%v); the next prepare migrates again",
					a.eng.engine,
					active,
					branch,
					err,
				),
				map[string]string{"fingerprint": a.migrateFP, "error": err.Error()},
			)
		}
	}
	return true, builtEmpty, decision, nil
}

// migrate runs the database's migrate step against `active`. Tests set
// migrateFn to drive migrate outcomes without a real runner.
func (a branchScopedArgs) migrate(ctx context.Context, active string) error {
	if a.migrateFn != nil {
		return a.migrateFn(ctx, active)
	}
	return a.runStep(ctx, runner.FromMigrate(*a.d.Migrate), active, "migrate")
}

// reseedPastDurable recovers from a migrate that failed on a freshly
// resumed durable copy (#119). A durable whose schema and migrations
// ledger disagree (e.g. a truncated ledger over a full schema) fails the
// same way on every retry, and recovery keeps the durable, so the
// worktree could never prepare again without a manual `db reset`.
//
// The active namespace is re-seeded WITHOUT the durable
// (parent → base snapshot → dump → empty), then migrated again. Only
// when that second migrate succeeds is the durable proven to be the
// culprit and dropped, so the next fill cannot resume it. When the
// second migrate also fails, the migrations themselves are broken: the
// durable is kept and the second error returned. Returns the new
// (builtEmpty, decision).
func (a branchScopedArgs) reseedPastDurable(ctx context.Context, active, branch string, cause error) (bool, string, error) {
	dur := a.eng.durable(active, branch)
	a.event(ctx, store.EvtBranchVerifyWarn,
		fmt.Sprintf("migrate on resumed durable %s for branch %q failed; re-seeding %s without it", dur, branch, active),
		map[string]string{"durable": dur, "branch": branch, "error": cause.Error()})
	// No Drop first: every fill primitive (Restore, RestoreParent, Empty)
	// resets its target per the nsDriver contract.
	builtEmpty, src, err := a.seedFreshFrom(ctx, active, branch, false)
	if err != nil {
		return false, "", fmt.Errorf("%w (re-seed without durable: %w)", cause, err)
	}
	seeded := seedDecision(src.how)
	if err := a.migrate(ctx, active); err != nil {
		return false, "", err
	}
	if err := a.dropTrackedDurable(ctx, dur, branch); err != nil {
		return false, "", err
	}
	a.event(ctx, store.EvtBranchVerifyWarn,
		fmt.Sprintf("dropped durable %s for branch %q: it failed to migrate, %s migrated cleanly after %s", dur, branch, active, seeded),
		map[string]string{"durable": dur, "branch": branch})
	return builtEmpty, "re" + seeded, nil
}

// isResume reports whether a runBranchScoped decision filled the active
// namespace from this branch's own durable copy (seed:resume /
// swap:resume).
func isResume(decision string) bool { return strings.HasSuffix(decision, ":resume") }

// resetHint names the manual escape hatch for a branch_scoped migrate
// failure the automatic re-seed could not fix.
func resetHint(engine string) string {
	return fmt.Sprintf(
		"\nhint: if this branch's %s database is stale or corrupt, `treeman db reset --engine %s` re-seeds it from the parent branch",
		engine,
		engine,
	)
}

func (a branchScopedArgs) runStep(ctx context.Context, spec runner.Spec, active, label string) error {
	progress.Report(ctx)
	defer progress.Report(ctx)
	spec = spec.WithLogPath(runnerLogPath(a.worktreePath, a.eng.engine, label, active))
	out, err := runner.Run(ctx, spec, a.worktreePath, active, a.tplCtx, a.inheritedEnv)
	if err != nil {
		return fmt.Errorf("%s %s: %w", label, active, err)
	}
	if out.ExitCode != 0 {
		emitRunnerError(ctx, a.st, a.repoID, a.worktreeID, a.eng.engine, active, label, out)
		return &runner.StepError{Label: label, Target: active, Outcome: out}
	}
	return nil
}

func (a branchScopedArgs) event(ctx context.Context, typ, msg string, extra map[string]string) {
	a.writeEvent(ctx, store.LevelInfo, typ, msg, extra)
}

func (a branchScopedArgs) warn(ctx context.Context, typ, msg string, extra map[string]string) {
	a.writeEvent(ctx, store.LevelWarn, typ, msg, extra)
}

func (a branchScopedArgs) writeEvent(ctx context.Context, level, typ, msg string, extra map[string]string) {
	a.worktreeEngine().writeEvent(ctx, level, typ, msg, extra)
}

// captureDurable captures `active` into `branch`'s durable copy and records
// the durable in SQLite so the orphan sweep can later drop it by name. The
// tracking-row write is best-effort: a failure must not fail the prepare —
// the durable still exists, and the legacy forward-hash reaper still covers
// branches deleted while their worktree is live.
func (a branchScopedArgs) captureDurable(ctx context.Context, active, branch string) error {
	return captureTracked(ctx, a.eng, a.st, store.BranchDurableRow{
		RepoID:      a.repoID,
		WorktreeID:  a.worktreeID,
		Engine:      a.eng.engine,
		DBKey:       active,
		Branch:      branch,
		DurableName: a.eng.durable(active, branch),
	}, captureVerified)
}

func withMigratedFP(ctx context.Context, st *store.Store, row store.BranchDurableRow) (store.BranchDurableRow, error) {
	fp, _, err := st.GetBranchMigrated(ctx, row.WorktreeID, row.DBKey, row.Branch)
	if err != nil {
		return row, fmt.Errorf("read the migrated fingerprint of %s (branch %q) before capturing it into %s: %w",
			row.DBKey, row.Branch, row.DurableName, err)
	}
	row.MigratedFP = fp
	return row, nil
}

func captureTracked(
	ctx context.Context,
	eng *branchEngine,
	st *store.Store,
	row store.BranchDurableRow,
	capture func(ctx context.Context, drv nsDriver, active, durable string) error,
) error {
	fam, ok := engine.Canonical(eng.engine)
	if !ok {
		return fmt.Errorf("capture %s into %s: unknown engine %q", row.DBKey, row.DurableName, eng.engine)
	}
	end, err := st.BeginPendingCreate(ctx, store.PendingCreate{
		Kind: store.PendingDurable, Engine: fam, Connection: eng.connection, Name: row.DurableName,
	})
	if err != nil {
		return err
	}
	defer end()
	if row, err = withMigratedFP(ctx, st, row); err != nil {
		return err
	}
	if err := capture(ctx, eng.drv, row.DBKey, row.DurableName); err != nil {
		return err
	}
	if err := st.RecordBranchDurable(ctx, row, eng.connection); err != nil {
		return fmt.Errorf("record durable %q of branch %q: %w", row.DurableName, row.Branch, err)
	}
	return nil
}

func (w worktreeEngine) preserveOnTeardown(ctx context.Context, active string) (bool, error) {
	branch, ok, err := w.st.GetActiveBranch(ctx, w.worktreeID, active)
	if err != nil || !ok || branch == "" {
		return false, err
	}
	exists, err := w.eng.drv.Exists(ctx, active)
	if err != nil || !exists {
		return false, err
	}
	redundant, err := w.captureRedundant(ctx, active, branch)
	if err != nil {
		return false, err
	}
	if redundant {
		w.captureSkipped(ctx, active, branch)
		return false, nil
	}
	row := store.BranchDurableRow{
		RepoID:      w.repoID,
		WorktreeID:  w.worktreeID,
		Engine:      w.eng.engine,
		DBKey:       active,
		Branch:      branch,
		DurableName: w.eng.durable(active, branch),
	}
	if mover, ok := w.eng.drv.(namespaceMover); ok {
		moved, err := w.moveTracked(ctx, mover, row)
		if !errors.Is(err, errMoveUnsupported) {
			return moved, err
		}
		w.writeEvent(ctx, store.LevelInfo, store.EvtBranchVerifyWarn,
			fmt.Sprintf("engine=%s active=%s branch=%s cannot be moved (%v); copying it instead", w.eng.engine, active, branch, err),
			map[string]string{"durable": row.DurableName, "branch": branch, "error": err.Error()})
	}
	return false, captureTracked(ctx, w.eng, w.st, row, captureVerified)
}

func (w worktreeEngine) moveTracked(ctx context.Context, mover namespaceMover, row store.BranchDurableRow) (bool, error) {
	fam, ok := engine.Canonical(w.eng.engine)
	if !ok {
		return false, fmt.Errorf("move %s into %s: unknown engine %q", row.DBKey, row.DurableName, w.eng.engine)
	}
	pending := store.PendingCreate{Kind: store.PendingMove, Engine: fam, Connection: w.eng.connection, Name: row.DBKey}
	end, err := w.st.BeginPendingCreate(ctx, pending)
	if err != nil {
		return false, err
	}
	defer end()
	final, err := withMigratedFP(ctx, w.st, row)
	if err != nil {
		return false, err
	}
	if err := w.st.RecordBranchDurable(ctx, row, w.eng.connection); err != nil {
		return false, fmt.Errorf("record durable %q of branch %q before moving into it: %w", row.DurableName, row.Branch, err)
	}
	srcSample, sampled := sampleRows(ctx, w.eng.drv, row.DBKey)
	journal := func(ctx context.Context, record []byte) error {
		return w.st.SetPendingDetail(ctx, pending, record)
	}
	if err := mover.Move(ctx, row.DBKey, row.DurableName, journal); err != nil {
		if errors.Is(err, errMoveUnsupported) {
			return false, errors.Join(err, w.st.ClearPendingCreate(ctx, pending))
		}
		return errors.Is(err, errMoveStranded), err
	}
	if err := w.st.RecordBranchDurable(ctx, final, w.eng.connection); err != nil {
		return true, fmt.Errorf("record the migrated fingerprint of the moved durable %q: %w", row.DurableName, err)
	}
	if sampled && sampleHasRows(srcSample) {
		if bad, why := sampleMissingRows(ctx, w.eng.drv, row.DurableName, srcSample); bad {
			return true, fmt.Errorf("move %s → %s verified EMPTY (%s); kept it as the only copy of the data, investigate the engine",
				row.DBKey, row.DurableName, why)
		}
	}
	return true, w.st.ClearPendingCreate(ctx, pending)
}

// teardownBranchScoped handles `wt delete` for one branch_scoped
// database. It captures the active namespace into the current branch's
// durable copy (so a re-created worktree at the same path resumes),
// then drops the active namespace. Durable per-branch copies are
// intentionally KEPT — they're the whole point of "lives on". Resolves
// the active namespace from the worktree PATH (branch-independent), so
// it drops the same name the swap lifecycle created regardless of which
// branch the worktree currently sits on.
func teardownBranchScoped(
	ctx context.Context,
	cfg *config.Config,
	d config.DatabaseConfig,
	sl slug.Slug,
	repoID, worktreeID int64,
	st *store.Store,
) error {
	scope, _, ok := branchScopeFor(d.Engine)
	if !ok {
		return nil
	}
	active, err := activeNamespace(d, scope, sl.Value, cfg.RedisDBRange())
	if err != nil {
		return err
	}
	others, serr := siblingSlugs(ctx, st, repoID, worktreeID)
	if serr != nil {
		return serr
	}
	eng, closeEng, cerr := connectBranchEngine(
		ctx,
		cfg,
		st,
		d.Engine,
		d.Connection,
		others,
		d.PhysicalCloneMinBytes,
	)
	if cerr != nil {
		return cerr
	}
	if eng == nil {
		return nil
	}
	defer closeEng()
	return teardownActive(ctx, worktreeEngine{eng: eng, st: st, repoID: repoID, worktreeID: worktreeID}, active)
}

func teardownActive(ctx context.Context, w worktreeEngine, active string) error {
	moved, capErr := w.preserveOnTeardown(ctx, active)
	if capErr != nil {
		w.writeEvent(ctx, store.LevelError, store.EvtBranchCaptureError,
			fmt.Sprintf("%s: capture of %s before teardown failed (moved=%t): %v", w.eng.engine, active, moved, capErr),
			map[string]string{"active": active, "error": capErr.Error()})
		if !moved {
			return fmt.Errorf("capture %s into its durable copy before dropping it: %w", active, capErr)
		}
		return errors.Join(
			fmt.Errorf("move %s into its durable copy: %w", active, capErr),
			clearActiveMarkers(ctx, w.st, w.worktreeID, active))
	}
	verb := "moved"
	if !moved {
		verb = "dropped"
		if err := w.eng.drv.Drop(ctx, active); err != nil {
			return err
		}
	}
	if err := clearActiveMarkers(ctx, w.st, w.worktreeID, active); err != nil {
		return err
	}
	w.writeEvent(ctx, store.LevelInfo, store.EvtDBDrop,
		fmt.Sprintf("%s: %s active %s (branch_scoped; durable copies kept)", w.eng.engine, verb, active),
		map[string]string{"active": active})
	return nil
}

// ResetBranchScoped drops the current branch's durable copy AND clears
// the active-branch marker for every branch_scoped database, so the
// next prepare re-seeds the active namespace from the live parent
// branch. It holds the worktree's prepare lock so no prepare captures
// or restores those databases while they are dropped. `engineFilter`
// (lowercased) restricts the reset to one engine when non-empty.
// ResetAndReseed also re-seeds them under the same lock.
func ResetBranchScoped(
	ctx context.Context,
	cfg *config.Config,
	worktreePath string,
	sl slug.Slug,
	repoID, worktreeID int64,
	st *store.Store,
	engineFilter string,
) error {
	ctx, unlock, err := lockPrepare(ctx, st, worktreePath, repoID, worktreeID)
	if err != nil {
		return err
	}
	defer unlock()
	return resetBranchScoped(ctx, cfg, sl, repoID, worktreeID, st, engineFilterLabel(engineFilter))
}

// engineFilterLabel canonicalizes an engine filter so `--engine mysql`
// also matches a database declared as `mariadb`/`tidb`, `--engine
// postgres` matches `postgresql`, etc. Empty stays empty (no filter).
func engineFilterLabel(engineFilter string) string {
	if fam, ok := engine.Canonical(engineFilter); ok {
		return string(fam)
	}
	return engineFilter
}

// branchScopedTarget reports whether d is a branch_scoped database of a
// known engine that filterLabel (canonical, empty for all) selects, and
// its scope.
func branchScopedTarget(d config.DatabaseConfig, filterLabel string) (bsScope, bool) {
	if !d.BranchScoped {
		return scopeName, false
	}
	scope, label, ok := branchScopeFor(d.Engine)
	if !ok || (filterLabel != "" && label != filterLabel) {
		return scopeName, false
	}
	return scope, true
}

// resetBranchScoped is ResetBranchScoped's body; the caller holds the
// worktree's prepare lock.
func resetBranchScoped(
	ctx context.Context,
	cfg *config.Config,
	sl slug.Slug,
	repoID, worktreeID int64,
	st *store.Store,
	filterLabel string,
) error {
	if err := requireSetup(ctx, st, worktreeID); err != nil {
		return err
	}
	for _, d := range cfg.Databases {
		scope, ok := branchScopedTarget(d, filterLabel)
		if !ok {
			continue
		}
		active, err := activeNamespace(d, scope, sl.Value, cfg.RedisDBRange())
		if err != nil {
			return fmt.Errorf("render active namespace for %s: %w", d.Engine, err)
		}
		others, serr := siblingSlugs(ctx, st, repoID, worktreeID)
		if serr != nil {
			return serr
		}
		eng, closeEng, cerr := connectBranchEngine(
			ctx,
			cfg,
			st,
			d.Engine,
			d.Connection,
			others,
			d.PhysicalCloneMinBytes,
		)
		if cerr != nil {
			return cerr
		}
		if eng == nil {
			continue
		}
		rerr := resetActiveNamespace(ctx, eng, st, repoID, worktreeID, active)
		closeEng()
		if rerr != nil {
			return rerr
		}
		_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtDBReset,
			fmt.Sprintf("%s: cleared active %s + durable copy", d.Engine, active),
			repoID, worktreeID, "", 0, map[string]string{"engine": d.Engine, "active": active})
	}
	return nil
}

// resetActiveNamespace drops the current branch's durable copy and the
// active namespace itself, then clears the active-branch marker.
//
// Dropping (NOT emptying) the active namespace is deliberate and load-
// bearing: the follow-up prepare must observe a NON-EXISTENT active slot
// so its seed path (`!exists` → fill from durable/parent) fires. Emptying
// would leave a present-but-empty namespace, which prepare then treats as
// an unmarked existing DB and "adopts" as-is — leaving the database empty
// instead of re-seeded from the live parent. For name-scoped engines
// (MySQL/Postgres) `Empty` recreates the database, so that adopt-empty
// outcome was a silent data bug; `Drop` keeps reset reseeding correctly
// across all engines.
func resetActiveNamespace(ctx context.Context, eng *branchEngine, st *store.Store, repoID, worktreeID int64, active string) error {
	// Drop the durable copy for whatever branch currently owns the active
	// slot (so a re-seed can't restore the stale copy).
	branch, has, err := st.GetActiveBranch(ctx, worktreeID, active)
	if err != nil {
		return fmt.Errorf("read the active-branch marker of %s: %w", active, err)
	}
	if has && branch != "" {
		dur := eng.durable(active, branch)
		if err := eng.drv.DropDurable(ctx, dur); err != nil {
			return fmt.Errorf("drop the durable %s of branch %q: %w", dur, branch, err)
		}
		if err := st.DeleteBranchDurable(ctx, repoID, dur); err != nil {
			return fmt.Errorf("forget dropped durable %q: %w", dur, err)
		}
	}
	if err := eng.drv.Drop(ctx, active); err != nil {
		return err
	}
	return clearActiveMarkers(ctx, st, worktreeID, active)
}

func clearActiveMarkers(ctx context.Context, st *store.Store, worktreeID int64, active string) error {
	if err := st.ClearBranchMigratedForKey(ctx, worktreeID, active); err != nil {
		return fmt.Errorf("clear the migrated fingerprint of %s: %w", active, err)
	}
	if err := st.ClearActiveBranch(ctx, worktreeID, active); err != nil {
		return fmt.Errorf("clear the active-branch marker of %s: %w", active, err)
	}
	return nil
}

// BranchScopedSave reports one database handled by SaveBranchScoped.
type BranchScopedSave struct {
	Engine string `json:"engine"`
	Active string `json:"active"`
	// Branch is the branch whose durable copy was refreshed (the marker
	// owner). Empty when the save was skipped before marker resolution.
	Branch  string `json:"branch,omitempty"`
	Durable string `json:"durable,omitempty"`
	// Skipped carries the reason when no capture ran (no marker, active
	// missing, or provably unchanged since the last capture).
	Skipped string `json:"skipped,omitempty"`
}

// SaveBranchScoped captures every branch_scoped active namespace into the
// CURRENT branch's durable copy without a branch switch — the capture
// half of swapBranch as a manual checkpoint. Backs `treeman db save`.
// Other branches' durable copies are untouched. It holds the
// worktree's prepare lock, so it never captures a namespace a branch
// switch is restoring. `engineFilter` (lowercased) restricts the save
// to one engine family when non-empty.
func SaveBranchScoped(
	ctx context.Context,
	cfg *config.Config,
	worktreePath string,
	sl slug.Slug,
	repoID, worktreeID int64,
	st *store.Store,
	engineFilter string,
) ([]BranchScopedSave, error) {
	ctx, unlock, err := lockPrepare(ctx, st, worktreePath, repoID, worktreeID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	filterLabel := engineFilterLabel(engineFilter)
	var saves []BranchScopedSave
	for _, d := range cfg.Databases {
		scope, ok := branchScopedTarget(d, filterLabel)
		if !ok {
			continue
		}
		active, err := activeNamespace(d, scope, sl.Value, cfg.RedisDBRange())
		if err != nil {
			return saves, fmt.Errorf("render active namespace for %s: %w", d.Engine, err)
		}
		others, serr := siblingSlugs(ctx, st, repoID, worktreeID)
		if serr != nil {
			return saves, serr
		}
		eng, closeEng, cerr := connectBranchEngine(
			ctx,
			cfg,
			st,
			d.Engine,
			d.Connection,
			others,
			d.PhysicalCloneMinBytes,
		)
		if cerr != nil {
			return saves, cerr
		}
		if eng == nil {
			continue
		}
		s, serr := saveActiveNamespace(ctx, worktreeEngine{eng: eng, st: st, repoID: repoID, worktreeID: worktreeID}, active)
		closeEng()
		if serr != nil {
			return saves, serr
		}
		saves = append(saves, s)
		if s.Skipped == "" {
			_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtDBSave,
				fmt.Sprintf("%s: captured active %s into durable copy for %s", d.Engine, active, s.Branch),
				repoID, worktreeID, "", 0,
				map[string]string{"engine": d.Engine, "active": active, "branch": s.Branch, "durable": s.Durable})
		}
	}
	return saves, nil
}

// saveActiveNamespace captures one active namespace into its marker
// branch's durable copy. Reuses swapBranch's capture-skip lever: when the
// active provably still mirrors the durable (unchanged watermark), the
// capture is skipped rather than re-copied.
func saveActiveNamespace(ctx context.Context, w worktreeEngine, active string) (BranchScopedSave, error) {
	out := BranchScopedSave{Engine: w.eng.engine, Active: active}
	branch, ok, err := w.st.GetActiveBranch(ctx, w.worktreeID, active)
	if err != nil {
		return out, err
	}
	if !ok || branch == "" {
		out.Skipped = "no active-branch marker — nothing owns this namespace yet (run prepare first)"
		return out, nil
	}
	out.Branch = branch
	exists, err := w.eng.drv.Exists(ctx, active)
	if err != nil {
		return out, err
	}
	if !exists {
		out.Skipped = "active namespace does not exist"
		return out, nil
	}
	dur := w.eng.durable(active, branch)
	out.Durable = dur
	redundant, err := w.captureRedundant(ctx, active, branch)
	if err != nil {
		return out, err
	}
	if redundant {
		out.Skipped = "unchanged since last capture (watermark match)"
		return out, nil
	}
	if err := captureTracked(ctx, w.eng, w.st, store.BranchDurableRow{
		RepoID:      w.repoID,
		WorktreeID:  w.worktreeID,
		Engine:      w.eng.engine,
		DBKey:       active,
		Branch:      branch,
		DurableName: dur,
	}, func(ctx context.Context, drv nsDriver, active, durable string) error {
		if err := captureRetrying(ctx, drv, active, durable); err != nil {
			return fmt.Errorf("capture %s into durable copy for %q: %w", active, branch, err)
		}
		return nil
	}); err != nil {
		return out, err
	}
	if wm, werr := w.eng.drv.Watermark(ctx, active); werr == nil && wm != "" {
		if err := w.st.SetActiveBranchClean(ctx, w.repoID, w.worktreeID, active, branch, w.eng.engine, true, wm); err != nil {
			return out, fmt.Errorf("record the clean marker of %s (branch %q): %w", active, branch, err)
		}
	}
	return out, nil
}

// BranchScopedDB reports the swap state of one branch_scoped database.
type BranchScopedDB struct {
	Engine string `json:"engine"`
	// Active is the rendered active namespace (DB name / key prefix) the
	// app connects to — stable across branch switches.
	Active string `json:"active"`
	// ActiveBranch is the branch whose data currently occupies Active
	// (the marker). Empty when nothing has been swapped in yet.
	ActiveBranch string `json:"active_branch,omitempty"`
	// ResumableBranches are the local git branches that have a durable
	// copy for this database — switching to one resumes its preserved
	// data instead of re-seeding from the parent.
	ResumableBranches []string `json:"resumable_branches"`
}

// BranchScopedStatus inspects every branch_scoped database for a worktree
// and reports, per DB: the active namespace, which branch currently
// occupies it (the marker), and which local git branches have a durable
// copy a swap could resume from. Durable copies aren't tracked in SQLite
// — their names are deterministic — so this probes the engine for the
// durable of each local branch. `cfg` must already have the main-worktree
// overlay applied (callers route through wt.ResolveIdentity) so the
// active namespace renders the same name the swap lifecycle created.
func BranchScopedStatus(
	ctx context.Context,
	cfg *config.Config,
	repoRoot string,
	sl slug.Slug,
	worktreeID int64,
	st *store.Store,
) ([]BranchScopedDB, error) {
	out := []BranchScopedDB{}
	if !slices.ContainsFunc(cfg.Databases, func(d config.DatabaseConfig) bool { return d.BranchScoped }) {
		return out, nil
	}
	heads, err := gitcmd.LocalBranches(ctx, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("inspect the branch-scoped databases of %s: %w", repoRoot, err)
	}
	branches := slices.Sorted(maps.Keys(heads))
	for _, d := range cfg.Databases {
		if !d.BranchScoped {
			continue
		}
		scope, _, ok := branchScopeFor(d.Engine)
		if !ok {
			continue
		}
		active, err := activeNamespace(d, scope, sl.Value, cfg.RedisDBRange())
		if err != nil {
			return nil, fmt.Errorf("render active namespace for %s: %w", d.Engine, err)
		}
		// Status only probes hash-derived durable namespaces (and reads the
		// marker), never enumerates or drops the active prefix — so no
		// sibling filter is needed.
		eng, closeEng, cerr := connectBranchEngine(ctx, cfg, st, d.Engine, d.Connection, nil, d.PhysicalCloneMinBytes)
		if cerr != nil {
			return nil, cerr
		}
		if eng == nil {
			continue
		}
		activeBranch, _, err := st.GetActiveBranch(ctx, worktreeID, active)
		if err != nil {
			closeEng()
			return nil, fmt.Errorf("read the active-branch marker of %s: %w", active, err)
		}
		resumable := []string{}
		for _, b := range branches {
			exists, perr := eng.drv.Exists(ctx, eng.durable(active, b))
			if perr != nil {
				continue
			}
			if exists {
				resumable = append(resumable, b)
			}
		}
		closeEng()
		out = append(out, BranchScopedDB{
			Engine:            eng.engine,
			Active:            active,
			ActiveBranch:      activeBranch,
			ResumableBranches: resumable,
		})
	}
	return out, nil
}
