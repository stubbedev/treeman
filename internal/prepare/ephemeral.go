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
	"github.com/stubbedev/treeman/internal/db/containerip"
	"github.com/stubbedev/treeman/internal/db/dumpload"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/db/mysql/ephemeral"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/migrations/runner"
	"github.com/stubbedev/treeman/internal/runid"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
	"github.com/stubbedev/treeman/internal/wtlock"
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
	catchUp      func(storeID string, srv store.EphemeralServer)
}

func (a ephemeralArgs) event(ctx context.Context, level, kind, msg string, payload map[string]string) {
	_ = a.st.WriteEvent(ctx, level, kind, msg, a.repoID, a.worktreeID, "", 0, payload)
}

// serveEphemeral serves the database from a private mysqld when the
// shared server does not hold its source and clones at the current
// fingerprint. handled is false when the shared server is already
// current, so the caller's cache-hit path finishes in place.
func serveEphemeral(ctx context.Context, a ephemeralArgs) (Outcome, bool, error) {
	if a.d.Server != config.ServerPrivate || a.catchUp == nil {
		return Outcome{}, false, nil
	}
	fingerprint := a.key.Fingerprint()
	clones, err := resolveCloneNames(a.d.Workers, a.sourceDB, a.tplCtx, a.worktreePath)
	if err != nil {
		return Outcome{}, false, err
	}
	current, err := templateBuiltTargets(ctx, a.st, a.shared.DatabaseExists, a.worktreeID,
		a.sourceDB, a.d.Engine, a.d.Connection, clones, fingerprint)
	if err != nil {
		return Outcome{}, false, err
	}
	served, err := a.st.EphemeralServersForWorktree(ctx, a.worktreeID)
	if err != nil {
		return Outcome{}, false, err
	}
	prior, hasPrior := served[a.sourceDB]
	if current {
		if hasPrior {
			a.catchUp(a.storeID, prior)
		}
		return Outcome{}, false, nil
	}
	spec, err := ephemeralSpec(ctx, a.shared, a.conn)
	if err != nil {
		return Outcome{}, false, err
	}
	if hasPrior {
		if prior.Fingerprint == fingerprint && containerRunning(ctx, spec.EngineBin, prior.Container) {
			a.catchUp(a.storeID, prior)
			return ephemeralOutcome(a, clones, prior), true, nil
		}
		if err := retireEphemeral(ctx, a.st, prior); err != nil {
			return Outcome{}, false, err
		}
	}
	tplDir, err := ensureTemplateDatadir(ctx, a, spec)
	if err != nil {
		return Outcome{}, false, err
	}
	srv, err := startEphemeral(ctx, a, spec, tplDir, fingerprint)
	if err != nil {
		return Outcome{}, false, err
	}
	a.catchUp(a.storeID, srv)
	return ephemeralOutcome(a, clones, srv), true, nil
}

func ephemeralOutcome(a ephemeralArgs, clones []string, srv store.EphemeralServer) Outcome {
	return Outcome{Engine: a.d.Engine, SourceDB: a.sourceDB, Clones: clones, EphemeralServer: srv.Container}
}

func ephemeralSpec(ctx context.Context, shared *dbmysql.Driver, conn config.MysqlConn) (ephemeral.Spec, error) {
	opts := containerip.FromRef(conn.ContainerRef, 0)
	image, err := containerip.Image(ctx, opts)
	if err != nil {
		return ephemeral.Spec{}, fmt.Errorf("read the image of the shared mysql container: %w", err)
	}
	settings, err := ephemeral.MirroredSettings(ctx, shared.DB)
	if err != nil {
		return ephemeral.Spec{}, err
	}
	return ephemeral.Spec{EngineBin: opts.EngineBin(), Image: image, Settings: settings}, nil
}

func containerRunning(ctx context.Context, engineBin, container string) bool {
	return ephemeral.Server{EngineBin: engineBin, Container: container}.Running(ctx)
}

// ephemeralContext is tplCtx with the pseudo slug every template
// datadir is built under, so one datadir serves every worktree.
func ephemeralContext(tplCtx template.Context) template.Context {
	c := template.FromSlug(slug.Slug{Value: ephemeralSlug}, tplCtx.RedisDBRange)
	c.Ports, c.Stores = tplCtx.Ports, tplCtx.Stores
	return c
}

