package prepare

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engine_conn"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

// spareEngine bundles the spare-pool capabilities of one engine's
// already-connected driver (#53): replenishment clones via
// SnapshotCreator, cache-hit claims via SpareClaimer (Postgres database
// rename, MySQL RENAME TABLE). Built from any engine_conn.Conn whose
// driver implements the capabilities.
type spareEngine struct {
	engine  string
	conn    engine_conn.Conn
	creator engine_conn.SnapshotCreator
	claimer engine_conn.SpareClaimer
}

// spareEngineFromConn resolves the capability set from `conn`; nil
// when it lacks the SnapshotCreator floor. The claimer is optional:
// without it the pool replenishes but restores can't claim (a future
// engine can ship create-only).
func spareEngineFromConn(engineName string, conn engine_conn.Conn) *spareEngine {
	creator, ok := conn.(engine_conn.SnapshotCreator)
	if !ok {
		return nil
	}
	claimer, _ := conn.(engine_conn.SpareClaimer)
	return &spareEngine{engine: engineName, conn: conn, creator: creator, claimer: claimer}
}

// spareEngineFor dials the job's engine on the store's own connection
// and resolves its spare capabilities — the path used by the detached
// replenisher. (nil, err) when unconfigured or incapable.
func spareEngineFor(ctx context.Context, cfg *config.Config, st *store.Store, job prewarmJob, connect connectFunc) (*spareEngine, error) {
	fam, ok := engine.Canonical(job.engine)
	if !ok {
		return nil, fmt.Errorf("prewarm: unsupported engine %q", job.engine)
	}
	conn, configured, err := connect(ctx, cfg, fam, job.connection)
	if !configured {
		return nil, fmt.Errorf("prewarm: %s not configured", connectionPath(fam, job.connection))
	}
	if err != nil {
		return nil, fmt.Errorf("prewarm: connect %s: %w", connectionPath(fam, job.connection), err)
	}
	if r, ok := conn.(engine_conn.StageRecorder); ok {
		r.RecordStagesIn(st.RestoreStageLedger(fam))
	}
	se := spareEngineFromConn(string(fam), conn)
	if se == nil {
		_ = conn.Close()
		return nil, fmt.Errorf("prewarm: engine %s cannot create spare snapshots", fam)
	}
	return se, nil
}

func connectionPath(fam engine.Family, connection string) string {
	if connection == "" {
		return "connections." + string(fam)
	}
	return "connections." + string(fam) + "." + connection
}

// spareClaimRestore wraps the plain restore with the spare-claim fast
// path: try to claim one of the template's pre-warmed spares, which
// replaces the target in place, so it never stops existing. A claim is
// a metadata-only rename that consumes the spare, versus a full copy of
// the template. The restorer serves the cache-hit source AND its fanout
// clones concurrently, so slots are handed out by one shared allocator:
// each slot is tried by exactly one restore, so no two claims of one
// prepare race for the same spare, and a pool of N covers at most the
// first N restores of a prepare. A restore whose slots are exhausted or
// unclaimable falls back to the plain restore.
func spareClaimRestore(
	se *spareEngine,
	st *store.Store,
	repoID, worktreeID int64,
	prewarm uint32,
	plainRestore func(ctx context.Context, template, target string) error,
) cloneRestorer {
	var nextSlot atomic.Uint32
	return func(ctx context.Context, template, target string) error {
		if se.claimer == nil {
			return plainRestore(ctx, template, target)
		}
		for slot := nextSlot.Add(1); slot <= prewarm; slot = nextSlot.Add(1) {
			spare := snapshot.SpareName(template, int(slot))
			if err := se.claimer.ClaimSpare(ctx, template, spare, target); err == nil {
				_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtSnapshotsPrewarmClaim,
					fmt.Sprintf("claimed spare %s → %s", spare, target),
					repoID, worktreeID, "", 0, map[string]string{
						"engine":   se.engine,
						"template": template,
						"spare":    spare,
						"target":   target,
					})
				return nil
			}
		}
		return plainRestore(ctx, template, target)
	}
}

// restoreFor picks the restore strategy for one database: plain
// SnapshotRestore, or the spare-claim wrapper when a pre-warm pool is
// configured and the engine has the capabilities. Works for any
// capability-bearing family — postgres and mysql today (#53).
func restoreFor(
	engineName string,
	conn engine_conn.Conn,
	plainRestore func(ctx context.Context, template, target string) error,
	st *store.Store,
	repoID, worktreeID int64,
	d config.StoreConfig,
) cloneRestorer {
	if d.Prewarm == 0 {
		return plainRestore
	}
	se := spareEngineFromConn(engineName, conn)
	if se == nil {
		slog.Warn("prewarm configured but engine lacks spare capabilities",
			"engine", engineName, "template_pool", d.Prewarm)
		return plainRestore
	}
	return spareClaimRestore(se, st, repoID, worktreeID, d.Prewarm, plainRestore)
}

