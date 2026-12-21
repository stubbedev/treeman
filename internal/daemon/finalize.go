package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/reachability"
	"github.com/stubbedev/treeman/internal/engine_cleanup"
	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/patcher"
	"github.com/stubbedev/treeman/internal/ports"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/progress"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/run_id"
	setupPkg "github.com/stubbedev/treeman/internal/setup"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

const preemptWait = hooks.StopGrace + 20*time.Second

const watchRePrepareStartMessage = "watch re-prepare beginning"

// withRetryHint surfaces the recovery path on a terminal create:error so a
// `failed` worktree isn't a dead end (#18): RecoverStaleWorktree already
// reset the namespaces, so `treeman worktree setup` cold-rebuilds
// clean. Skips the append when the wrapped error already spells it out
// (the setup path names both the contract and the retry).
func withRetryHint(msg string) string {
	if strings.Contains(msg, "treeman worktree setup") {
		return msg
	}
	return msg + "\nhint: retry this worktree with `treeman worktree setup`"
}

// finalizeFailure carries the terminal-failure context out of
// FinalizeWorktree's defer and into recordFinalizeFailure. Grouped in a
// struct so the defer stays a single call (keeping FinalizeWorktree
// under the cyclomatic-complexity gate).
type finalizeFailure struct {
	repoRoot, wtRoot, slugVal string
	repoID, wtID              int64
	// enginesTouched is true only when engine prepare was entered — the
	// gate on the recovery drops below.
	enginesTouched bool
	phase          store.FinalizePhase
	err            error
}

type finalizeProgress struct {
	setupFinished  bool
	enginesTouched bool
}

// recordFinalizeFailure is FinalizeWorktree's terminal-failure tail:
// recover the engine namespaces (when prepare actually ran) and write
// the worktree:create:error event that flips the row out of `preparing`
// (see #11).
//
// Recovery resets the per-worktree primary namespace so the documented
// `treeman worktree setup` retry cold-rebuilds end-to-end instead of
// tripping on the half-applied migrations a mid-prepare failure leaves
// behind (duplicate-column / table-exists). It is gated on
// f.enginesTouched: a failure BEFORE prepare — a setup
// hook, bring-in, the checkout wait — left engine state untouched, so
// dropping the databases destroys healthy state and turns the retry
// into a rebuild-from-nothing (#21).
//
// A failure before the worktree's row is resolved (config load,
// EnsureRepo, ResolveIdentity) has f.wtID == 0: it is recorded against
// the worktree registered at f.wtRoot, or as a worktree-less event
// carrying the paths in its payload when there is none.
//
// Reaching here with f.err != nil already means a GENUINE failure: the
// pipeline converts every cancellation/timeout into `done=true,
// err=nil` at its phase boundaries (see runFinalizeSetupPipeline), so a
// teardown preempt or watchdog timeout never lands here — those are
// cleaned by TeardownWorktree / FinalizeWatchdogLoop respectively. No
// ctx-liveness gate is possible anyway: FinalizeWorktree's `defer
// cancel()` runs first under LIFO, so `ctx` is already cancelled.
//
// Both the recovery drops AND the terminal error event therefore run on
// a FRESH context: the engine drops must dial, and the non-batched
// WriteEvent path executes its INSERT against the ctx — on the
// cancelled finalize ctx the very event that flips the row to `failed`
// would be silently dropped.
func recordFinalizeFailure(ctx context.Context, st *State, cfg *config.Config, f finalizeFailure) {
	termCtx, termCancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeTimeout)
	defer termCancel()
	if f.wtID == 0 {
		f.repoID, f.wtID = registeredWorktreeIDs(termCtx, st, f.repoID, f.wtRoot)
	}
	// Best-effort: drops surface as their own `worktree:recover:*`
	// events and never mask the failure event written below.
	if f.enginesTouched {
		// When the error names which databases failed, recover only
		// those — the rest finished preparing and are healthy (#119) —
		// and not the ones whose step command was missing (#183).
		// Otherwise (a post-engine hook failed, say) recover them all.
		prepare.RecoverDatabases(termCtx, cfg, f.slugVal, f.wtRoot, f.repoID, f.wtID, st.Store,
			prepare.RecoverStores(f.err))
	}
	payload := map[string]any{
		"repo_path":     f.repoRoot,
		"worktree_path": f.wtRoot,
	}
	msg := withRetryHint(f.err.Error())
	if retry, ok := createRetryFor(f.err, triggerAttempt(ctx)); ok {
		retry.AddTo(payload)
		msg = f.err.Error() + "\n" + retryHint(retry)
		defer st.wakeWatchdog()
	}
	_ = st.Store.WriteEvent(termCtx, store.LevelError, store.EvtWorktreeCreateError, msg,
		f.repoID, f.wtID, f.phase.EventPhase(), 0, payload)
}

// registeredWorktreeIDs returns the ids of the registered worktree at
// wtRoot, so a finalize that failed before resolving its identity still
// closes the worktree's queued state; repoID and 0 when none is.
func registeredWorktreeIDs(ctx context.Context, st *State, repoID int64, wtRoot string) (int64, int64) {
	row, err := st.Store.LookupActiveWorktreeByPath(ctx, wtRoot)
	if err != nil {
		slog.Warn("finalize failed before resolving its worktree; the failure is recorded without it", "wt", wtRoot, "err", err)
		return repoID, 0
	}
	if row.ID == 0 {
		return repoID, 0
	}
	return row.RepoID, row.ID
}

// FinalizeWorktree is the daemon's tail of `treeman worktree create`,
// detached from the CLI invocation. It brings in links and copies,
// allocates ports and applies patches, then runs the setup pipeline
// (create hooks + engine prepare) only when setup is due: the worktree
// was set up before, it is the main checkout, or the repo sets
// `worktrees.setup: on-create`. Otherwise the worktree stays dormant.
func FinalizeWorktree(
	ctx context.Context,
	st *State,
	repoPath, worktreePath string,
	inheritedEnv map[string]string, skipPrepare bool,
) error {
	return finalizeWorktree(ctx, st, repoPath, worktreePath, inheritedEnv, skipPrepare,
		setupWhenDue, nil,
		func(cancel context.CancelCauseFunc) bool { return st.MarkFinalizeInFlight(worktreePath, cancel) })
}

// SetUpWorktree is FinalizeWorktree for an explicit request to set the
// worktree up now (`worktree setup`, `worktree create --setup`, the
// first `treeman go`, a prepare or db reset of a dormant worktree): it
// runs the setup pipeline whether or not setup is due. When another
// finalize of the worktree is running it waits for that run to end
// rather than being dropped, since the running one may only do
// checkout-level work; it returns without repeating the work when that
// run set up a worktree that was not set up before.
func SetUpWorktree(
	ctx context.Context,
	st *State,
	repoPath, worktreePath string,
	inheritedEnv map[string]string, skipPrepare bool,
) error {
	return setUpWorktree(ctx, st, repoPath, worktreePath, inheritedEnv, skipPrepare, setupNow)
}

// ForceSetUpWorktree is SetUpWorktree ignoring the recorded setup-step
// hashes so every setup step runs again.
func ForceSetUpWorktree(
	ctx context.Context,
	st *State,
	repoPath, worktreePath string,
	inheritedEnv map[string]string, skipPrepare bool,
) error {
	return setUpWorktree(ctx, st, repoPath, worktreePath, inheritedEnv, skipPrepare, setupForce)
}

func setUpWorktree(
	ctx context.Context,
	st *State,
	repoPath, worktreePath string,
	inheritedEnv map[string]string, skipPrepare bool,
	intent setupIntent,
) error {
	setUpBefore, err := st.Store.WorktreeAtPathSetUp(ctx, repoPath, worktreePath)
	if err != nil {
		return err
	}
	for {
		claimed := false
		err := finalizeWorktree(ctx, st, repoPath, worktreePath, inheritedEnv, skipPrepare,
			intent, nil,
			func(cancel context.CancelCauseFunc) bool {
				claimed = st.MarkFinalizeInFlight(worktreePath, cancel)
				return claimed
			})
		if claimed || err != nil {
			return err
		}
		if err := st.awaitFinalizeCleared(ctx, worktreePath); err != nil {
			return fmt.Errorf("wait for the running finalize of %s to end before setting it up: %w", worktreePath, err)
		}
		if setUpBefore || intent == setupForce {
			continue
		}
		done, err := setUpAndReady(ctx, st, repoPath, worktreePath)
		if err != nil || done {
			return err
		}
	}
}

