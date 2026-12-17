package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/progress"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/wtlock"
)

// finalizeTimeout is how long a finalize may go without progress
// before FinalizeWatchdogLoop cancels its work as stalled. The clock
// starts when the finalize holds its cross-process lock and restarts on
// every step forward its work reports (progress.Report): a bring-in or
// hook run starting or finishing, a database's prepare starting or
// finishing, each of its phases (dump load per file, migrate, seed,
// snapshot) starting or finishing, a clone restore admitted to or
// finishing in its slot, an Elasticsearch shard recovery advancing
// (#209). It is paused while a restore waits for a daemon-wide clone
// slot (#199): eight concurrent creates queue behind each other's
// restores, and that wait is progress, not a wedge.
const finalizeTimeout = progress.StallTimeout

// watchdogInterval bounds detection latency. A finalize that wedges
// at minute 25 (5min under the cap) is detected within 2 minutes —
// still well inside the human-noticing window the issue described.
const watchdogInterval = 2 * time.Minute

// SweepStalePreparing fails-out any worktree row whose most recent
// finalize event is `worktree:create:queued` or `worktree:create:start`
// while no process holds the worktree's finalize lock: every writer of
// `worktree:create:start` holds that lock until it has written the
// run's terminal event, and the lock dies with its holder. Queued runs
// belong to the daemon alone, so none survives a restart. That holds only
// because treemand claims the store-wide daemon lock (wtlock.AcquireDaemon)
// before this runs: a second daemon on the same store would otherwise
// fail the first one's live creates (issue #127). Without this
// sweep, `treeman worktree list` keeps reporting `state=preparing`
// indefinitely (the state is derived from the latest finalize event
// per worktree). See issue #9.
//
// The synthetic `worktree:create:error` names the phase the restart
// interrupted, derived from how far the finalize got (#211): a restart
// before engine prepare (bring-in, create-before-engines hooks) left the
// worktree's setup incomplete, so the setup gate refuses prepares until
// a finalize succeeds, and the engines are left alone; a restart during
// or after engine prepare recovers the engines it touched, like a
// failed prepare. Nothing about the worktree caused the failure, so the
// error is tagged for the create-retry sweep, which re-runs the finalize
// within the usual attempt bound (the interrupted run's own re-run
// number counts, so a finalize that keeps crashing the daemon stops).
//
// Idempotent: the sweep emits at most one stale event per row per
// daemon start. A second start without intervening activity still
// sees `worktree:create:start` as the latest finalize event (the error
// event we wrote uses a different event_type) — that's deliberate;
// the message includes the worktree:create:start timestamp so consecutive
// stale entries don't lose information.
func SweepStalePreparing(ctx context.Context, st *State) {
	sweepStaleFinalizes(ctx, st, bootSweep)
}

func sweepOrphanedFinalizes(ctx context.Context, st *State) (running bool) {
	return sweepStaleFinalizes(ctx, st, liveSweep)
}

type staleSweep struct {
	label         string
	message       string
	retryCause    store.RetryCause
	includeQueued bool
}

var (
	bootSweep = staleSweep{
		label:         "stale-preparing sweep",
		message:       "stale finalize: nothing was running it when treemand started (treemand restarted, or the process running it exited)",
		retryCause:    store.RetryDaemonRestart,
		includeQueued: true,
	}
	liveSweep = staleSweep{
		label:      "orphaned-finalize sweep",
		message:    "stale finalize: the process running it exited before finishing it",
		retryCause: store.RetryOwnerExited,
	}
)

var finalizeEventTypes = []string{
	store.EvtWorktreeCreateQueued,
	store.EvtWorktreeCreateStart,
	store.EvtWorktreeCreateEnd,
	store.EvtWorktreeCreateError,
	store.EvtWorktreeCreateCancel,
	store.EvtWorktreeCreateDormant,
}

func (s staleSweep) covers(last store.Event) bool {
	return last.EventType == store.EvtWorktreeCreateStart ||
		(s.includeQueued && last.EventType == store.EvtWorktreeCreateQueued)
}

