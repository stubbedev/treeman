package prepare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/container_ip"
	"github.com/stubbedev/treeman/internal/db/dump_load"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/db/mysql/ephemeral"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/migrations/runner"
	"github.com/stubbedev/treeman/internal/run_id"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

const ephemeralSlug = "treeman_ephemeral"

type ephemeralArgs struct {
	d            config.StoreConfig
	storeID      string
	tplCtx       template.Context
	worktreePath string
	st           *store.Store
	repoID       int64
	worktreeID   int64
	inheritedEnv map[string]string
	shared       *dbmysql.Driver
	conn         config.MysqlConn
	sourceDB     string
	version      string
	key          snapshot.Key
	inputs       map[string]store.InputVector
}

func (a ephemeralArgs) event(ctx context.Context, level, kind, msg string, payload map[string]string) {
	_ = a.st.WriteEvent(ctx, level, kind, msg, a.repoID, a.worktreeID, "", 0, payload)
}

// linkedWorktree reports whether worktreeID is a linked worktree rather
// than a repo's main checkout. Without a store or a worktree there is
// none, so every store is served by its configured connection.
func linkedWorktree(ctx context.Context, st *store.Store, worktreeID int64) (bool, error) {
	if st == nil || worktreeID <= 0 {
		return false, nil
	}
	isMain, err := st.WorktreeIsMain(ctx, worktreeID)
	if err != nil {
		return false, err
	}
	return !isMain, nil
}

// privateStoresLinked reports whether worktreeID is a linked worktree,
// reading it only when cfg declares a `server: private` store: for the
// others it makes no difference.
func privateStoresLinked(ctx context.Context, cfg *config.Config, st *store.Store, worktreeID int64) (bool, error) {
	for _, d := range cfg.Stores {
		if d.Server == config.ServerPrivate {
			return linkedWorktree(ctx, st, worktreeID)
		}
	}
	return false, nil
}

// servedPrivately reports whether a private server serves store d of
// a worktree: a `server: private` store of a linked worktree. The main
// checkout's files are never patched, so it keeps the shared server.
func servedPrivately(linked bool, d config.StoreConfig) bool {
	return linked && d.Server == config.ServerPrivate
}

// privatelyServed is servedPrivately for worktreeID, which it reads
// only for a `server: private` store.
func privatelyServed(ctx context.Context, st *store.Store, worktreeID int64, d config.StoreConfig) (bool, error) {
	if d.Server != config.ServerPrivate {
		return false, nil
	}
	return linkedWorktree(ctx, st, worktreeID)
}

// privateTemplate returns how to run the store's private servers and
// the template datadir of the current fingerprint they boot from,
// building it when it is missing.
func privateTemplate(ctx context.Context, a ephemeralArgs) (ephemeral.Spec, string, error) {
	spec, err := ephemeralSpec(ctx, a.shared, a.conn)
	if err != nil {
		return ephemeral.Spec{}, "", err
	}
	dir, err := ensureTemplateDatadir(ctx, a, spec)
	return spec, dir, err
}

// buildPrivateTemplate prepares a store a private server serves: it
// builds the template datadir that server boots from and creates
// nothing on the shared server, so the first test run after setup is
// a copy and a container start.
func buildPrivateTemplate(ctx context.Context, a ephemeralArgs) (Outcome, error) {
	_, dir, err := privateTemplate(ctx, a)
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Engine: a.d.Engine, SourceDB: a.sourceDB, Fingerprint: a.key.Fingerprint(), PrivateTemplate: dir}, nil
}

func ephemeralSpec(ctx context.Context, shared *dbmysql.Driver, conn config.MysqlConn) (ephemeral.Spec, error) {
	opts := container_ip.FromRef(conn.ContainerRef, 0)
	image, err := container_ip.Image(ctx, opts)
	if err != nil {
		return ephemeral.Spec{}, fmt.Errorf("read the image of the shared mysql container: %w", err)
	}
	settings, err := ephemeral.MirroredSettings(ctx, shared.DB)
	if err != nil {
		return ephemeral.Spec{}, err
	}
	return ephemeral.Spec{EngineBin: opts.EngineBin(), Image: image, Settings: settings}, nil
}