// FinalizeWorktreeForHead is FinalizeWorktree for a HEAD or git-op
// change: when another finalize of the worktree is running, the change
// is queued and replayed after it instead of being dropped, since the
// running finalize may have read the tree the change replaced. The
// checkout actions run last, once engine prepare has finished the
// branch_scoped capture/restore and ready has run; a
// failing checkout action is recorded but does not fail the finalize,
// so it never sends the worktree's databases through recovery. In a
// dormant worktree a branch switch only re-applies links, copies, ports
// and patches.
func FinalizeWorktreeForHead(ctx context.Context, st *State, repoPath, worktreePath string, inheritedEnv map[string]string) error {
	ctx = withTrigger(ctx, trigger{Source: triggerHeadChange})
	rerun := HeadRerun{RepoPath: repoPath, Env: inheritedEnv, RunID: run_id.From(ctx)}
	return finalizeWorktree(ctx, st, repoPath, worktreePath, inheritedEnv, false,
		setupWhenDue, []hooks.Trigger{hooks.Checkout},
		func(cancel context.CancelCauseFunc) bool {
			claimed := st.MarkFinalizeInFlightOrQueueHead(worktreePath, cancel, rerun)
			if !claimed {
				slog.Info("head-triggered finalize queued behind in-flight finalize", "wt", worktreePath)
			}
			return claimed
		})
}

func finalizeWorktree(
	ctx context.Context,
	st *State,
	repoPath, worktreePath string,
	inheritedEnv map[string]string, skipPrepare bool,
	intent setupIntent,
	afterSetup []hooks.Trigger,
	claim func(context.CancelCauseFunc) bool,
) (err error) {
	repoRoot, wtRoot := repoPath, worktreePath
	// Captured by the terminal-event defer below. Populated once the
	// row identity is known so a hook/prepare error after that point
	// always produces a worktree:create:error event scoped to the right row.
	// cfg is hoisted here (rather than `:=` at load time) so the defer's
	// recovery branch can reach it.
	var (
		cfg        config.Config
		termRepoID int64
		termWtID   int64
		termSlug   string
		progress   finalizeProgress
		release    func()
		lease      *finalizeLease
	)
	defer func() {
		if release != nil {
			release()
		}
	}()
	defer func() {
		if err == nil {
			return
		}
		err = lease.annotate(err)
		// Every failure is recorded here, exactly once, and still
		// returned so a caller that waits on the run (create/finalize
		// --foreground) fails with it (#129).
		recordFinalizeFailure(ctx, st, &cfg, finalizeFailure{
			repoRoot:       repoRoot,
			wtRoot:         wtRoot,
			slugVal:        termSlug,
			repoID:         termRepoID,
			wtID:           termWtID,
			enginesTouched: progress.enginesTouched,
			phase:          store.FinalizePhaseOf(progress.setupFinished),
			err:            err,
		})
	}()

	// Derive a cancellable ctx: TeardownWorktree preempts via
	// CancelFinalize (the cancel func is registered with
	// MarkFinalizeInFlight below). ctx.Err() is consulted at each phase
	// boundary so a concurrent `wt delete` preempts before prepare.Run
	// creates databases the cleanup would then have to chase. The work
	// itself runs on a lease (see leaseFinalize) that the watchdog
	// cancels once it stops making progress.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// Pin the caller's shell PATH onto ctx for every git subprocess
	// this finalize spawns — notably EnsureFilter's `git add
	// --renormalize`, which runs the clean filter (`treeman
	// patch-filter`). The async create tail and the file/HEAD watchers
	// reach here on st.BgCtx, which does NOT carry runOneTask's
	// override, so re-pin from inheritedEnv (the CLI-captured env,
	// rehydrated from the store on watcher-driven runs).
	ctx = git_cmd.WithPath(ctx, inheritedEnv["PATH"])

	// Dedup against concurrent finalize attempts on the same wtPath
	// — both the CLI's wt-create dispatch AND the lifecycle watcher
	// can race to call this for the same worktree when the watcher
	// is enabled. The watcher already gates on the active-row check,
	// but this is the belt to that braces: even if a second caller
	// slips through (e.g. an explicit `treeman worktree setup` while
	// one is still running), it returns immediately instead of
	// re-running setup hooks in parallel.
	release, scope, err := startFinalize(ctx, st, repoRoot, wtRoot, intent, claim(cancel))
	if release == nil {
		return err
	}
	summary := &hooks.Summary{}
	lease = st.leaseFinalize(context.WithValue(ctx, hookSummaryKey{}, summary), wtRoot)
	lease.forceSetup = intent == setupForce
	defer lease.end()
	ctx = lease.ctx

	if cfg, err = loadSettledConfig(ctx, repoRoot, wtRoot); err != nil {
		return unlessCancelled(ctx, err)
	}

	repoID, err := st.Store.EnsureRepo(ctx, repoRoot, filepath.Base(repoRoot))
	if err != nil {
		return err
	}

	// Main-wt routing — see worktree.ResolveIdentity for the
	// two-source-of-truth check (cfg.MainWorktree.Enabled OR an
	// active is_main=1 row) that bridges the disable→reload race.
	// Without that bridge, a HEAD-watcher firing finalize between
	// `main disable` writing YAML and the reload soft-deleting the
	// row would create a fresh path-hash-keyed DB and orphan every
	// per-branch DB the main slug owns.
	id, err := worktree.ResolveIdentity(ctx, st.Store, &cfg, repoRoot, wtRoot, detectBranch(wtRoot), repoID)
	if err != nil {
		return err
	}
	sl, wtID, isMain := id.Slug, id.WtID, id.IsMain
	termRepoID, termWtID, termSlug = repoID, wtID, sl.Value

	// Cache the user's shell env per-worktree so daemon-driven re-
	// runs (HEAD watcher, file watcher) can rehydrate PATH etc.
	// FinalizeWorktree is reached from `wt create` / `wt finalize`
	// where the CLI captured os.Environ() and shipped it via RPC —
	// that's the canonical source for the worktree's env going
	// forward.
	saveInheritedEnv(ctx, st, wtID, wtRoot, inheritedEnv)

	// Defer while a conflict-prone git operation is in progress: the
	// working tree carries conflict markers, so running prepare now
	// fails against half-merged migration / input files and pins the
	// worktree to `failed`. Checked BEFORE create:start so status
	// derives `deferred`, not `failed`/`preparing`. The HEAD watcher
	// re-fires finalize when the op clears.
	if deferIfGitOp(ctx, st, "finalize deferred", repoRoot, wtRoot, repoID, wtID) {
		// Start the HEAD watcher even though we're bailing early —
		// otherwise a worktree whose FIRST finalize lands mid-merge
		// (external `git worktree add` during a merge, or daemon
		// reconcile at boot) would have no watcher to fire the recovery
		// re-run when the op clears, and stay deferred forever. The
		// regular path starts it near the end; here it's the only thing
		// that keeps recovery alive. Idempotent.
		headWatcher().ensure(ctx, st, repoRoot, wtRoot, repoID, wtID)
		return nil
	}

	_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateStart,
		scope.startMessage(), repoID, wtID, "", 0, triggerPayload(ctx))

	// Wait for `git worktree add` to finish checking out the tree
	// before firing hooks. Watcher-triggered finalize can race: the
	// new worktree dir + .git file land first, the daemon's filesystem
	// watcher sees them and dispatches finalize, but git is still
	// writing subdirs. A user `setup` hook with a
	// `cwd: frontend` then fails with `cd: can't cd to frontend`. CLI-
	// triggered finalize is already past the git wait so this is a
	// near-zero-cost no-op there. Bounded so a wedged checkout still
	// surfaces a clear error rather than blocking forever.
	if err := waitForCheckoutSettled(ctx, st, wtRoot, repoID, wtID, 60*time.Second); err != nil {
		return err
	}

	// Watch HEAD and the git-op markers for the whole run, not only
	// after it succeeds: a merge started while a setup hook runs must
	// re-run finalize once it is committed, including when that hook
	// fails against the half-merged tree (#168).
	headWatcher().ensure(ctx, st, repoRoot, wtRoot, repoID, wtID)

	// Bring in files: links and copies. Offloaded from the CLI
	// (`wt create`) to here so the CLI returns immediately instead of
	// blocking on a recursive copy of e.g. a vendor/ tree. Idempotent —
	// existing destinations are skipped. Done before port alloc + patches
	// so the copied `.env` exists for the patch render below. Skipped for
	// the main worktree, which is the source the links/copies originate
	// from (src == dst), same rationale as patches.
	if !isMain {
		if err := bringInWithEvents(ctx, st, repoRoot, wtRoot, &cfg, repoID, wtID); err != nil {
			// A cancelled ctx here means a concurrent teardown preempted the
			// copy (it now honors ctx mid-tree) — a clean stop, not a create
			// error — or the watchdog stalled it. Record it like the
			// pipeline's phase-boundary checks.
			if stop, stopErr := stopBefore(ctx, st, "bring-in", repoID, wtID, nil); stop {
				return stopErr
			}
			return err
		}
	}

	// Re-apply files: patches: every finalize evaluates them
	// against the current HEAD's slug. Idempotent — Unchanged is a
	// no-op write, and EnsureFilter re-asserts the git clean/smudge
	// config + info/attributes whether or not the content changed
	// (re-run after `git pull` must re-enforce in case the user
	// fiddled with .git/config). Failures are logged but non-fatal
	// so a broken patch driver doesn't block the rest of finalize.
	//
	// Skipped for the main worktree: `files:` patches describe how to derive
	// a per-worktree checkout (rewriting its `.env` DB name, ports,
	// etc.) from the canonical repo-root clone. The main checkout IS
	// that clone — rewriting its files would clobber the developer's
	// real `.env` (e.g. point `DB_DATABASE` at a per-branch name when
	// the main worktree's branch_scoped active DB is the bare,
	// overlay-resolved name the root `.env` already targets).
	// Ensure the declared port slots are allocated before patches/hooks
	// render `{port.<slot>}`. The CLI allocates at `wt create` time; an
	// external `git worktree add` reaches finalize via the lifecycle
	// watcher with no ports yet, so without this its patches/hooks would
	// see empty port values. Allocate is idempotent — a no-op when the
	// CLI already filled every slot. For the main worktree it records
	// the declared main ports and skips slots without one.
	if len(cfg.Ports) > 0 {
		allocatePortsWithEvents(ctx, st, &cfg, wtRoot, repoID, wtID)
	}
	st.reconcileFinalizePrivateServers(ctx, repoRoot, wtRoot, repoID, wtID, isMain, &cfg)

	if len(cfg.PatchRules()) > 0 && !isMain {
		applyFinalizePatches(ctx, st, &cfg, wtRoot, sl, repoID, wtID)
	}

	st.ensureFinalizeServices(ctx, repoRoot, wtRoot, repoID, wtID, sl, isMain, &cfg)

	if scope == scopeCheckout {
		return finishDormant(ctx, st, repoID, wtID)
	}

	// Three-step setup pipeline: setup steps → engine prepare →
	// ready actions, then the best-effort afterSetup actions. Each step waits
	// for the previous on the daemon side; the CLI never sees this
	// (it already returned).
	//
	// Phase boundaries double as cancellation checkpoints: a
	// concurrent TeardownWorktree fires `cancel` via CancelFinalize,
	// and the next check bails before prepare creates databases.
	done, err := runFinalizeSetupPipeline(lease, st, &cfg, repoRoot, wtRoot, sl,
		isMain, repoID, wtID, inheritedEnv, skipPrepare, afterSetup, &progress)
	if err != nil || done {
		return err
	}
	st.restartServices(wtRoot)

	summary.Emit(lease.ctx, st.Store, repoID, wtID, finalizeCompleteMessage)
	return nil
}

