package daemon

import (
	"context"
	"log/slog"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/snapshot"
)

// SnapshotGCLoop runs the periodic snapshot eviction sweep until
// ctx is cancelled. Wakes every `snapshots.retention.gc_interval_
// minutes` of the GLOBAL config (`~/.config/treeman/config.yaml`),
// and per-repo it consults that repo's own config so cap policies
// can be per-project.
//
// Each tick:
//  1. Enumerate every repo from the SQLite registry.
//  2. Load the repo's layered config (so .treeman.yaml overrides
//     apply).
//  3. Retry the database teardown of deleted worktrees whose
//     teardown failed.
//  4. Drop branch_scoped durables unused for durables.max_age_days.
//  5. Run snapshot.EvictExcess against the repo's CapPerRepo.
//
// After the per-repo sweep, every MySQL server's leftover restore
// stages are reaped, so a stage a crashed run outside the daemon left
// behind does not wait for the next daemon start.
//
// Errors are logged and the loop continues — one flaky repo
// shouldn't break GC for the others.
func SnapshotGCLoop(ctx context.Context, st *State) {
	// Pull the global interval from the layered config rooted at
	// the user's home dir (no repo). This is the steady-state knob.
	globalCfg, _ := resolve.LoadResolved("")
	interval := time.Duration(globalCfg.Snapshots.GcIntervalMinutes) * time.Minute
	if interval <= 0 {
		interval = time.Hour
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	slog.Info("snapshot_gc_loop started", "interval", interval)

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			runGCSweep(ctx, st)
			ReapRestoreStages(ctx, st)
		}
	}
}

func runGCSweep(ctx context.Context, st *State) {
	forEachRepoConfig(ctx, st, func(ctx context.Context, repo registeredRepo) {
		retryPendingTeardowns(ctx, st, repo)
		// A finalize may be about to resume one of the expired
		// durables; the next sweep catches up.
		if len(st.SnapshotInFlightFinalizes()) == 0 {
			prepare.ReapExpiredDurables(ctx, repo.cfg, st.Store, repo.id, time.Now())
		}
		snapshot.EvictExcess(ctx, repo.cfg, st.Store, repo.id)
		snapshot.EvictExcessMysqlTemplates(ctx, repo.cfg, st.Store, repo.id)
	})
	// Global age + size sweeps — driven by the global config so the
	// limits are user-wide, not per-repo.
	globalCfg, err := resolve.LoadResolved("")
	if err != nil {
		slog.Warn("snapshot_gc load global", "err", err)
		return
	}
	snapshot.SweepByAge(ctx, &globalCfg, st.Store)
	snapshot.SweepBySize(ctx, &globalCfg, st.Store)
	snapshot.SweepBySource(ctx, &globalCfg, st.Store)
	snapshot.SweepMysqlTemplatesByAge(ctx, &globalCfg, st.Store, time.Now())
}

// forEachRepoConfig runs fn for every registered repo with its layered
// config. Errors are logged and the repo skipped so one bad repo
// doesn't block the rest. Lookups stay read-only (a sweep must not be
// the thing that creates repo rows) and repos run in parallel: each
// repo drives its own engines, and the drops inside are conn-cached +
// bounded (#55).
func forEachRepoConfig(ctx context.Context, st *State, fn func(context.Context, registeredRepo)) {
	paths, err := st.Store.ListRepoPaths(ctx)
	if err != nil {
		slog.Warn("enumerate repos", "err", err)
		return
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(4)
	for _, p := range paths {
		repoID, err := st.Store.LookupRepoID(ctx, p)
		if err != nil || repoID == 0 {
			continue
		}
		cfg, err := resolve.LoadResolved(p)
		if err != nil {
			slog.Warn("load repo config", "repo", p, "err", err)
			continue
		}
		g.Go(func() error {
			fn(gctx, registeredRepo{root: p, id: repoID, cfg: &cfg})
			return nil
		})
	}
	_ = g.Wait()
}

// registeredRepo is a registered repo with its layered config.
type registeredRepo struct {
	root string
	id   int64
	cfg  *config.Config
}