// ephemeralContext is tplCtx with the pseudo slug every template
// datadir is built under, so one datadir serves every worktree.
func ephemeralContext(tplCtx template.Context) template.Context {
	c := template.FromSlug(slug.Slug{Value: ephemeralSlug}, tplCtx.RedisDBRange)
	c.Ports, c.Stores = tplCtx.Ports, tplCtx.Stores
	return c
}

// privateSourceName is the name the store's source database has on
// its private server: rendered under the pseudo slug every template
// datadir is built with.
func privateSourceName(d config.StoreConfig, tplCtx template.Context) (string, error) {
	source, err := template.Render(d.Name, ephemeralContext(tplCtx))
	if err != nil {
		return "", fmt.Errorf("render name for the private server: %w", err)
	}
	return source, nil
}

func ephemeralNames(a ephemeralArgs) (string, []string, error) {
	source, err := privateSourceName(a.d, a.tplCtx)
	if err != nil {
		return "", nil, fmt.Errorf("stores.%s: %w", a.storeID, err)
	}
	clones, err := resolveCloneNames(a.d.Workers, source, ephemeralContext(a.tplCtx), a.worktreePath)
	if err != nil {
		return "", nil, err
	}
	return source, clones, nil
}

// ensureTemplateDatadir returns the template datadir of the current
// fingerprint, building it when missing: from the datadir of an
// ancestor fingerprint with only the new migrations applied when one
// exists, from the dumps and every migration otherwise.
func ensureTemplateDatadir(ctx context.Context, a ephemeralArgs, spec ephemeral.Spec) (string, error) {
	fingerprint := a.key.Fingerprint()
	dir, err := ephemeral.TemplateDir(fingerprint)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(dir); err == nil {
		return dir, a.st.TouchMysqlTemplate(ctx, fingerprint, a.repoID)
	}
	unlock, err := worktree_lock.Acquire(ctx, worktree_lock.EphemeralTemplate, dir, nil)
	if err != nil {
		return "", fmt.Errorf("wait for the ephemeral template build of %s: %w", dir, err)
	}
	defer unlock()
	if _, err := os.Stat(dir); err == nil {
		return dir, a.st.TouchMysqlTemplate(ctx, fingerprint, a.repoID)
	}
	end, err := a.st.BeginPendingCreate(ctx, store.TemplateDatadirPending(fingerprint))
	if err != nil {
		return "", err
	}
	defer end()
	base, unpin, err := pinAncestorDatadir(ctx, a)
	if err != nil {
		return "", err
	}
	defer unpin()
	started := time.Now()
	a.event(ctx, store.LevelInfo, store.EvtEphemeralTemplateStart,
		fmt.Sprintf("engine=%s source=%s fingerprint=%s base=%s", a.d.Engine, a.sourceDB, fingerprint, baseName(base)),
		map[string]string{"fingerprint": fingerprint, "base": base})
	tmp, err := snapshot.TemplateBuildDir(fingerprint, run_id.New())
	if err != nil {
		return "", err
	}
	if err := buildTemplateDatadir(ctx, a, spec, base, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return "", fmt.Errorf("build the ephemeral template datadir for %s: %w", a.sourceDB, err)
	}
	if err := os.Rename(tmp, dir); err != nil {
		_ = os.RemoveAll(tmp)
		return "", fmt.Errorf("move the ephemeral template datadir into %s: %w", dir, err)
	}
	if err := a.st.RecordMysqlTemplate(ctx, fingerprint, a.repoID); err != nil {
		return "", err
	}
	a.event(ctx, store.LevelInfo, store.EvtEphemeralTemplateEnd,
		fmt.Sprintf("engine=%s source=%s fingerprint=%s duration=%dms", a.d.Engine, a.sourceDB, fingerprint,
			time.Since(started).Milliseconds()),
		map[string]string{"fingerprint": fingerprint, "duration_ms": strconv.FormatInt(time.Since(started).Milliseconds(), 10)})
	return dir, nil
}

func baseName(base string) string {
	if base == "" {
		return "cold"
	}
	return filepath.Base(base)
}

func pinAncestorDatadir(ctx context.Context, a ephemeralArgs) (dir string, unpin func(), err error) {
	anc, err := a.st.FindAncestorSnapshot(ctx, a.repoID, a.d.Engine, a.version, a.key.DumpHashHex,
		a.key.LockfileHashes[store.CommandsHashKey], a.inputs)
	if err != nil {
		return "", nil, fmt.Errorf("find an ancestor %s snapshot: %w", a.d.Engine, err)
	}
	if anc == nil {
		return "", func() {}, nil
	}
	return pinTemplateDatadir(ctx, anc.Fingerprint)
}