// worktreeWatcher is one of the two watchers a worktree can run: the
// HEAD watcher every worktree has, and the inputs watcher of a set-up
// one.
type worktreeWatcher struct {
	name    string
	running func(st *State, wtPath string) bool
	start   func(ctx context.Context, st *State, repoPath, wtPath string) error
}

func headWatcher() worktreeWatcher {
	return worktreeWatcher{name: "HEAD", running: (*State).HasWtWatcher, start: startHeadWatcher}
}

func inputsWatcher() worktreeWatcher {
	return worktreeWatcher{name: "inputs", running: (*State).HasInputsWatcher, start: startInputsWatcher}
}

// ensure starts the watcher for wtRoot unless it runs, recording a
// watch:start event when it starts. A failure to start is logged: the
// finalize it serves carries on without it.
func (w worktreeWatcher) ensure(ctx context.Context, st *State, repoRoot, wtRoot string, repoID, wtID int64) {
	if w.running(st, wtRoot) {
		return
	}
	if err := w.start(ctx, st, repoRoot, wtRoot); err != nil {
		slog.Warn("start worktree "+w.name+" watcher", "wt", wtRoot, "err", err)
		return
	}
	if !w.running(st, wtRoot) {
		return
	}
	_ = st.Store.WriteEvent(ctx, store.LevelDebug, store.EvtWatchStart,
		"per-worktree "+w.name+" watcher active",
		repoID, wtID, "", 0, nil)
}

// saveInheritedEnv caches the user's shell env per-worktree so
// daemon-driven re-runs (HEAD watcher, file watcher) can rehydrate PATH
// etc. A failed save is worth a warning: watcher-driven re-runs
// rehydrate from this row, and an empty env quietly breaks git/hook
// execution on every later re-prepare. No-op when the env is empty.
func saveInheritedEnv(ctx context.Context, st *State, wtID int64, wtRoot string, inheritedEnv map[string]string) {
	if len(inheritedEnv) == 0 {
		return
	}
	if err := st.Store.SaveInheritedEnv(ctx, wtID, inheritedEnv); err != nil {
		slog.Warn("save inherited env (watcher re-runs will lack PATH)", "wt", wtRoot, "err", err)
	}
}

// deferIfGitOp reports whether a conflict-prone git operation
// (merge / rebase / cherry-pick / revert) is in progress in wtRoot. When
// one is, it records a worktree:create:deferred marker — info level, NOT
// an error — and returns true so the caller bails before prepare touches
// the conflicted tree. Returning a deferred marker (rather than letting
// prepare fail) is what keeps the worktree out of the `failed` bucket;
// the HEAD watcher re-runs finalize when the op clears. `reason`
// distinguishes the initial-create vs watch-trigger call sites in the
// event message.
func deferIfGitOp(ctx context.Context, st *State, reason, repoRoot, wtRoot string, repoID, wtID int64) bool {
	op := worktreeGitOp(wtRoot)
	if op == "" {
		return false
	}
	_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateDeferred,
		reason+": git "+op+" in progress",
		repoID, wtID, "", 0, map[string]string{
			"op":            op,
			"repo_path":     repoRoot,
			"worktree_path": wtRoot,
		})
	slog.Info(reason+" (git op in progress)", "wt", wtRoot, "op", op)
	return true
}

// bringInWithEvents runs the link + copy bring-in passes for a non-main
// worktree, emitting <domain>:start / <domain>:path (debug) / <domain>:end
// per pass where <domain> is `copies` or `links`. Bring-in is the single
// biggest silent cost on create (a recursive copy of e.g. vendor/ or
// node_modules/ can run for tens of seconds); the per-entry line carries
// files + bytes + duration so a slow copy is attributable to a specific
// configured path. Extracted from FinalizeWorktree to keep that function
// under the complexity gate.
func bringInWithEvents(
	ctx context.Context,
	st *State,
	repoRoot, wtRoot string,
	cfg *config.Config,
	repoID, wtID int64,
) error {
	// startEvt/pathEvt/endEvt are the copies:* or links:* event types;
	// mode is the worktree.BringInFilesReport verb (copy|link).
	emit := func(startEvt, pathEvt, endEvt, mode string, paths []string) error {
		if len(paths) == 0 {
			return nil
		}
		progress.Report(ctx)
		_ = st.Store.WriteEvent(ctx, store.LevelInfo, startEvt,
			fmt.Sprintf("entries=%d", len(paths)),
			repoID, wtID, "", 0, map[string]any{"entries": len(paths)})
		results, brErr := worktree.BringInFilesReport(ctx, repoRoot, wtRoot, paths, mode, nil)
		progress.Report(ctx)
		var files, brought, skipped int
		var bytes, totalMs int64
		for _, r := range results {
			files += r.Files
			brought += r.Brought
			skipped += r.Skipped
			bytes += r.Bytes
			totalMs += r.DurationMs
			_ = st.Store.WriteEvent(ctx, store.LevelDebug, pathEvt,
				fmt.Sprintf("%s files=%d bytes=%d duration=%dms", r.Rel, r.Files, r.Bytes, r.DurationMs),
				repoID, wtID, "", r.DurationMs, map[string]any{
					"path": r.Rel, "matches": r.Matches,
					"brought": r.Brought, "skipped": r.Skipped, "missing": r.Missing,
					"files": r.Files, "bytes": r.Bytes,
				})
		}
		_ = st.Store.WriteEvent(ctx, store.LevelInfo, endEvt,
			fmt.Sprintf("entries=%d brought=%d skipped=%d files=%d bytes=%d", len(results), brought, skipped, files, bytes),
			repoID, wtID, "", totalMs, map[string]any{
				"entries": len(results), "brought": brought,
				"skipped": skipped, "files": files, "bytes": bytes,
			})
		return brErr
	}
	links, err := worktree.LinkPaths(ctx, cfg, repoRoot, wtRoot)
	if err != nil {
		return err
	}
	if err := emit(store.EvtLinksStart, store.EvtLinksPath, store.EvtLinksEnd, "link", links); err != nil {
		return err
	}
	return emit(store.EvtCopiesStart, store.EvtCopiesPath, store.EvtCopiesEnd, "copy", cfg.CopyPaths())
}

// allocatePortsWithEvents allocates the configured port slots for a
// worktree, emitting wt_port_alloc on success (with the slot→port
// map) or wt_port_alloc_error on failure. Idempotent — a no-op when
// the CLI already filled every slot. Extracted from FinalizeWorktree
// to keep that function under the complexity gate.
func allocatePortsWithEvents(
	ctx context.Context,
	st *State,
	cfg *config.Config,
	wtRoot string,
	repoID, wtID int64,
) {
	allocs, err := ports.New().Allocate(ctx, st.Store, cfg, repoID, wtID)
	switch {
	case err != nil:
		slog.Warn("finalize: port allocation", "wt", wtRoot, "err", err)
		_ = st.Store.WriteEvent(ctx, store.LevelWarn, store.EvtPortsError,
			err.Error(), repoID, wtID, "", 0, nil)
	case len(allocs) > 0:
		slots := make(map[string]any, len(allocs))
		for _, a := range allocs {
			slots[a.Name] = a.Port
		}
		_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtPortsAllocate,
			fmt.Sprintf("allocated %d port slot(s)", len(allocs)),
			repoID, wtID, "", 0, map[string]any{"slots": slots})
	}
}