func sweepStaleFinalizes(ctx context.Context, st *State, sweep staleSweep) (running bool) {
	wts, err := st.Store.ListActiveWorktreeRows(ctx)
	if err != nil {
		slog.Warn(sweep.label+": list worktrees", "err", err)
		return true
	}
	ids := make([]int64, len(wts))
	for i := range wts {
		ids[i] = wts[i].ID
	}
	latest, err := st.Store.LatestEventPerWorktree(ctx, ids, finalizeEventTypes)
	if err != nil {
		slog.Warn(sweep.label+": query events", "err", err)
		return true
	}
	for _, row := range wts {
		if last, ok := latest[row.ID]; ok && sweep.covers(last) {
			running = failUnownedFinalize(ctx, st, sweep, row) || running
		}
	}
	return running
}

func failUnownedFinalize(ctx context.Context, st *State, sweep staleSweep, row store.WorktreeRow) (owned bool) {
	release, free, err := wtlock.TryAcquire(wtlock.Finalize, row.Path)
	if err != nil {
		slog.Warn(sweep.label+": probe the finalize lock", "wt", row.Path, "err", err)
		return true
	}
	if !free {
		return true
	}
	defer release()
	st.Store.FlushEvents(ctx)
	latest, err := st.Store.LatestEventPerWorktree(ctx, []int64{row.ID}, finalizeEventTypes)
	if err != nil {
		slog.Warn(sweep.label+": re-read the finalize under its lock", "wt", row.Path, "err", err)
		return true
	}
	start := latest[row.ID]
	if !sweep.covers(start) {
		return false
	}
	reached, err := st.Store.LatestEventPerWorktree(ctx, []int64{row.ID}, store.FinalizeProgressEventTypes)
	if err != nil {
		slog.Warn(sweep.label+": query how far the finalize got", "wt", row.Path, "err", err)
		return true
	}
	failStaleFinalize(ctx, st, sweep, row, start, reached[row.ID])
	return false
}

// failStaleFinalize records the interrupted finalize of row,
// opened by start, whose newest hook-run or prepare start is reached
// (the zero Event when it has none), and recovers the engines it
// touched.
func failStaleFinalize(ctx context.Context, st *State, sweep staleSweep, row store.WorktreeRow, start, reached store.Event) {
	t, err := triggerOf(start)
	if err != nil {
		slog.Warn(sweep.label+": read the trigger of the interrupted finalize", "wt", row.Path, "err", err)
	}
	phase := interruptedPhase(t, start, reached)
	msg := sweep.message
	payload := map[string]any{
		"reason":         string(sweep.retryCause),
		"start_event_ts": start.Ts,
	}
	if retry, ok := retryWithinAttempts(store.CreateRetry{Cause: sweep.retryCause}, t.Attempt); ok {
		retry.AddTo(payload)
		msg += "\n" + retryHint(retry)
	} else {
		msg = withRetryHint(msg)
	}
	_ = st.Store.WriteEvent(ctx, store.LevelError, store.EvtWorktreeCreateError, msg,
		row.RepoID, row.ID, phase.EventPhase(), 0, payload)
	slog.Warn("marked stuck finalize as stale",
		"wt", row.Path, "started_ms", start.Ts, "phase", phase.EventPhase())
	if phase != store.FinalizeEngines {
		return
	}

	// Auto-recover the engine state. A prepare killed mid-migrate
	// leaves the active DB (branch_scoped) or the source DB
	// (test-clone) half-migrated; a manual rerun without recovery
	// trips on duplicate-column / table-exists errors. Drop the
	// primary namespace now so the next `treeman worktree finalize`
	// re-runs cold-build / branch_scoped seed end-to-end. Durable
	// per-branch copies are preserved (see prepare.RecoverStale-
	// Worktree). Best-effort — config load / engine connect
	// failures are surfaced as `wt_recovery_error` events but
	// don't stop the sweep.
	cfg, err := resolve.LoadResolvedForWorktree(row.RepoPath, row.Path)
	if err != nil {
		_ = st.Store.WriteEvent(ctx, store.LevelWarn, store.EvtWorktreeRecoverError,
			"load config for recovery: "+err.Error(),
			row.RepoID, row.ID, "", 0, map[string]string{"error": err.Error()})
		return
	}
	prepare.RecoverStaleWorktree(ctx, &cfg, row.Slug, row.Path, row.RepoID, row.ID, st.Store)
}

