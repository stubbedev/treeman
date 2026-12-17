package worktree

import (
	"context"
	"fmt"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/ports"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/setup"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

func localWorktreeBusy(wtPath string) bool {
	for _, kind := range []string{worktree_lock.Finalize, worktree_lock.Prepare} {
		held, err := worktree_lock.Held(kind, wtPath)
		if err != nil || held {
			return true
		}
	}
	return false
}

// RunLocalFinalize executes the setup + prepare tail in the calling
// process. Used by `wt finalize --local` (the manual retry path when
// the daemon didn't run the create tail).
//
// The daemon has its own canonical FinalizeWorktree; this is the
// "daemon-less" mirror that runs when the daemon is unreachable.
func RunLocalFinalize(
	ctx context.Context,
	cfg *config.Config,
	repoRoot, wtPath string,
	sl slug.Slug,
	isMain bool,
	st *store.Store,
	repoID, wtID int64,
	env map[string]string,
	skipPrepare bool,
	sink Sink,
) error {
	return runLocalFinalize(ctx, cfg, repoRoot, wtPath, sl, isMain, st, repoID, wtID, env, skipPrepare, sink, localSetupWhenDue)
}

// ForceSetUpLocalFinalize is RunLocalFinalize ignoring the recorded
// setup-step hashes so every setup step runs again.
func ForceSetUpLocalFinalize(
	ctx context.Context,
	cfg *config.Config,
	repoRoot, wtPath string,
	sl slug.Slug,
	isMain bool,
	st *store.Store,
	repoID, wtID int64,
	env map[string]string,
	skipPrepare bool,
	sink Sink,
) error {
	return runLocalFinalize(ctx, cfg, repoRoot, wtPath, sl, isMain, st, repoID, wtID, env, skipPrepare, sink, localSetupForce)
}

type localSetupMode uint8

const (
	localSetupWhenDue localSetupMode = iota
	localSetupForce
)

func runLocalFinalize(
	ctx context.Context,
	cfg *config.Config,
	repoRoot, wtPath string,
	sl slug.Slug,
	isMain bool,
	st *store.Store,
	repoID, wtID int64,
	env map[string]string,
	skipPrepare bool,
	sink Sink,
	mode localSetupMode,
) error {
	if sink == nil {
		sink = NoopSink{}
	}
	// Queue behind a finalize already running for this worktree — the
	// daemon's detached create tail, or another `--local` run. Running
	// alongside it rebuilds the same databases under its feet (#123).
	unlock, err := worktree_lock.Acquire(ctx, worktree_lock.Finalize, wtPath, func() {
		sink.Info("another finalize of %s is still running; waiting for it to finish", wtPath)
	})
	if err != nil {
		return fmt.Errorf("wait for running finalize: %w", err)
	}
	defer unlock()
	if err := st.MarkWorktreeSetUp(ctx, wtID); err != nil {
		return fmt.Errorf("record that worktree %s is set up: %w", wtPath, err)
	}
	if err := startDaemonWatchers(ctx, repoRoot, wtPath); err != nil {
		sink.Warn("%v", err)
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateStart,
		"local setup + prepare beginning", repoID, wtID, "", 0, nil)
	run := &localFinalize{
		cfg: cfg, repoRoot: repoRoot, wtPath: wtPath, sl: sl, isMain: isMain,
		st: st, repoID: repoID, wtID: wtID, env: env, sink: sink,
		forceSetup: mode == localSetupForce,
	}
	setupFinished, err := run.steps(ctx, skipPrepare)
	if err != nil {
		_ = st.WriteEvent(context.WithoutCancel(ctx), store.LevelError, store.EvtWorktreeCreateError,
			err.Error(), repoID, wtID, store.FinalizePhaseOf(setupFinished).EventPhase(), 0, nil)
		return err
	}
	run.summary.Emit(ctx, st, repoID, wtID, "local setup + prepare complete")
	return nil
}

type localFinalize struct {
	cfg              *config.Config
	repoRoot, wtPath string
	sl               slug.Slug
	isMain           bool
	st               *store.Store
	repoID, wtID     int64
	env              map[string]string
	sink             Sink
	forceSetup       bool
	summary          hooks.Summary
}

func (r *localFinalize) runTrigger(ctx context.Context, trigger hooks.Trigger) error {
	if trigger == hooks.Setup && len(r.cfg.Setup) == 0 {
		return nil
	}
	entries := trigger.Entries(r.cfg)
	if trigger != hooks.Setup && len(entries) == 0 {
		return nil
	}
	hw, err := HookWorktree(ctx, r.st, r.cfg, r.repoRoot, r.wtPath, Identity{Slug: r.sl, WtID: r.wtID, IsMain: r.isMain})
	if err != nil {
		return fmt.Errorf("%s: %w", trigger, err)
	}
	var (
		out    hooks.RunOutcome
		runIDs []int64
	)
	if trigger == hooks.Setup {
		seed := func(ctx context.Context, name, hash string) {
			donor, _, err := setup.Seed(ctx, r.st, r.repoID, r.wtPath, name, r.cfg.Setup[name], hash, localWorktreeBusy)
			if err != nil {
				r.sink.Warn("seed setup step %s from a sibling worktree: %v", name, err)
				return
			}
			if donor != "" {
				r.sink.Info("setup[%s] seeded from %s", name, donor)
			}
		}
		if r.forceSetup {
			out, runIDs, err = hooks.RunSetupTriggerForcedWithSeed(ctx, r.st, r.repoID, r.wtID, r.cfg.Setup, hw, r.env, seed)
		} else {
			out, runIDs, err = hooks.RunSetupTriggerWithSeed(ctx, r.st, r.repoID, r.wtID, r.cfg.Setup, hw, r.env, seed)
		}
	} else {
		out, runIDs, err = hooks.RunTriggerEntries(ctx, r.st, r.repoID, r.wtID, trigger, entries, hw, r.env)
	}
	r.summary.Record(trigger, out, runIDs)
	if err != nil {
		return err
	}
	r.sink.Info("%s: %d action(s) complete (logs in %s/)",
		trigger, len(entries), hooks.WorktreeLogDir(r.wtPath))
	return nil
}

func (r *localFinalize) steps(ctx context.Context, skipPrepare bool) (setupFinished bool, err error) {
	// Materialize links/copies + render patches before hooks fire (a
	// before-engines hook may read the copied/patched `.env`). The daemon
	// path does this in FinalizeWorktree; this mirror covers the detached
	// child / `wt finalize --local` fallback. Links, copies and patches
	// are skipped for the main worktree (src == dst), matching the daemon.
	if !r.isMain {
		links, err := LinkPaths(ctx, r.cfg, r.repoRoot, r.wtPath)
		if err != nil {
			return false, err
		}
		if err := BringInFiles(ctx, r.repoRoot, r.wtPath, links, "link", r.sink); err != nil {
			return false, err
		}
		if err := BringInFiles(ctx, r.repoRoot, r.wtPath, r.cfg.CopyPaths(), "copy", r.sink); err != nil {
			return false, err
		}
	}
	if _, err := ports.New().Allocate(ctx, r.st, r.cfg, r.repoID, r.wtID); err != nil {
		return false, fmt.Errorf("allocate ports for %s: %w", r.wtPath, err)
	}
	if !r.isMain {
		tplCtx, err := prepare.PatchContext(ctx, r.cfg, r.sl, r.wtPath, r.st, r.wtID)
		if err != nil {
			return false, fmt.Errorf("build the patch context of %s: %w", r.wtPath, err)
		}
		if err := applyPatches(ctx, r.cfg.PatchRules(), r.wtPath, tplCtx, r.sink); err != nil {
			return false, err
		}
	}
	if err := r.runTrigger(ctx, hooks.Setup); err != nil {
		return false, err
	}
	if skipPrepare || len(r.cfg.Stores) == 0 {
		return true, r.runTrigger(ctx, hooks.Ready)
	}
	outs, err := prepare.Run(ctx, r.cfg, r.wtPath, r.sl, r.st, r.repoID, r.wtID, r.env)
	for _, o := range outs {
		r.sink.Info("prepare[%s] %s template=%s clones=%d",
			o.Engine, o.SourceDB, o.TemplateName, len(o.Clones))
	}
	if err != nil {
		// Fail the run, as the daemon's finalize does: ready hooks assume
		// ready databases, and exiting 0 here reported success over a
		// stale or half-built database (#123).
		return true, fmt.Errorf("prepare: %w", err)
	}
	return true, r.runTrigger(ctx, hooks.Ready)
}