// applyFinalizePatches re-applies the files: patches against the
// current HEAD's slug and re-asserts the git clean/smudge filter.
// Idempotent; failures are logged but non-fatal. Extracted from
// FinalizeWorktree to keep that function under the complexity gate.
func applyFinalizePatches(
	ctx context.Context,
	st *State,
	cfg *config.Config,
	wtRoot string,
	sl slug.Slug,
	repoID, wtID int64,
) {
	tplCtx, err := prepare.PatchContext(ctx, cfg, sl, wtRoot, st.Store, wtID)
	if err != nil {
		slog.Warn("patches skipped: the worktree's template context could not be built", "wt", wtRoot, "err", err)
		_ = st.Store.WriteEvent(ctx, store.LevelWarn, store.EvtPatchesApply,
			"patches skipped: "+err.Error(), repoID, wtID, "", 0, map[string]string{"error": err.Error()})
		return
	}
	rules := cfg.PatchRules()
	files := make([]string, 0, len(rules))
	for _, p := range rules {
		files = append(files, p.File)
		res, err := patcher.Apply(p, wtRoot, tplCtx)
		if err != nil {
			slog.Warn("patch failed", "wt", wtRoot, "file", p.File, "err", err)
			continue
		}
		if res.Outcome == patcher.Updated {
			_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtPatchesApply,
				fmt.Sprintf("driver=%s file=%s", res.Driver, res.File),
				repoID, wtID, "", 0, map[string]string{
					"driver": res.Driver,
					"file":   res.File,
				})
		}
	}
	if err := patcher.EnsureFilter(ctx, wtRoot, files); err != nil {
		slog.Warn("install patch filter", "wt", wtRoot, "err", err)
	}
}

// runFinalizeSetupPipeline records that the worktree's setup began,
// then runs the three-step setup pipeline:
// setup actions → engine prepare →
// ready actions → the afterSetup triggers' actions,
// each on the lease's current work context. An afterSetup failure is
// logged and recorded with its runs, never returned, unless the work was
// cancelled while it ran. Each phase boundary is a cancellation checkpoint: when a
// concurrent TeardownWorktree fires `cancel`, the next check writes a
// worktree:create:cancel event and returns (done=true, nil) so the
// caller stops short of starting the watcher / emitting the done
// event; when the watchdog stalled the work, it returns the stall. A
// prepare that finishes despite a stall cancel renews the lease and the
// pipeline carries on. A non-nil error aborts the pipeline. Extracted
// from FinalizeWorktree to keep that function under the
// cyclomatic-complexity gate.
//
// progress.setupFinished is set once the setup hooks
// finish, so the caller's terminal defer records the failure phase;
// progress.enginesTouched the moment prepare.Run is entered, so it knows
// whether engine state could be half-applied and thus whether recovery
// drops are warranted (#21).
func runFinalizeSetupPipeline(
	lease *finalizeLease,
	st *State,
	cfg *config.Config,
	repoRoot, wtRoot string,
	sl slug.Slug,
	isMain bool,
	repoID, wtID int64,
	inheritedEnv map[string]string,
	skipPrepare bool,
	afterSetup []hooks.Trigger,
	progress *finalizeProgress,
) (done bool, err error) {
	ctx := lease.ctx
	if stop, err := stopBefore(ctx, st, "pre-hooks", repoID, wtID, nil); stop {
		return err == nil, err
	}
	if err := st.Store.MarkWorktreeSetUp(ctx, wtID); err != nil {
		return false, err
	}
	inputsWatcher().ensure(ctx, st, repoRoot, wtRoot, repoID, wtID)
	target := hookTarget{
		cfg: cfg, repoRoot: repoRoot, wtRoot: wtRoot, repoID: repoID,
		id:         worktree.Identity{Slug: sl, WtID: wtID, IsMain: isMain},
		forceSetup: lease.forceSetup,
	}
	if err := runTriggerActions(ctx, st, hooks.Setup, cfg, target, inheritedEnv); err != nil {
		if ctx.Err() == nil {
			return false, setupFailure(err)
		}
		return haltedDuringHooks(ctx, st, "prepare", repoID, wtID, err)
	}
	progress.setupFinished = true
	if stop, err := stopBefore(ctx, st, "prepare", repoID, wtID, nil); stop {
		return err == nil, err
	}
	var prepErr error
	if !skipPrepare && len(cfg.Stores) > 0 {
		progress.enginesTouched = true
		// Serialise against a queued `prepare` / `db reset` task or a
		// watcher re-prepare for this same worktree — they build the same
		// source databases (issue #28).
		_, prepErr = st.prepareLinked(reachability.WithStartupWait(ctx), cfg, wtRoot, sl,
			repoID, wtID, inheritedEnv, st.finalizeRunOptions(wtRoot))
		ctx, prepErr = afterPrepare(lease, prepErr)
		if prepErr != nil && !preempted(ctx) {
			return false, fmt.Errorf("prepare: %w", prepErr)
		}
	}
	if stop, err := stopBefore(ctx, st, "post-hooks", repoID, wtID, prepErr); stop {
		return err == nil, err
	}
	if err := runTriggerActions(ctx, st, hooks.Ready, cfg, target, inheritedEnv); err != nil {
		return haltedDuringHooks(ctx, st, "after-setup", repoID, wtID, err)
	}
	for _, trigger := range afterSetup {
		if stop, err := stopBefore(ctx, st, trigger.String()+" hooks", repoID, wtID, nil); stop {
			return err == nil, err
		}
		err := runTriggerActions(ctx, st, trigger, cfg, target, inheritedEnv)
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return haltedDuringHooks(ctx, st, "completion", repoID, wtID, err)
		}
		slog.Warn("after-setup actions", "trigger", trigger, "wt", wtRoot, "err", err)
	}
	return false, nil
}

// startFinalize decides, once the run holds its claim on wtRoot, whether
// the run sets the worktree up or only does checkout-level work, then
// begins it. Only a finalize of the same worktree sets it up, and the
// claim serialises those, so the decision holds for the whole run. A nil
// release means the caller must return the (possibly nil) error, as for
// beginFinalize.
func startFinalize(
	ctx context.Context,
	st *State,
	repoRoot, wtRoot string,
	intent setupIntent,
	claimed bool,
) (func(), finalizeScope, error) {
	if !claimed {
		return nil, scopeSetup, nil
	}
	scope, err := setupScope(ctx, st, repoRoot, wtRoot, intent)
	if err != nil {
		releaseClaim(st, wtRoot)
		return nil, scope, err
	}
	release, err := beginFinalize(ctx, st, wtRoot, claimed, scope)
	return release, scope, err
}

// finishDormant ends a checkout-level run, leaving the worktree
// dormant, unless a teardown preempted it.
func finishDormant(ctx context.Context, st *State, repoID, wtID int64) error {
	if stop, err := stopBefore(ctx, st, "dormant", repoID, wtID, nil); stop {
		return err
	}
	_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateDormant,
		worktree.DormantMessage, repoID, wtID, "", 0, triggerPayload(ctx))
	return nil
}

// beginFinalize takes the cross-process lock for a run that has
// claimed wtRoot's in-flight slot and returns the func that releases
// both. A nil release means the caller must return the (possibly nil)
// error without doing any work:
//   - claimed is false: another finalize of wtRoot is already in
//     flight in this daemon — a full finalize is dropped, a watch
//     re-prepare was queued on it (MarkFinalizeInFlightOrQueue); nil
//     error;
//   - ctx was cancelled (teardown preempt, deadline) while queued —
//     a clean stop, nil error.
//
// The in-flight slot only sees this daemon. A `treeman worktree
// finalize --local` runs the same tail in its own process (#123), so
// the run then queues behind it on the cross-process lock instead of
// running the hooks and the database build alongside it.
//
// Releasing the slot replays the watch reruns queued on it.
func beginFinalize(ctx context.Context, st *State, wtRoot string, claimed bool, scope finalizeScope) (func(), error) {
	if !claimed {
		return nil, nil
	}
	releaseSlot, err := acquireFinalizeSlot(ctx, st, wtRoot, scope)
	if err != nil {
		releaseClaim(st, wtRoot)
		return nil, unlessCancelled(ctx, err)
	}
	unlock, err := worktree_lock.Acquire(ctx, worktree_lock.Finalize, wtRoot, nil)
	if err == nil {
		return func() {
			unlock()
			releaseSlot()
			releaseClaim(st, wtRoot)
		}, nil
	}
	releaseSlot()
	releaseClaim(st, wtRoot)
	return nil, unlessCancelled(ctx, err)
}