func pinTemplateDatadir(ctx context.Context, fingerprint string) (dir string, unpin func(), err error) {
	dir, err = ephemeral.TemplateDir(fingerprint)
	if err != nil {
		return "", nil, err
	}
	unpin = snapshot.Pin(fingerprint)
	unlock, err := worktree_lock.Acquire(ctx, worktree_lock.EphemeralTemplate, dir, nil)
	if err != nil {
		unpin()
		return "", nil, fmt.Errorf("wait for a sweep of the ancestor datadir %s: %w", dir, err)
	}
	unlock()
	switch _, err := os.Stat(dir); {
	case errors.Is(err, fs.ErrNotExist):
		unpin()
		return "", func() {}, nil
	case err != nil:
		unpin()
		return "", nil, fmt.Errorf("read the ancestor datadir %s: %w", dir, err)
	}
	return dir, unpin, nil
}

func buildTemplateDatadir(ctx context.Context, a ephemeralArgs, spec ephemeral.Spec, base, dir string) error {
	if base == "" {
		if err := ephemeral.Initialize(ctx, spec, dir); err != nil {
			return err
		}
	} else if err := ephemeral.CopyDatadir(ctx, base, dir); err != nil {
		return err
	}
	srv, err := ephemeral.Start(ctx, spec, ephemeral.BuildPrefix+filepath.Base(dir)[1:], dir, nil)
	if err != nil {
		_ = ephemeral.Remove(context.WithoutCancel(ctx), spec.EngineBin, srv.Container, "")
		return err
	}
	if err := populateTemplate(ctx, a, srv, base == ""); err != nil {
		_ = ephemeral.Remove(context.WithoutCancel(ctx), spec.EngineBin, srv.Container, "")
		return err
	}
	return srv.Shutdown(ctx)
}

func populateTemplate(ctx context.Context, a ephemeralArgs, srv ephemeral.Server, cold bool) error {
	if cold {
		stmts, err := ephemeral.AccountStatements(ctx, a.shared.DB)
		if err != nil {
			return err
		}
		if err := srv.ExecRoot(ctx, joinStatements(stmts)); err != nil {
			return fmt.Errorf("copy the shared server's accounts: %w", err)
		}
	}
	conn := a.conn
	conn.Host, conn.Port, conn.ContainerRef = srv.Host, srv.Port, config.ContainerRef{}
	drv, err := dbmysql.Connect(ctx, conn)
	if err != nil {
		return fmt.Errorf("connect to the template server %s: %w", srv.Container, err)
	}
	drv.RecordStagesIn(a.st.RestoreStageLedger(engine.FamilyMySQL))
	defer func() { _ = drv.Close() }()
	source, clones, err := ephemeralNames(a)
	if err != nil {
		return err
	}
	stepCtx := ephemeralContext(a.tplCtx).WithServer(template.Server{Host: srv.Host, Port: srv.Port})
	if cold {
		inContainer := conn
		inContainer.ContainerRef = config.ContainerRef{Container: srv.Container, ContainerEngine: srv.EngineBin}
		if err := loadTemplateSource(ctx, a, drv, &inContainer, source); err != nil {
			return err
		}
	}
	if err := migrateTemplateSource(ctx, a, stepCtx, source, cold); err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	for _, clone := range clones {
		g.Go(func() error {
			if err := drv.DropDatabase(gctx, clone); err != nil {
				return err
			}
			return drv.SnapshotRestore(gctx, source, clone)
		})
	}
	return g.Wait()
}

func loadTemplateSource(ctx context.Context, a ephemeralArgs, drv *dbmysql.Driver, conn *config.MysqlConn, source string) error {
	if err := drv.EnsureDB(ctx, source); err != nil {
		return err
	}
	dumps, err := dumpsReady(a.d.Dump, a.worktreePath)
	if err != nil {
		return err
	}
	for _, dr := range dumps {
		if _, err := dump_load.LoadMySQL(ctx, drv.DB, conn, source, dr.Path); err != nil {
			return fmt.Errorf("load dump %s: %w", dr.Path, err)
		}
	}
	return nil
}