// maybeSpawnPrewarm is the deferred pool top-up, run by
// prepareOneEngine on the Outcome a family's prepare path RETURNED —
// cache hit (spares were claimed), incremental/rollback/dump-only and
// cold builds (fresh template, empty pool) all return the template
// they left in place. Deciding from the returned value rather than a
// per-engine defer over locals keeps every family on one contract: a
// defer in prepareMySQL once read the cache-miss locals instead of the
// cold build's result and never topped the pool up. Skipped outcomes
// carry no template; branch_scoped and non-capable engines are
// rejected with prewarm by config validation.
func maybeSpawnPrewarm(
	cfg *config.Config,
	st *store.Store,
	repoID, worktreeID int64,
	d config.StoreConfig,
	out Outcome,
	err error,
) {
	if err != nil || d.Prewarm == 0 || out.TemplateName == "" || out.Fingerprint == "" {
		return
	}
	spawnPrewarm(cfg, st, prewarmJob{
		repoID:      repoID,
		worktreeID:  worktreeID,
		engine:      d.Engine,
		connection:  d.Connection,
		fingerprint: out.Fingerprint,
		template:    out.TemplateName,
		pool:        d.Prewarm,
	}, engine_conn.Connect)
}

type prewarmJob struct {
	repoID, worktreeID int64
	engine             string
	connection         string
	fingerprint        string
	template           string
	pool               uint32
}

type prewarmKey struct {
	connection  string
	fingerprint string
}

// prewarmInFlight dedups concurrent replenishers per prewarmKey —
// two finalizes hitting the same template would otherwise both walk
// the slot list and double-restore the same spares.
var prewarmInFlight sync.Map

// spawnPrewarm tops the template's spare pool back up to job.pool
// slots in a detached goroutine, mirroring spawnEvict's pattern: fresh
// background context (the prepare that triggered it must not block on,
// nor cancel, pool maintenance), hard 5-minute timeout so a stalled
// CREATE can't wedge the goroutine, and safego panic recovery. The
// fingerprint is pinned for the duration so a concurrent GC sweep
// can't drop the template out from under a spare mid-clone.
//
// Engine-generic (#53): the connection + spare capabilities resolve
// from the registry via spareEngineFor, on the store's own connection,
// so mysql pools replenish the same way postgres ones do.
//
// Slot-name idempotence makes replenish self-healing: only missing
// `_spare<i>` slots are created, and slots beyond the pool (config
// shrank) are reaped best-effort.
func spawnPrewarm(cfg *config.Config, st *store.Store, job prewarmJob, connect connectFunc) {
	if job.pool == 0 {
		return
	}
	if st == nil {
		return
	}
	key := prewarmKey{connection: job.connection, fingerprint: job.fingerprint}
	if _, busy := prewarmInFlight.LoadOrStore(key, struct{}{}); busy {
		return
	}
	st.Go("snapshot:prewarm", job.template, func() {
		defer prewarmInFlight.Delete(key)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		unpin := snapshot.Pin(job.fingerprint)
		defer unpin()

		se, err := spareEngineFor(ctx, cfg, st, job, connect)
		if err != nil {
			slog.Warn("prewarm resolve engine", "engine", job.engine, "connection", job.connection,
				"template", job.template, "err", err)
			return
		}
		defer func() { _ = se.conn.Close() }()

		// The template can vanish between the triggering prepare and
		// this goroutine running (eviction raced the pin). Spares of a
		// dead template are unreachable, so just bail.
		createdN := replenishSpares(ctx, se, job.template, job.pool)

		if createdN > 0 {
			_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtSnapshotsPrewarm,
				fmt.Sprintf("pre-warmed %d spare(s) for %s", createdN, job.template),
				job.repoID, job.worktreeID, "", 0, map[string]string{
					"engine":   se.engine,
					"template": job.template,
					"created":  strconv.Itoa(createdN),
					"pool":     strconv.Itoa(int(job.pool)),
				})
		}
	})
}

func replenishSpares(ctx context.Context, se *spareEngine, templateName string, n uint32) int {
	alive, err := se.conn.Exists(ctx, templateName)
	if err != nil {
		slog.Warn("prewarm probe template", "engine", se.engine, "template", templateName, "err", err)
		return 0
	}
	if !alive {
		return 0
	}
	fam, ok := engine.Canonical(se.engine)
	if !ok {
		slog.Warn("prewarm: unsupported engine", "engine", se.engine, "template", templateName)
		return 0
	}
	existing, err := snapshot.ExistingSpares(ctx, se.conn, fam, templateName, 1)
	if err != nil {
		slog.Warn("prewarm probe spares", "engine", se.engine, "template", templateName, "err", err)
		return 0
	}
	present := make(map[string]bool, len(existing))
	for _, name := range existing {
		present[name] = true
	}

	created := atomic.Int64{}
	// Missing slots are restored concurrently: each restore is a full
	// template copy, so serial top-up after a burst made the tail of
	// the burst wait n x copy (the exact cost the pool exists to
	// avoid). Slot names are distinct so restores can't collide; the
	// cap keeps us from piling copy load onto the server beyond a
	// small multiple of what a create burst needs.
	var g errgroup.Group
	g.SetLimit(int(min(n, 4)))
	for slot := 1; slot <= int(n); slot++ {
		name := snapshot.SpareName(templateName, slot)
		if present[name] {
			continue
		}
		g.Go(func() error {
			if err := se.creator.CreateSnapshot(ctx, templateName, name); err != nil {
				slog.Warn("prewarm restore", "spare", name, "template", templateName, "err", err)
				return err
			}
			created.Add(1)
			return nil
		})
	}
	_ = g.Wait()

	if err := snapshot.DropSpares(ctx, se.conn, fam, templateName, n+1); err != nil {
		slog.Warn("prewarm reap slots beyond the pool", "template", templateName, "pool", n, "err", err)
	}
	return int(created.Load())
}