// acquireFinalizeSlot takes a lifecycle slot for a run that sets the
// worktree up. A checkout-only run does about a second of work and
// takes none, so it never queues behind setups that run for minutes.
func acquireFinalizeSlot(ctx context.Context, st *State, wtRoot string, scope finalizeScope) (func(), error) {
	if scope == scopeCheckout {
		return func() {}, nil
	}
	return st.lifecycleSlots.acquire(ctx, func() { reportFinalizeQueued(ctx, st, wtRoot) })
}

// releaseClaim gives up wtRoot's in-flight slot and replays the reruns
// queued on it.
func releaseClaim(st *State, wtRoot string) {
	replayReruns(st, wtRoot, st.UnmarkFinalizeInFlight(wtRoot))
}

// preemptFinalize cancels any in-flight FinalizeWorktree of wtRoot so
// its late-arriving prepare doesn't resurrect databases or the registry
// row after teardown completes, then blocks until the finalize
// goroutine has actually exited (its phase boundaries observe ctx.Err()
// and bail) before the teardown reads state and starts dropping things.
func preemptFinalize(ctx context.Context, st *State, wtRoot string) {
	if !st.CancelFinalize(wtRoot) {
		return
	}
	slog.Info("teardown: cancelled in-flight finalize", "wt", wtRoot)
	if err := st.WaitFinalizeCleared(ctx, wtRoot, preemptWait); err != nil {
		slog.Warn("teardown: finalize did not clear in time, proceeding anyway",
			"wt", wtRoot, "err", err)
	}
}

// reportFinalizeQueued records that the finalize of wtRoot waits for a
// lifecycle slot, unless its worktree already reads as queued (the
// detached finalize RPC reports it at submission).
func reportFinalizeQueued(ctx context.Context, st *State, wtRoot string) {
	row, err := st.Store.LookupActiveWorktreeByPath(ctx, wtRoot)
	if err != nil {
		slog.Warn("finalize queued for a lifecycle slot; its worktree row could not be read to report it", "wt", wtRoot, "err", err)
		return
	}
	if row.ID != 0 {
		latest, err := st.Store.LatestWorktreeStateEvent(ctx, row.ID)
		if err != nil {
			slog.Warn("finalize queued for a lifecycle slot; its state could not be read to report it", "wt", wtRoot, "err", err)
			return
		}
		if latest.EventType == store.EvtWorktreeCreateQueued {
			return
		}
	}
	_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateQueued, st.lifecycleSlots.queuedMessage(),
		row.RepoID, row.ID, "", 0, queuedPayload(ctx, wtRoot))
}

// replayReruns runs, off the releasing goroutine, the reruns that were
// queued behind a finalize of wtRoot. A teardown that started
// meanwhile drops them, the same way the dispatchers drop events
// during a teardown.
func replayReruns(st *State, wtRoot string, q QueuedReruns) {
	if q.Head == nil && len(q.Watch) == 0 {
		return
	}
	safeGo(lblWatchFinalize, wtRoot, func() {
		if q.Head != nil {
			if st.IsTeardownInFlight(wtRoot) {
				return
			}
			ctx := run_id.With(st.BgCtx, q.Head.RunID)
			if err := FinalizeWorktreeForHead(ctx, st, q.Head.RepoPath, wtRoot, q.Head.Env); err != nil {
				slog.Warn("queued head-triggered finalize", "wt", wtRoot, "err", err)
			}
			return
		}
		for _, r := range q.Watch {
			if st.IsTeardownInFlight(wtRoot) {
				return
			}
			ctx := run_id.With(st.BgCtx, r.RunID)
			if err := FinalizeWorktreeForWatch(ctx, st, r.RepoPath, wtRoot, r.Store, r.Env); err != nil {
				slog.Warn("queued watcher-triggered finalize", "wt", wtRoot, "store", r.Store, "err", err)
			}
		}
	})
}

// watchRunOptions narrows base to the store a watch re-prepare
// matched while the worktree is ready; otherwise every store runs.
func watchRunOptions(prior store.Event, storeID string, base prepare.RunOptions) prepare.RunOptions {
	if state, _ := store.DeriveWorktreeState(prior); state != store.StateReady {
		return base
	}
	base.OnlyStore = storeID
	return base
}

// unlessCancelled drops err when ctx was cancelled by a teardown
// preempt: a run stopped that way is a clean stop, not a failure. A run
// stalled or interrupted (the daemon stopping) keeps its error,
// annotated with why it was halted.
func unlessCancelled(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	if preempted(ctx) {
		return nil
	}
	return fmt.Errorf("%w: %w", haltCause(ctx), err)
}

// stopBefore is a phase-boundary checkpoint. When a concurrent
// TeardownWorktree has fired `cancel`, it records a
// worktree:create:cancel event naming the phase about to be skipped,
// plus the error the interrupted step returned on the way out (usually
// the cancellation itself), and reports a clean stop (true, nil); the
// teardown's own events close the worktree's state. Any other halt (the
// watchdog stalled the work, the daemon is stopping) is a stop with
// that cause as its error, so the run is recorded as failed instead of
// left reading `preparing` (#237).
func stopBefore(ctx context.Context, st *State, phase string, repoID, wtID int64, interrupted error) (bool, error) {
	if ctx.Err() == nil {
		return false, nil
	}
	if !preempted(ctx) {
		return true, fmt.Errorf("stopped before %s: %w", phase, haltCause(ctx))
	}
	var payload map[string]string
	if interrupted != nil {
		payload = map[string]string{"interrupted_error": interrupted.Error()}
	}
	if err := st.Store.WriteEvent(context.WithoutCancel(ctx), store.LevelWarn, store.EvtWorktreeCreateCancel,
		"finalize aborted before "+phase, repoID, wtID, "", 0, payload); err != nil {
		slog.Warn("record the preempted finalize", "wt_id", wtID, "phase", phase, "err", err)
	}
	return true, nil
}

func haltedDuringHooks(ctx context.Context, st *State, next string, repoID, wtID int64, hookErr error) (done bool, err error) {
	stop, err := stopBefore(ctx, st, next, repoID, wtID, hookErr)
	if !stop {
		return false, hookErr
	}
	return err == nil, err
}

// preempted reports whether ctx was cancelled by a teardown preempt.
func preempted(ctx context.Context) bool {
	return ctx.Err() != nil && errors.Is(context.Cause(ctx), errFinalizePreempted)
}

// afterPrepare settles a finished prepare against its lease's stall and
// returns the context the run continues on with the prepare's error. A
// stalled prepare that failed returns its error with the stall; one
// that succeeded despite the stall cancel was not wedged, so the lease
// is renewed and the run carries on. A teardown preempt is left to the
// caller's next stopBefore.
func afterPrepare(lease *finalizeLease, prepErr error) (context.Context, error) {
	stalled := stallCause(lease.ctx)
	switch {
	case stalled == nil:
		return lease.ctx, prepErr
	case prepErr == nil:
		return lease.renew(), nil
	}
	return lease.ctx, fmt.Errorf("%w: %w", stalled, prepErr)
}

// loadSettledConfig finishes a checkout that is still pending in wtRoot
// and waits for a git operation rewriting it to finish, then loads the
// worktree's resolved config.
func loadSettledConfig(ctx context.Context, repoRoot, wtRoot string) (config.Config, error) {
	if err := worktree.FinishCheckout(ctx, wtRoot); err != nil {
		return config.Config{}, err
	}
	if err := awaitIndexUnlocked(ctx, wtRoot, indexLockWait, indexLockPoll); err != nil {
		return config.Config{}, err
	}
	return resolve.LoadResolvedForWorktree(repoRoot, wtRoot)
}

// watchPrepareOptions returns the prepare options of a watch re-prepare
// of the worktree, and run=false when it must not prepare: its setup
// failed and has not succeeded since (recorded as a watch skip), or a
// store read failed (returned as the error).
func watchPrepareOptions(
	ctx context.Context,
	st *State,
	wtRoot string,
	repoID, wtID int64,
	storeID string,
) (opts prepare.RunOptions, run bool, err error) {
	setupFailure, setupFailed, err := st.Store.SetupFailure(ctx, wtID)
	if err != nil {
		return prepare.RunOptions{}, false, err
	}
	if setupFailed {
		_ = st.Store.WriteEvent(ctx, store.LevelWarn, store.EvtWatchSkip,
			"watch re-prepare skipped: the last finalize failed before it prepared the databases, "+
				"so they stay as it left them until `treeman worktree setup` succeeds",
			repoID, wtID, "", 0, map[string]string{"store": storeID, "failure": setupFailure.Message})
		return prepare.RunOptions{}, false, nil
	}
	prior, err := st.Store.LatestWorktreeStateEvent(ctx, wtID)
	if err != nil {
		return prepare.RunOptions{}, false, err
	}
	return watchRunOptions(prior, storeID, st.finalizeRunOptions(wtRoot)), true, nil
}