func migrateTemplateSource(ctx context.Context, a ephemeralArgs, stepCtx template.Context, source string, cold bool) error {
	if a.d.Migrate != nil {
		if err := runPhase(ctx, a.st, a.repoID, a.worktreeID, a.d, stepCtx, a.worktreePath, source,
			"migrate", runner.FromMigrate(*a.d.Migrate), a.inheritedEnv); err != nil {
			return err
		}
	}
	if cold && a.d.Seed != nil {
		return runPhase(ctx, a.st, a.repoID, a.worktreeID, a.d, stepCtx, a.worktreePath, source,
			"seed", runner.FromSeed(*a.d.Seed), a.inheritedEnv)
	}
	return nil
}

func joinStatements(stmts []string) string {
	out := make([]byte, 0, 256*len(stmts))
	for _, s := range stmts {
		out = append(out, s...)
		out = append(out, ";\n"...)
	}
	return string(out)
}

func startEphemeral(ctx context.Context, a ephemeralArgs, spec ephemeral.Spec, tplDir, fingerprint string) (store.EphemeralServer, error) {
	root, err := ephemeral.Root()
	if err != nil {
		return store.EphemeralServer{}, err
	}
	name := ephemeralContainerName(a.worktreeID, a.sourceDB)
	dir := filepath.Join(root, "servers", name)
	if err := ephemeral.Remove(ctx, spec.EngineBin, name, dir); err != nil {
		return store.EphemeralServer{}, err
	}
	if err := ephemeral.CopyDatadir(ctx, tplDir, dir); err != nil {
		_ = os.RemoveAll(dir)
		return store.EphemeralServer{}, err
	}
	if err := a.st.TouchMysqlTemplate(ctx, fingerprint, a.repoID); err != nil {
		_ = os.RemoveAll(dir)
		return store.EphemeralServer{}, err
	}
	srv, err := ephemeral.Start(ctx, spec, name, dir, map[string]string{
		ephemeral.Label + ".worktree": strconv.FormatInt(a.worktreeID, 10),
	})
	if err != nil {
		_ = ephemeral.Remove(context.WithoutCancel(ctx), spec.EngineBin, name, dir)
		return store.EphemeralServer{}, err
	}
	source, _, err := ephemeralNames(a)
	if err != nil {
		return store.EphemeralServer{}, err
	}
	row := store.EphemeralServer{
		WorktreeID: a.worktreeID, DBKey: a.sourceDB, ServedDB: source, EngineBin: spec.EngineBin, Container: name,
		Host: srv.Host, Port: srv.Port, Datadir: dir, Fingerprint: fingerprint,
	}
	if err := a.st.SetEphemeralServer(ctx, row); err != nil {
		_ = ephemeral.Remove(context.WithoutCancel(ctx), spec.EngineBin, name, dir)
		return store.EphemeralServer{}, err
	}
	a.event(ctx, store.LevelInfo, store.EvtEphemeralServe,
		fmt.Sprintf("engine=%s source=%s server=%s:%d container=%s", a.d.Engine, a.sourceDB, srv.Host, srv.Port, name),
		map[string]string{"container": name, "port": strconv.Itoa(int(srv.Port)), "fingerprint": fingerprint})
	return row, nil
}

func ephemeralContainerName(worktreeID int64, sourceDB string) string {
	sum := sha256.Sum256([]byte(sourceDB))
	return ephemeral.ServerPrefix + strconv.FormatInt(worktreeID, 10) + "-" + hex.EncodeToString(sum[:4])
}