// interruptedPhase is the phase a finalize opened by start, run for
// trigger t, was in when the daemon stopped, given reached, the newest
// hook-run or prepare start of its worktree. A run still queued for a
// lifecycle slot touched nothing, so it is in setup. A watch re-prepare
// runs no setup. A full finalize is in setup until a database's prepare or a
// hook run of a later trigger starts.
func interruptedPhase(t trigger, start, reached store.Event) store.FinalizePhase {
	if start.EventType == store.EvtWorktreeCreateQueued {
		return store.FinalizeSetup
	}
	if t.Source == triggerFileChange {
		return store.FinalizeEngines
	}
	if reached.ID <= start.ID {
		return store.FinalizeSetup
	}
	if reached.EventType == store.EvtHooksStart && reached.Phase == hooks.CreateBeforeEngines.String() {
		return store.FinalizeSetup
	}
	return store.FinalizeEngines
}

// FinalizeWatchdogLoop is the live-daemon counterpart to
// SweepStalePreparing: it cancels the work of in-flight finalizes that
// made no progress for finalizeTimeout (a child wedged on a network
// read, a blocked DB connection, etc.).
//
// Runs until ctx cancels. Designed to be launched once at boot off
// the daemon-lifetime BgCtx.
//
// The cancel carries a finalizeStalledError cause. The finalize records
// the failure (and recovers the databases it touched) itself once its
// work returns, so recovery never races a prepare that is still
// running; a step that finishes despite the cancel renews the lease and
// the finalize carries on to `ready`. Only a finalize still in flight a
// watchdog interval after its cancel (a phase that ignores its context)
// gets a worktree:create:error from here, so its state stops reading
// `preparing`; should it still finish, its later worktree:create:end
// supersedes that error.
//
// The same tick re-runs creates that failed for a transient cause once
// their back-off elapsed (see sweepCreateRetries).
//
// The loop ticks only while it has something to watch: a finalize in
// flight, one run by another process, or a failed create waiting for
// its re-run. Otherwise it sleeps until wakeWatchdog, so an idle daemon
// never wakes for it.
func FinalizeWatchdogLoop(ctx context.Context, st *State) {
	for {
		watchWhileBusy(ctx, st)
		select {
		case <-ctx.Done():
			return
		case <-st.watchdogWake:
		}
	}
}

func (st *State) wakeWatchdog() {
	select {
	case st.watchdogWake <- struct{}{}:
	default:
	}
}

func watchWhileBusy(ctx context.Context, st *State) {
	ticker := time.NewTicker(watchdogInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !sweepWatched(ctx, st) {
			return
		}
	}
}

func sweepWatched(ctx context.Context, st *State) (busy bool) {
	sweepExpiredFinalizes(ctx, st)
	foreign := sweepOrphanedFinalizes(ctx, st)
	pending := sweepCreateRetries(ctx, st)
	return foreign || pending || len(st.SnapshotInFlightFinalizes()) > 0
}

func sweepExpiredFinalizes(ctx context.Context, st *State) {
	now := time.Now()
	for wtPath, exp := range st.expiredLeases(now) {
		idle := now.Sub(exp.lease.lastProgress).Round(time.Second)
		if exp.action == watchdogStall {
			exp.lease.stall(&finalizeStalledError{idle: idle})
			slog.Warn("watchdog: cancelled stalled finalize", "wt", wtPath, "idle", idle)
			continue
		}
		row, err := lookupWorktreeByPath(ctx, st.Store, wtPath)
		if err != nil || row.ID == 0 {
			slog.Warn("watchdog: in-flight finalize has no DB row",
				"wt", wtPath, "err", err)
			continue
		}
		_ = st.Store.WriteEvent(ctx, store.LevelError, store.EvtWorktreeCreateError,
			"prepare timed out: "+(&finalizeStalledError{idle: idle}).Error()+
				", and it did not stop when cancelled; rerun `treeman worktree finalize` once unstuck",
			row.RepoID, row.ID, "", 0, map[string]any{
				"reason":     "prepare_timeout",
				"started_ms": exp.startedAt.UnixMilli(),
				"idle_ms":    idle.Milliseconds(),
			})
		slog.Warn("watchdog: stalled finalize did not stop", "wt", wtPath, "idle", idle)
	}
}