// FinalizeWorktreeForWatch is the watcher-driven re-prepare path.
// Called when a file matching one of the owning store's
// `inputs:` globs changes. Re-applies patches (cheap, idempotent)
// and re-runs prepare scoped to the matched store while the
// worktree is ready, every store otherwise. The cache-
// hit / cold-build decision is derived purely from the input hash
// fingerprint — no force-rebuild override.
//
// An empty storeID, or one the reloaded config no longer declares,
// re-prepares every store.
//
// Setup hooks are NOT re-run by this path — they're for
// initial worktree setup, not edit-driven re-prep. Use the regular
// `FinalizeWorktree` (e.g. `treeman worktree setup`) when hooks need
// to fire. A dormant worktree has no databases to rebuild, so nothing
// runs for it.
func FinalizeWorktreeForWatch(
	ctx context.Context,
	st *State,
	repoPath, worktreePath string,
	storeID string,
	inheritedEnv map[string]string,
) error {
	setUp, err := st.Store.WorktreeAtPathSetUp(ctx, repoPath, worktreePath)
	if err != nil {
		return err
	}
	if !setUp {
		slog.Info("watch re-prepare skipped: the worktree is dormant", "wt", worktreePath, "store", storeID)
		return nil
	}
	return rePrepareForWatch(ctx, st, repoPath, worktreePath, storeID, inheritedEnv)
}

func rePrepareForWatch(
	ctx context.Context,
	st *State,
	repoPath, worktreePath string,
	storeID string,
	inheritedEnv map[string]string,
) (err error) {
	repoRoot := repoPath
	wtRoot := worktreePath
	var (
		cfg     config.Config
		release func()
		lease   *finalizeLease
	)
	failure := finalizeFailure{repoRoot: repoRoot, wtRoot: wtRoot, phase: store.FinalizeEngines}
	defer func() {
		if release != nil {
			release()
		}
	}()
	defer func() {
		if err == nil {
			return
		}
		err = lease.annotate(err)
		failure.err = err
		recordFinalizeFailure(ctx, st, &cfg, failure)
	}()

	ctx = withTrigger(ctx, trigger{Source: triggerFileChange})
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// Same PATH pin as FinalizeWorktree — this watcher path re-applies
	// patches (EnsureFilter → `git add --renormalize` → clean filter)
	// and runs on st.BgCtx with no inherited override.
	ctx = git_cmd.WithPath(ctx, inheritedEnv["PATH"])
	claimed := st.MarkFinalizeInFlightOrQueue(wtRoot, cancel, WatchRerun{
		RepoPath: repoRoot,
		Store:    storeID,
		Env:      inheritedEnv,
		RunID:    run_id.From(ctx),
	})
	if !claimed {
		slog.Info("watch re-prepare queued behind in-flight finalize", "wt", wtRoot, "store", storeID)
	}
	release, err = beginFinalize(ctx, st, wtRoot, claimed, scopeSetup)
	if release == nil {
		return err
	}
	summary := &hooks.Summary{}
	lease = st.leaseFinalize(context.WithValue(ctx, hookSummaryKey{}, summary), wtRoot)
	defer lease.end()
	ctx = lease.ctx

	// A watched input changing is often git rewriting the tree (merge,
	// checkout, pull). loadSettledConfig waits for it to finish so config
	// and inputs are read from the settled tree, not halfway through
	// (#173).
	if cfg, err = loadSettledConfig(ctx, repoRoot, wtRoot); err != nil {
		return unlessCancelled(ctx, err)
	}
	repoID, err := st.Store.EnsureRepo(ctx, repoRoot, filepath.Base(repoRoot))
	if err != nil {
		return err
	}
	// Routing through the same helper as FinalizeWorktree so a
	// watcher-driven re-prepare on the main worktree applies the
	// per-context overlay + uses the main_<branch> slug. Without
	// this, a touch on a watched migration in the repo root would
	// rebuild against a path-hash-keyed DB while the rest of the
	// system addresses main_<branch>.
	id, err := worktree.ResolveIdentity(ctx, st.Store, &cfg, repoRoot, wtRoot, detectBranch(wtRoot), repoID)
	if err != nil {
		return err
	}
	sl, wtID := id.Slug, id.WtID
	failure.repoID, failure.wtID, failure.slugVal = repoID, wtID, sl.Value

	// Same defer guard as FinalizeWorktree: a merge/rebase writes
	// conflict markers into tracked input files, which trips this
	// watcher path. Re-preparing against `<<<<<<<`-laced migrations
	// fails and pins the worktree to `failed`. Skip; the HEAD watcher
	// re-runs the full finalize once the op clears.
	if deferIfGitOp(ctx, st, "watch re-prepare deferred", repoRoot, wtRoot, repoID, wtID) {
		return nil
	}

	// Re-apply patches through the same helper the full finalize uses,
	// so the clean filter is re-asserted afterwards. patcher.Apply
	// writes the file even when the content is unchanged, which moves
	// size+mtime and so stales the index stat cache; without the
	// `git add --renormalize` in EnsureFilter the file then reports as
	// modified in `git status` forever.
	// Skipped for the main worktree — see FinalizeWorktree for why
	// the canonical clone's files are left untouched.
	if len(cfg.PatchRules()) > 0 && !id.IsMain {
		applyFinalizePatches(ctx, st, &cfg, wtRoot, sl, repoID, wtID)
	}

	if len(cfg.Stores) == 0 {
		return nil
	}
	if ctx.Err() != nil {
		return unlessCancelled(ctx, ctx.Err())
	}
	if _, declared := cfg.Stores[storeID]; !declared {
		storeID = ""
	}
	opts, run, err := watchPrepareOptions(ctx, st, wtRoot, repoID, wtID, storeID)
	if !run {
		return err
	}
	// Bracketed by the same finalize lifecycle events as a full
	// finalize: the clones stay stale until the re-prepare lands, so the
	// worktree must read `preparing`, then `ready` or `error`, never a
	// `ready` that hides a rebuild in flight or one that failed (#169).
	_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateStart,
		watchRePrepareStartMessage, repoID, wtID, "", 0, triggerPayload(ctx))
	// The fingerprint hashes every declared input + dump + the
	// migrate/seed run-strings. If anything changed, prepare cold-
	// builds; otherwise cache-hits. No separate force-rebuild knob.
	var prepErr error
	failure.enginesTouched = true
	_, prepErr = st.prepareLinked(reachability.WithStartupWait(ctx), &cfg, wtRoot, sl,
		repoID, wtID, inheritedEnv, opts)
	ctx, prepErr = afterPrepare(lease, prepErr)
	if prepErr != nil && !preempted(ctx) {
		return fmt.Errorf("prepare (watch-trigger): %w", prepErr)
	}
	// Post-engine hooks fire on this path too: a watcher-driven
	// re-prepare mutates DB content just like the full finalize, so
	// hooks that react to fresh data (cache flushes etc.) must run —
	// this was the one prepare path that skipped them.
	if stop, err := stopBefore(ctx, st, "post-hooks", repoID, wtID, prepErr); stop {
		return err
	}
	target := hookTarget{cfg: &cfg, repoRoot: repoRoot, wtRoot: wtRoot, repoID: repoID, id: id}
	if err := runTriggerActions(ctx, st, hooks.Ready, &cfg, target, inheritedEnv); err != nil {
		if _, err := haltedDuringHooks(ctx, st, "completion", repoID, wtID, err); err != nil {
			return fmt.Errorf("post-hooks (watch-trigger): %w", err)
		}
		return nil
	}
	st.restartServices(wtRoot)
	summary.Emit(ctx, st.Store, repoID, wtID, watchRePrepareCompleteMessage)
	return nil
}

// TeardownWorktree mirrors FinalizeWorktree for `treeman worktree delete`.
// A worktree that was set up runs its delete hooks, then
// its checkout is removed and the delete ends; its engine cleanup (the
// namespace drops and the deleted hooks) follows in the
// background under a lifecycle slot. A dormant one ran no setup hook
// and holds no engine state, so its teardown is the checkout removal
// alone. Neither takes a slot before the checkout is gone. All in the
// daemon's runtime so the CLI returns immediately.
//
// Mutex scope: the per-repo teardown mutex is held ONLY across the
// git operations that touch the shared <common>/worktrees/ admin
// directory. Delete hooks and engine cleanups are per-worktree work,
// so two simultaneous teardowns of the same repo run them in parallel.
//
// Heavy rm-rf is offloaded to a background reaper: the worktree is
// atomically renamed into a trash directory on the same filesystem
// (O(1)), then `git worktree prune` unregisters the admin entry,
// then a detached goroutine deletes the trashed tree at SCHED_IDLE +
// ionice idle class. The user-visible teardown finishes in
// milliseconds even on a Laravel vendor+node_modules checkout.
//
// Watchers die FIRST — before the per-repo mutex, before any config
// load. The in-flight marker tells the lifecycle watcher to skip
// spawning an orphan teardown when its admin-dir REMOVE event fires
// during the git prune step.
func TeardownWorktree(
	ctx context.Context,
	st *State,
	repoPath, worktreePath string,
	force bool,
	inheritedEnv map[string]string,
) error {
	return teardownWorktree(ctx, st, repoPath, worktreePath, force, inheritedEnv, nil)
}

// beforeTeardown runs once a teardown reads as started and before it
// touches the worktree; its failure fails the teardown with the
// worktree intact. Nil runs nothing.
type beforeTeardown func(context.Context) error