// StartPrivateServer boots the private server of store storeID of a
// linked worktree on a copy of the current fingerprint's template
// datadir, building the template first when it is missing, records it
// and returns it once it accepts queries.
func StartPrivateServer(
	ctx context.Context,
	cfg *config.Config,
	worktreePath string,
	sl slug.Slug,
	st *store.Store,
	repoID, worktreeID int64,
	storeID string,
	inheritedEnv map[string]string,
) (store.EphemeralServer, error) {
	d, ok := cfg.Stores[storeID]
	if !ok || d.Server != config.ServerPrivate {
		return store.EphemeralServer{}, fmt.Errorf("stores.%s is not a server: %s store", storeID, config.ServerPrivate)
	}
	conn, err := cfg.Connections.ResolveMysql(d.Connection)
	if err != nil {
		return store.EphemeralServer{}, fmt.Errorf("stores.%s: %w", storeID, err)
	}
	if conn == nil {
		return store.EphemeralServer{}, fmt.Errorf("stores.%s: connections.mysql is not configured", storeID)
	}
	tplCtx, err := WithStores(ctx, cfg, template.FromSlug(sl, cfg.RedisDBRange()), worktreePath, nil, 0)
	if err != nil {
		return store.EphemeralServer{}, err
	}
	sourceDB, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return store.EphemeralServer{}, fmt.Errorf("stores.%s: render name: %w", storeID, err)
	}
	shared, err := dbmysql.Connect(ctx, *conn)
	if err != nil {
		return store.EphemeralServer{}, err
	}
	defer func() { _ = shared.Close() }()
	host, port := shared.Endpoint()
	tplCtx = tplCtx.WithServer(template.Server{Host: host, Port: port})
	version, err := shared.EngineVersion(ctx)
	if err != nil {
		return store.EphemeralServer{}, fmt.Errorf("stores.%s: read the shared server's version: %w", storeID, err)
	}
	key, inputs, err := computeKeyAndVectors(ctx, st, d, worktreePath, version)
	if err != nil {
		return store.EphemeralServer{}, err
	}
	defer snapshot.Pin(key.Fingerprint())()
	a := ephemeralArgs{
		d: d, storeID: storeID, tplCtx: tplCtx, worktreePath: worktreePath, st: st,
		repoID: repoID, worktreeID: worktreeID, inheritedEnv: inheritedEnv, shared: shared, conn: *conn,
		sourceDB: sourceDB, version: version, key: key, inputs: inputs,
	}
	spec, dir, err := privateTemplate(ctx, a)
	if err != nil {
		return store.EphemeralServer{}, err
	}
	return startEphemeral(ctx, a, spec, dir, key.Fingerprint())
}

// RetirePrivateServer stops srv, deletes its datadir and forgets it.
func RetirePrivateServer(ctx context.Context, st *store.Store, srv store.EphemeralServer) error {
	if err := ephemeral.Remove(ctx, srv.EngineBin, srv.Container, srv.Datadir); err != nil {
		return err
	}
	return st.DeleteEphemeralServer(ctx, srv)
}

// retireWorktreeEphemerals stops every private server of worktreeID
// and deletes its datadir, without waiting for clients: the worktree is
// going away. The daemon closes them first; this catches one a crash
// or another process left recorded.
func retireWorktreeEphemerals(ctx context.Context, st *store.Store, worktreeID int64) error {
	served, err := st.EphemeralServersForWorktree(ctx, worktreeID)
	if err != nil || len(served) == 0 {
		return err
	}
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(served)) {
		errs = append(errs, RetirePrivateServer(ctx, st, served[key]))
	}
	return errors.Join(errs...)
}

// DropCatchUpCopies drops the source and worker databases the removed
// catch-up built on the shared server for every `server: private`
// store of linked worktree worktreeID, and forgets the fingerprints
// they were built at. Each store's drop writes its `db:drop` event.
func DropCatchUpCopies(
	ctx context.Context,
	cfg *config.Config,
	sl string,
	repoID, worktreeID int64,
	st *store.Store,
	slots *CloneSlots,
) error {
	tplCtx := template.FromSlug(slug.Slug{Value: sl, Source: slug.SourceTicket}, cfg.RedisDBRange())
	var errs []error
	for _, id := range cfg.StoreIDs() {
		d := cfg.Stores[id]
		if d.Server != config.ServerPrivate {
			continue
		}
		if err := dropCatchUpCopy(ctx, cfg, d, tplCtx, sl, repoID, worktreeID, st, slots); err != nil {
			errs = append(errs, fmt.Errorf("stores.%s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func dropCatchUpCopy(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	tplCtx template.Context,
	sl string,
	repoID, worktreeID int64,
	st *store.Store,
	slots *CloneSlots,
) error {
	if err := teardownOne(ctx, cfg, d, tplCtx, sl, repoID, worktreeID, "", st, slots); err != nil {
		return err
	}
	source, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return fmt.Errorf("render name: %w", err)
	}
	return st.ClearTemplateBuiltForKey(ctx, worktreeID, source)
}