func ephemeralNames(a ephemeralArgs) (string, []string, error) {
	ec := ephemeralContext(a.tplCtx)
	source, err := template.Render(a.d.Name, ec)
	if err != nil {
		return "", nil, fmt.Errorf("render stores.%s.name for the private server: %w", a.storeID, err)
	}
	clones, err := resolveCloneNames(a.d.Workers, source, ec, a.worktreePath)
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
	unlock, err := wtlock.Acquire(ctx, wtlock.EphemeralTemplate, dir, nil)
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
	tmp, err := snapshot.TemplateBuildDir(fingerprint, runid.New())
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
	unlock, err := wtlock.Acquire(ctx, wtlock.EphemeralTemplate, dir, nil)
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
		if _, err := dumpload.LoadMySQL(ctx, drv.DB, conn, source, dr.Path); err != nil {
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

// retireEphemeral stops srv, deletes its datadir and forgets it.
func retireEphemeral(ctx context.Context, st *store.Store, srv store.EphemeralServer) error {
	if err := ephemeral.Remove(ctx, srv.EngineBin, srv.Container, srv.Datadir); err != nil {
		return err
	}
	return st.DeleteEphemeralServer(ctx, srv)
}

// ephemeralGrace bounds how long a retired server waits for its last
// client: a process that never reconnects must not keep it alive.
const ephemeralGrace = 10 * time.Minute

const ephemeralIdlePoll = 2 * time.Second

// CatchUpEphemeral prepares store storeID on its shared server,
// then forgets srv and calls repatch so the worktree's patches point at
// the shared server again, and finally retires srv once no client uses
// it any more, or after ephemeralGrace.
func CatchUpEphemeral(
	ctx context.Context,
	cfg *config.Config,
	worktreePath string,
	sl slug.Slug,
	st *store.Store,
	repoID, worktreeID int64,
	storeID string,
	srv store.EphemeralServer,
	inheritedEnv map[string]string,
	opts RunOptions,
	repatch func(context.Context),
) error {
	conn, err := cfg.Connections.ResolveMysql(cfg.Stores[storeID].Connection)
	if err != nil || conn == nil {
		return fmt.Errorf("resolve the mysql connection of stores.%s: %w", storeID, err)
	}
	opts.OnlyStore, opts.CatchUp = storeID, nil
	if _, err := RunFiltered(ctx, cfg, worktreePath, sl, st, repoID, worktreeID, inheritedEnv, opts); err != nil {
		_ = st.WriteEvent(ctx, store.LevelError, store.EvtEphemeralError,
			fmt.Sprintf("shared server catch-up for %s failed; %s keeps serving it: %v", srv.DBKey, srv.Container, err),
			repoID, worktreeID, "", 0, map[string]string{"container": srv.Container, "error": err.Error()})
		return err
	}
	if err := st.DeleteEphemeralServer(ctx, srv); err != nil {
		return err
	}
	repatch(ctx)
	started := time.Now()
	waitEphemeralIdle(ctx, *conn, srv)
	if err := ephemeral.Remove(ctx, srv.EngineBin, srv.Container, srv.Datadir); err != nil {
		return err
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtEphemeralRetire,
		fmt.Sprintf("source=%s container=%s waited=%dms for its clients", srv.DBKey, srv.Container,
			time.Since(started).Milliseconds()),
		repoID, worktreeID, "", 0, map[string]string{"container": srv.Container})
	return nil
}

func waitEphemeralIdle(ctx context.Context, conn config.MysqlConn, srv store.EphemeralServer) {
	conn.Host, conn.Port, conn.ContainerRef, conn.PoolMax = srv.Host, srv.Port, config.ContainerRef{}, 1
	ctx, cancel := context.WithTimeout(ctx, ephemeralGrace)
	defer cancel()
	drv, err := dbmysql.Connect(ctx, conn)
	if err != nil {
		return
	}
	defer func() { _ = drv.Close() }()
	tick := time.NewTicker(ephemeralIdlePoll)
	defer tick.Stop()
	for {
		if idle, err := ephemeral.Idle(ctx, drv.DB); err != nil || idle {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// retireWorktreeEphemerals stops every ephemeral server of worktreeID
// and deletes its datadir, without waiting for clients: the worktree is
// going away.
func retireWorktreeEphemerals(ctx context.Context, st *store.Store, worktreeID int64) error {
	served, err := st.EphemeralServersForWorktree(ctx, worktreeID)
	if err != nil || len(served) == 0 {
		return err
	}
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(served)) {
		errs = append(errs, retireEphemeral(ctx, st, served[key]))
	}
	return errors.Join(errs...)
}