func teardownWorktree(
	ctx context.Context,
	st *State,
	repoPath, worktreePath string,
	force bool,
	inheritedEnv map[string]string,
	before beforeTeardown,
) (err error) {
	repoRoot := repoPath
	wtRoot := worktreePath

	st.UnregisterWtWatcher(wtRoot)
	if !st.MarkTeardownInFlight(wtRoot) {
		return nil
	}
	defer st.UnmarkTeardownInFlight(wtRoot)

	preemptFinalize(ctx, st, wtRoot)
	if err := st.services.closeWorktree(ctx, wtRoot); err != nil {
		slog.Warn("teardown: services not stopped; the next daemon start sweeps their pidfiles", "wt", wtRoot, "err", err)
	}
	if err := st.privateServers.closeWorktree(ctx, wtRoot); err != nil {
		slog.Warn("teardown: private servers not removed; the next daemon start removes them", "wt", wtRoot, "err", err)
	}

	repoID, err := st.Store.LookupRepoID(ctx, repoRoot)
	if err != nil {
		return err
	}
	row, err := lookupWorktreeByPath(ctx, st.Store, wtRoot)
	if err != nil {
		return err
	}
	if row.ID == 0 {
		// No DB row at all — nothing to tear down from treeman's
		// side. Still honour --force by letting git reap a stale
		// checkout if one happens to remain on disk.
		if force {
			cfg, err := resolve.LoadResolvedForWorktree(repoRoot, wtRoot)
			if err != nil {
				return err
			}
			st.withRepoTeardown(repoPath, func() {
				gitArgs := []string{"-C", repoRoot, "worktree", "remove", "--force", wtRoot}
				_ = lowPriorityCommand(ctx, "git", gitArgs).Run()
				// RemoveWorktreeTree (not just pruneEmptyParentsBelow) so
				// untracked bring-in / hook-generated leftovers don't strand
				// and block the next create — see reap.go's fallback path.
				worktree.RemoveWorktreeTree(wtRoot, worktreesRootOf(cfg.Worktrees.Root, repoRoot))
			})
		}
		return nil
	}
	if row.Deleted {
		// Row already marked deleted. Two sub-cases:
		//   - working tree gone too → fully cleaned up, no-op.
		//   - working tree still on disk → orphan from an earlier
		//     aborted teardown (or from before the EnsureWorktree
		//     resurrection fix). Run the full sequence anyway —
		//     every step below is idempotent so the second pass
		//     just finishes what the first one didn't.
		if _, statErr := os.Stat(wtRoot); statErr != nil {
			return nil
		}
		slog.Info("teardown: orphan recovery — row deleted but working tree on disk",
			"wt", wtRoot, "id", row.ID)
	}
	setUp, err := st.Store.WorktreeSetUp(ctx, row.ID)
	if err != nil {
		return fmt.Errorf("teardown of %s: %w", wtRoot, err)
	}
	req := teardownRequest{repoRoot: repoRoot, wtRoot: wtRoot, repoID: repoID, row: row, force: force, before: before}
	defer func() {
		if err == nil {
			return
		}
		if ctx.Err() != nil {
			slog.Warn("teardown stopped by daemon shutdown; the next daemon start resumes it", "wt", wtRoot, "err", err)
			return
		}
		_ = st.Store.WriteEvent(context.WithoutCancel(ctx), store.LevelError, store.EvtWorktreeDeleteError,
			err.Error(), repoID, row.ID, "", 0, map[string]string{"worktree_path": wtRoot})
	}()
	if !setUp {
		return teardownDormantWorktree(ctx, st, req)
	}
	return teardownSetUpWorktree(ctx, st, req, inheritedEnv)
}

// teardownRequest names the worktree a teardown removes and how.
type teardownRequest struct {
	repoRoot, wtRoot string
	repoID           int64
	row              store.WorktreeRow
	force            bool
	before           beforeTeardown
}

// start records the teardown as started, then runs its before step.
func (r teardownRequest) start(ctx context.Context, st *State, message string) error {
	r.writeStart(ctx, st, message)
	if r.before == nil {
		return nil
	}
	return r.before(ctx)
}

func (r teardownRequest) writeStart(ctx context.Context, st *State, message string) {
	_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeDeleteStart,
		message, r.repoID, r.row.ID, "", 0, triggerPayload(ctx))
}

func (r teardownRequest) loadConfig() (config.Config, error) {
	cfg, err := resolve.LoadResolvedForWorktree(r.repoRoot, r.wtRoot)
	if err != nil {
		return config.Config{}, fmt.Errorf("load config for teardown of %s: %w", r.wtRoot, err)
	}
	return cfg, nil
}

func teardownDormantWorktree(ctx context.Context, st *State, req teardownRequest) error {
	if err := req.start(ctx, st, "dormant worktree: checkout removal beginning"); err != nil {
		return err
	}
	cfg, err := req.loadConfig()
	if err != nil {
		return err
	}
	return st.removeCheckout(ctx, req, worktreesRootOf(cfg.Worktrees.Root, req.repoRoot))
}

// teardownSetUpWorktree runs the delete hooks in the
// checkout, removes it and leaves the engines to a background cleanup
// under a lifecycle slot: the path and the ports are free as soon as
// the hooks have run.
func teardownSetUpWorktree(ctx context.Context, st *State, req teardownRequest, inheritedEnv map[string]string) error {
	if err := req.start(ctx, st, "delete hooks + checkout removal beginning; engine cleanup follows in the background"); err != nil {
		return err
	}
	cfg, err := req.loadConfig()
	if err != nil {
		return err
	}
	row := req.row
	target := hookTarget{
		cfg: &cfg, repoRoot: req.repoRoot, wtRoot: req.wtRoot, repoID: req.repoID,
		id: worktree.Identity{Slug: slug.Slug{Value: row.Slug}, WtID: row.ID, Branch: row.Branch, IsMain: row.IsMain},
	}
	if err := runTriggerActions(ctx, st, hooks.Delete, &cfg, target, inheritedEnv); err != nil {
		slog.Warn("teardown hooks failed; teardown continues", "trigger", hooks.Delete, "wt", req.wtRoot, "err", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return st.retireThenClean(ctx, &cfg, req.cleanupTarget(inheritedEnv), func() error {
		return st.removeCheckout(ctx, req, worktreesRootOf(cfg.Worktrees.Root, req.repoRoot))
	})
}

func (r teardownRequest) cleanupTarget(env map[string]string) engine_cleanup.Target {
	return engine_cleanup.Target{
		RepoRoot: r.repoRoot, WtPath: r.wtRoot, Slug: r.row.Slug,
		RepoID: r.repoID, WtID: r.row.ID, IsMain: r.row.IsMain, Env: env,
	}
}

// removeCheckout renames the checkout into the trash, releases its
// ports, marks its row deleted and ends the delete. Once it starts it
// finishes even if shutdown starts meanwhile, so git, the trash and the
// registry never disagree; shutdown waits for it.
func (st *State) removeCheckout(ctx context.Context, req teardownRequest, worktreesRoot string) error {
	ctx = context.WithoutCancel(ctx)

	// Acquire the per-repo mutex only for the git operations — they
	// touch the shared <common>/worktrees/ admin tree and aren't
	// parallel-safe.
	var trashPath string
	var removeErr error
	st.withRepoTeardown(req.repoRoot, func() {
		trashPath, removeErr = removeWorktreeViaTrash(ctx, req.repoRoot, req.wtRoot, worktreesRoot, req.force)
		pruneEmptyParentsBelow(req.wtRoot, worktreesRoot)
	})

	if removeErr != nil && !req.force {
		return fmt.Errorf("worktree remove: %w (pass --force to override)", removeErr)
	}

	// Physically drop the port reservations so the freed ports can be
	// re-used by the next allocation. Soft-deleting the worktree row is
	// not enough: the row still holds its port (one row per port), so
	// the freed port silently climbs out of the range. Mirror the CLI
	// inline path.
	if err := st.Store.ReleaseWorktreePorts(ctx, req.row.ID); err != nil {
		slog.Warn("release worktree ports (freed ports stay blocked for reallocation)", "wt", req.wtRoot, "err", err)
	}

	if trashPath != "" {
		scheduleBackgroundReap(st, req.repoRoot, trashPath)
	}
	if err := st.Store.MarkWorktreeDeleted(ctx, req.row.ID); err != nil {
		return fmt.Errorf("mark worktree %s deleted in the registry: %w", req.wtRoot, err)
	}
	_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeDeleteEnd,
		"daemon-detached teardown complete",
		req.repoID, req.row.ID, "", 0, nil)
	return nil
}

// worktreesRootOf resolves the configured worktrees.root (default
// `.worktrees`) against the main repo. Mirrors resolveWorktreesRoot
// in cmd/treeman/cmd — duplicated here so the daemon doesn't need to
// import the CLI package.
func worktreesRootOf(raw, repoRoot string) string {
	if raw == "" {
		raw = ".worktrees"
	}
	if filepath.IsAbs(raw) {
		return raw
	}
	return filepath.Join(repoRoot, raw)
}

// pruneEmptyParentsBelow walks up from `start` removing now-empty
// directories until we leave `wtRoot`. Mirrors the CLI helper —
// daemon-side teardown needs the same cleanup so `.worktrees/feature/`
// doesn't linger after the leaf is removed.
func pruneEmptyParentsBelow(start, wtRoot string) {
	if start == "" || wtRoot == "" {
		return
	}
	parent := filepath.Dir(start)
	for {
		rel, err := filepath.Rel(wtRoot, parent)
		if err != nil || rel == "." || rel == ".." || len(rel) >= 3 && rel[:3] == "../" {
			return
		}
		if err := os.Remove(parent); err != nil {
			return
		}
		parent = filepath.Dir(parent)
	}
}

// lowPriorityCommand wraps an exec.CommandContext invocation so the
// child runs at low CPU + I/O + scheduler priority. Used for the
// background rm reaper and the rare git-worktree-remove fallback —
// `rm -rf` of vendor/ + node_modules/ is ~250k inode unlinks back-
// to-back, which without these wrappers can starve foreground apps
// long enough to look like a system freeze.
//
// Layering, outermost first: `chrt -i 0 ionice -c 3 nice -n 19 <cmd>`.
//   - `chrt -i 0` puts the process in SCHED_IDLE — Linux only,
//     deeper than `nice -n 19` (SCHED_IDLE only runs when *nothing*
//     else wants CPU, including other niced processes).
//   - `ionice -c 3` is the idle I/O class — disk bandwidth only when
//     nothing else wants it.
//   - `nice -n 19` is the lowest CPU priority (used as a fallback on
//     systems without chrt).
//
// Each layer is optional: when the binary is missing we drop it and
// keep the rest. macOS shells usually carry `nice` but not `ionice`
// or `chrt`, so the nice-only fallback still gives partial relief.
func lowPriorityCommand(ctx context.Context, name string, args []string) *exec.Cmd {
	var prefix []string
	if p, err := exec.LookPath("chrt"); err == nil {
		prefix = append(prefix, p, "-i", "0")
	}
	if p, err := exec.LookPath("ionice"); err == nil {
		prefix = append(prefix, p, "-c", "3")
	}
	if p, err := exec.LookPath("nice"); err == nil {
		prefix = append(prefix, p, "-n", "19")
	}
	if len(prefix) == 0 {
		return exec.CommandContext(ctx, name, args...)
	}
	// First prefix element becomes the executable; the rest of the
	// prefix + the original (name, args) become its arguments.
	cmdArgs := append([]string{}, prefix[1:]...)
	cmdArgs = append(cmdArgs, name)
	cmdArgs = append(cmdArgs, args...)
	return exec.CommandContext(ctx, prefix[0], cmdArgs...)
}

// hookTarget is the worktree a trigger's actions run for.
type hookTarget struct {
	cfg              *config.Config
	repoRoot, wtRoot string
	repoID           int64
	id               worktree.Identity
	forceSetup       bool
}

// worktree is the target as its hooks see it, built when a trigger
// runs so an after-engines hook sees the private servers prepare just
// started.
func (t hookTarget) worktree(ctx context.Context, st *State) (hooks.Worktree, error) {
	return worktree.HookWorktree(ctx, st.Store, t.cfg, t.repoRoot, t.wtRoot, t.id)
}

// runTriggersActions runs each trigger's actions in order via
// runTriggerActions, stopping at the first error.
func runTriggersActions(
	ctx context.Context,
	st *State,
	triggers []hooks.Trigger,
	target hookTarget,
	inheritedEnv map[string]string,
) error {
	for _, trigger := range triggers {
		if err := runTriggerActions(ctx, st, trigger, target.cfg, target, inheritedEnv); err != nil {
			return err
		}
	}
	return nil
}

func runTriggerActions(
	ctx context.Context,
	st *State,
	trigger hooks.Trigger,
	cfg *config.Config,
	target hookTarget,
	inheritedEnv map[string]string,
) error {
	if trigger == hooks.Setup && len(cfg.Setup) == 0 {
		return nil
	}
	if trigger != hooks.Setup && len(trigger.Entries(cfg)) == 0 {
		return nil
	}
	hw, err := target.worktree(ctx, st)
	if err != nil {
		return fmt.Errorf("%s: %w", trigger, err)
	}
	progress.Report(ctx)
	var (
		out    hooks.RunOutcome
		runIDs []int64
	)
	if trigger == hooks.Setup {
		seed := func(ctx context.Context, name, hash string) {
			donor, _, err := setupPkg.Seed(ctx, st.Store, target.repoID, target.wtRoot, name, cfg.Setup[name], hash, st.createRetryBlocked)
			if err != nil {
				slog.Warn("seed setup step outputs", "step", name, "wt", target.wtRoot, "err", err)
				return
			}
			if donor != "" {
				slog.Info("seeded setup step outputs", "step", name, "wt", target.wtRoot, "donor", donor)
			}
		}
		if target.forceSetup {
			out, runIDs, err = hooks.RunSetupTriggerForcedWithSeed(
				ctx, st.Store, target.repoID, target.id.WtID, cfg.Setup, hw, inheritedEnv, seed)
		} else {
			out, runIDs, err = hooks.RunSetupTriggerWithSeed(
				ctx, st.Store, target.repoID, target.id.WtID, cfg.Setup, hw, inheritedEnv, seed)
		}
	} else {
		out, runIDs, err = hooks.RunTriggerEntries(
			ctx,
			st.Store,
			target.repoID,
			target.id.WtID,
			trigger,
			trigger.Entries(cfg),
			hw,
			inheritedEnv,
		)
	}
	progress.Report(ctx)
	if summary, ok := ctx.Value(hookSummaryKey{}).(*hooks.Summary); ok {
		summary.Record(trigger, out, runIDs)
	}
	return err
}

// detectBranch reads the worktree's HEAD file (fork-free, via
// gitenv) and returns the branch name, empty when detached or
// unreadable.
func detectBranch(worktree string) string {
	return git_env.DetectBranch(context.Background(), worktree)
}

// waitForCheckoutSettled blocks until every top-level entry recorded in
// HEAD exists on disk inside wtRoot, or `timeout` elapses. Run before
// firing setup hooks so a hook with a `cwd: <subdir>` action never
// races a still-running `git worktree add` that hasn't reached that
// subdir yet. CLI-triggered finalize already completed git checkout
// before this point, so the first probe succeeds instantly; the wait
// only kicks in on the watcher-triggered path.
//
// Always emits a `worktree:create:checkout` event so the stage is never invisible:
// at info level when the wait was non-trivial (>50ms) so a slow checkout
// stands out, at debug otherwise (the instant CLI-triggered path).
func waitForCheckoutSettled(ctx context.Context, st *State, wtRoot string, repoID, wtID int64, timeout time.Duration) error {
	started := time.Now()
	deadline := started.Add(timeout)
	// HEAD's top-level entry list is fixed for the duration of the wait,
	// so the `git ls-tree` subprocess runs at most once (after .git
	// appears); every later iteration is stat-only.
	var (
		entries     []string
		haveEntries bool
	)
	for {
		if !haveEntries {
			entries, haveEntries = checkoutEntries(ctx, wtRoot)
		}
		if haveEntries && entriesPresent(wtRoot, entries) {
			waited := time.Since(started)
			level := store.LevelDebug
			if waited > 50*time.Millisecond {
				level = store.LevelInfo
			}
			_ = st.Store.WriteEvent(ctx, level, store.EvtWorktreeCreateCheckout,
				fmt.Sprintf("git worktree add settled after %dms", waited.Milliseconds()),
				repoID, wtID, "", waited.Milliseconds(), map[string]any{
					"waited_ms": waited.Milliseconds(),
				})
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("git worktree add did not settle in %s; top-level HEAD entries missing under %s", timeout, wtRoot)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(75 * time.Millisecond):
		}
	}
}

// checkoutEntries lists HEAD's top-level paths for wtRoot. ok is false
// while .git is still missing (worktree add hasn't started writing);
// once .git exists the result is cacheable — an unborn HEAD /
// pre-commit repo yields (nil, true), meaning nothing to wait for.
func checkoutEntries(ctx context.Context, wtRoot string) (entries []string, ok bool) {
	if _, err := os.Stat(filepath.Join(wtRoot, ".git")); err != nil {
		return nil, false
	}
	out, err := exec.CommandContext(ctx, "git", "-C", wtRoot, "ls-tree", "--name-only", "HEAD").Output()
	if err != nil {
		// Unborn HEAD / pre-commit repo: nothing to wait for.
		return nil, true
	}
	for name := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if name != "" {
			entries = append(entries, name)
		}
	}
	return entries, true
}

// entriesPresent reports whether every top-level path in HEAD exists
// on disk inside wtRoot. `git worktree add` writes the entries in tree
// order, so the LAST one to appear is the latest top-level entry — once
// every one is present the working tree is materialized.
func entriesPresent(wtRoot string, entries []string) bool {
	for _, name := range entries {
		if _, err := os.Stat(filepath.Join(wtRoot, name)); err != nil {
			return false
		}
	}
	return true
}
