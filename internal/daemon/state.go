package daemon

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/safe_go"
)

// State holds everything the RPC dispatch needs: the SQLite store,
// the watcher registry (one entry per registered repo + one entry
// per active worktree), startup metadata. Threaded into RPC handlers
// as a pointer.
type State struct {
	Store         *store.Store
	StartedAtUnix int64
	PID           uint32

	// BgCtx is the daemon-lifetime context. Async work spawned by
	// RPC handlers (finalize, teardown, watcher dispatch) must use
	// this — not the per-request ctx, which dies when the client
	// connection closes, and not context.Background(), which
	// orphans the work on shutdown.
	BgCtx context.Context

	// SyncFinalize forces worktree-create's hooks+prepare tail to run
	// synchronously instead of in a detached goroutine. The real daemon
	// leaves this false (fast return; the tail outlives the RPC). The
	// in-process executor (RunPlanInProcess, used by the CLI/MCP when no
	// daemon is reachable) sets it true so the tail completes before the
	// ephemeral State + store are torn down.
	SyncFinalize bool

	mu                sync.Mutex
	watchers          map[string]*WatcherEntry
	wtWatchers        map[string]*WatcherEntry
	lifecycleWatchers map[string]*WatcherEntry

	// teardownMu serialises wt-teardown goroutines per repo so two
	// fast-fire teardowns on the same repo can't run concurrent
	// `git worktree remove --force` + parallel DROP DATABASE storms
	// — that combination on a Laravel-sized vendor/ + node_modules/
	// (~250k file unlinks) saturated the I/O queue badly enough to
	// require a forced shutdown in field testing.
	teardownMu  sync.Mutex
	teardownLks map[string]*sync.Mutex

	// prepareMu/prepareLks serialise ENGINE-PREPARE work per worktree.
	// Four independent entry points reach prepare.Run for the same
	// worktree — the finalize pipeline, the watcher-driven re-prepare,
	// a queued `prepare` task, and `db reset` — and only the first two
	// excluded each other (via MarkFinalizeInFlight). So a `treeman
	// prepare` issued while the HEAD watcher was already re-preparing
	// after a merge ran two builds against the same source database:
	// one DROP+CREATEs and dump-loads while the other creates tables in
	// it ("Table 'x' already exists") and then runs migrate against a
	// schema whose framework ledger the other half had not written yet
	// ("Duplicate column name", issue #28). Per-worktree, not per-repo:
	// two worktrees own disjoint databases and should still build in
	// parallel.
	prepareMu  sync.Mutex
	prepareLks map[string]*sync.Mutex

	// inFlightTeardowns is the set of worktree paths whose primary
	// TeardownWorktree is currently running. The lifecycle watcher's
	// onRemove consults this so the fsnotify REMOVE event fired by
	// `git worktree remove` doesn't spawn a duplicate orphan teardown
	// behind the primary's mutex.
	//
	// inFlightFinalizes maps wtPath → cancel func of the FinalizeWorktree
	// goroutine running for that path. Teardown calls CancelFinalize
	// before its own work so a late-arriving prepare can't resurrect
	// state (DB + registry row) after the worktree has been deleted.
	//
	// inFlightCreates counts worktree_create tasks per repo path that are
	// between `git worktree add` and registering the row. The lifecycle
	// watcher defers its CREATE handling while the count is non-zero, so
	// a slow checkout (>debounce) can't let it register + finalize the
	// worktree first with an empty env, starving prepare of the CLI's
	// PATH (#122).
	inFlightMu        sync.Mutex
	inFlightTeardowns map[string]struct{}
	inFlightFinalizes map[string]inFlightFinalize
	inFlightCreates   map[string]int

	// cloneSlots caps the clone restores of every prepare this daemon
	// runs, per engine server (#199).
	cloneSlots *prepare.CloneSlots

	backgroundDrops *adoptedDrops

	engineCleanups *engineCleanups

	privateServers *privateServers
	services       *serviceManager

	// lifecycleSlots caps the finalizes and teardowns running at once
	// across every repo (#223).
	lifecycleSlots *lifecycleSlots

	// reapQueuesMu guards reapQueues. Each repo gets a single worker
	// goroutine draining a buffered channel of trash paths — bursty
	// `gwtd` runs that delete five worktrees at once don't spawn five
	// parallel reapers competing for the same disk. The worker runs
	// for the daemon's lifetime; entries are append-only.
	reapQueuesMu sync.Mutex
	reapQueues   map[string]chan string

	// ConfigReloader watches `.treeman.yaml` + layered config files
	// and restarts per-repo watchers when they change. Initialised by
	// `treemand` main; nil in unit tests that exercise dispatch
	// without booting the full daemon.
	ConfigReloader *ConfigReloader

	// syncMu guards the sync-state maps below. The auto-fetch loop and
	// on-demand sync RPCs both mutate this from different goroutines;
	// a single mutex is cheaper than per-repo locks given the small
	// number of registered repos.
	syncMu sync.Mutex
	// syncBackoff[repoPath] is the wall time at which the repo becomes
	// eligible for another auto-fetch. Set after a fetch failure;
	// cleared on success. Manual `sync_now` ignores this entirely so
	// the user can override an offline-mode pause.
	syncBackoff map[string]time.Time
	// syncFailCount[repoPath] is the consecutive-failure count used to
	// derive the next backoff window (exponential, capped at 15 min).
	syncFailCount map[string]int
	// syncLastFetch[repoPath] is the unix time of the most recent
	// successful `git fetch` for the repo. Read by `sync_status` so
	// callers see staleness without scanning event history.
	syncLastFetch map[string]time.Time
	// syncLastSkip[wtPath] is the most recent skip reason emitted for
	// the worktree (dirty, no-upstream, non-ff, detached). Surfaces
	// via `sync_status` for "why didn't my branch advance?".
	syncLastSkip map[string]string
	// syncRefsDigest[repoPath] is the last-seen digest of the repo's
	// ref state (branch/upstream/track). The auto-fetch reapers only
	// run when it CHANGES — an unchanged ref set can't have orphaned
	// a durable since the last sweep.
	syncRefsDigest map[string]string

	watchdogWake chan struct{}
}

// RefsDigestChanged records `digest` as the repo's current ref state
// and reports whether it differs from the previous sweep's (absent =
// first sweep = changed).
func (st *State) RefsDigestChanged(repoPath, digest string) bool {
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	prev, seen := st.syncRefsDigest[repoPath]
	st.syncRefsDigest[repoPath] = digest
	return !seen || prev != digest
}

// inFlightFinalize is the per-path tracking record kept in
// State.inFlightFinalizes. cancel preempts the FinalizeWorktree
// goroutine via its context; startedAt is when it claimed the slot;
// lease is what FinalizeWatchdogLoop judges a stall by.
type inFlightFinalize struct {
	cancel    context.CancelCauseFunc
	startedAt time.Time
	lease     leaseState
	// watchReruns holds the watch-triggered re-prepares that arrived
	// while this finalize ran, keyed by store id ("" = every store).
	// They are handed back by UnmarkFinalizeInFlight.
	watchReruns map[string]WatchRerun
	// headRerun is the latest HEAD / git-op change that arrived while
	// this finalize ran. Its full finalize supersedes watchReruns.
	headRerun *HeadRerun
}

// HeadRerun is a HEAD-triggered finalize that found another finalize
// of its worktree in flight. The in-flight run may have read a tree
// that the checkout or merge has since replaced (#168), so it is
// replayed once that run releases instead of being dropped.
type HeadRerun struct {
	RepoPath string
	Env      map[string]string
	RunID    string
}

// QueuedReruns is what a finalize hands back on release: a full
// HEAD-triggered finalize, or the per-database watch re-prepares.
type QueuedReruns struct {
	Head  *HeadRerun
	Watch []WatchRerun
}

// WatchRerun is a watch-triggered re-prepare that found another
// finalize of its worktree in flight. Its input change may postdate
// the in-flight run's fingerprint (#128), so it is replayed once that
// run releases instead of being dropped.
type WatchRerun struct {
	RepoPath string
	// Store is the id of the store whose inputs changed; "" re-prepares
	// every store.
	Store string
	Env   map[string]string
	RunID string
}

// WatcherEntry is a running watcher: its repo, the worktree count the
// RPC layer reports through `WatcherList`, and the stop of everything
// it started. For a worktree, Inputs reports whether the fsnotify
// watcher over the databases' inputs runs next to the HEAD watcher.
type WatcherEntry struct {
	RepoPath      string
	WorktreeCount uint32
	Cancel        context.CancelFunc
	Inputs        bool
}

// NewState constructs a fresh daemon state. `bg` is the
// daemon-lifetime context — cancelled on signal/shutdown — that
// background goroutines should derive from. lifecycleSlots is
// daemon.lifecycle_slots and must be at least 1.
func NewState(bg context.Context, s *store.Store, lifecycleSlots uint) *State {
	if bg == nil {
		bg = context.Background()
	}
	st := &State{
		Store:             s,
		StartedAtUnix:     time.Now().Unix(),
		PID:               uint32(syscallPid()), //nolint:gosec // a PID is non-negative and fits uint32
		BgCtx:             bg,
		watchers:          map[string]*WatcherEntry{},
		wtWatchers:        map[string]*WatcherEntry{},
		lifecycleWatchers: map[string]*WatcherEntry{},
		teardownLks:       map[string]*sync.Mutex{},
		prepareLks:        map[string]*sync.Mutex{},
		inFlightTeardowns: map[string]struct{}{},
		inFlightFinalizes: map[string]inFlightFinalize{},
		inFlightCreates:   map[string]int{},
		cloneSlots:        prepare.NewCloneSlots(),
		lifecycleSlots:    newLifecycleSlots(lifecycleSlots),
		reapQueues:        map[string]chan string{},
		syncBackoff:       map[string]time.Time{},
		syncFailCount:     map[string]int{},
		syncLastFetch:     map[string]time.Time{},
		syncLastSkip:      map[string]string{},
		syncRefsDigest:    map[string]string{},
		watchdogWake:      make(chan struct{}, 1),
		backgroundDrops:   newAdoptedDrops(),
		engineCleanups:    newEngineCleanups(),
	}
	st.privateServers = newPrivateServers(bg, s, st.newPrivateServer, st.IsTeardownInFlight)
	st.services = newServiceManager(bg, st, st.IsTeardownInFlight)
	return st
}

// ClosePrivateServers closes every private server and removes the
// containers and datadirs they run, at daemon shutdown.
func (st *State) ClosePrivateServers(ctx context.Context) error {
	return st.privateServers.closeEvery(ctx)
}

// SyncBackoffUntil returns the wall time before which the repo should
// be skipped by the auto-fetch sweep. Zero value means "eligible now".
func (st *State) SyncBackoffUntil(repoPath string) time.Time {
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	return st.syncBackoff[repoPath]
}

// RecordSyncFailure bumps the consecutive-failure count for repoPath
// and parks the next-eligible time to `now + delay`. `delay` is
// computed by the caller (lets the auto-fetch loop reuse the same
// helper for variable backoff curves). Returns the new fail count.
func (st *State) RecordSyncFailure(repoPath string, delay time.Duration) int {
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	st.syncFailCount[repoPath]++
	st.syncBackoff[repoPath] = time.Now().Add(delay)
	return st.syncFailCount[repoPath]
}

// RecordSyncSuccess clears any backoff entry for repoPath and stamps
// the last-successful-fetch time. Called after a fetch returns nil.
func (st *State) RecordSyncSuccess(repoPath string) {
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	delete(st.syncBackoff, repoPath)
	delete(st.syncFailCount, repoPath)
	st.syncLastFetch[repoPath] = time.Now()
}

// SyncFailCount returns the consecutive-failure count for repoPath.
// 0 means the last attempt succeeded (or no attempt yet).
func (st *State) SyncFailCount(repoPath string) int {
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	return st.syncFailCount[repoPath]
}

// SyncLastFetch returns the wall time of the last successful fetch for
// repoPath. Zero value when no fetch has succeeded since daemon boot.
func (st *State) SyncLastFetch(repoPath string) time.Time {
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	return st.syncLastFetch[repoPath]
}

// RecordSyncSkip stores the most recent skip reason for a worktree so
// the sync_status RPC can surface "why didn't my branch advance?"
// without scanning event history.
func (st *State) RecordSyncSkip(wtPath, reason string) {
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	if reason == "" {
		delete(st.syncLastSkip, wtPath)
		return
	}
	st.syncLastSkip[wtPath] = reason
}

// SyncLastSkip returns the most recent skip reason for wtPath, or ""
// if the last advance succeeded (or never ran).
func (st *State) SyncLastSkip(wtPath string) string {
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	return st.syncLastSkip[wtPath]
}

// MarkTeardownInFlight records that a primary TeardownWorktree is
// running for wtPath. Returns false when an in-flight entry already
// exists (a concurrent caller beat us). The caller must invoke
// UnmarkTeardownInFlight on exit — typically with defer.
func (st *State) MarkTeardownInFlight(wtPath string) bool {
	st.inFlightMu.Lock()
	defer st.inFlightMu.Unlock()
	if _, exists := st.inFlightTeardowns[wtPath]; exists {
		return false
	}
	st.inFlightTeardowns[wtPath] = struct{}{}
	return true
}

// UnmarkTeardownInFlight clears the in-flight marker for wtPath.
func (st *State) UnmarkTeardownInFlight(wtPath string) {
	st.inFlightMu.Lock()
	delete(st.inFlightTeardowns, wtPath)
	st.inFlightMu.Unlock()
}

// WaitTeardownsDrained blocks until no teardown is in flight or ctx is
// done, and returns the paths still in flight at that point.
func (st *State) WaitTeardownsDrained(ctx context.Context) []string {
	return waitDrained(ctx, st.SnapshotInFlightTeardowns)
}

func (st *State) WaitFinalizesDrained(ctx context.Context) []string {
	return waitDrained(ctx, func() []string { return slices.Sorted(maps.Keys(st.SnapshotInFlightFinalizes())) })
}

func waitDrained(ctx context.Context, inFlight func() []string) []string {
	ticker := time.NewTicker(teardownDrainPoll)
	defer ticker.Stop()
	for {
		paths := inFlight()
		if len(paths) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return paths
		case <-ticker.C:
		}
	}
}

const teardownDrainPoll = 50 * time.Millisecond

// IsTeardownInFlight reports whether a primary teardown is currently
// running for wtPath. The lifecycle watcher uses this to skip
// spawning an orphan teardown for the same worktree.
func (st *State) IsTeardownInFlight(wtPath string) bool {
	st.inFlightMu.Lock()
	_, ok := st.inFlightTeardowns[wtPath]
	st.inFlightMu.Unlock()
	return ok
}

// MarkFinalizeInFlight records that a FinalizeWorktree goroutine is
// running for wtPath and stores its cancel func so a concurrent
// teardown can preempt it. Returns false when another finalize is
// already in flight for the same wtPath — caller should return
// early to avoid double-firing setup hooks. The caller MUST
// invoke UnmarkFinalizeInFlight on exit.
//
// Why this exists: when the lifecycle watcher is enabled, the
// `git worktree add` shelled out by `treeman worktree create` itself
// generates an fsnotify CREATE event that the watcher debounces
// and then dispatches FinalizeWorktree against. Without dedup, the
// CLI-initiated finalize and the watcher-initiated finalize run in
// parallel — both fire setup hooks (composer install, npm
// install, …) and both call prepare, fighting each other on file
// locks.
func (st *State) MarkFinalizeInFlight(wtPath string, cancel context.CancelCauseFunc) bool {
	st.inFlightMu.Lock()
	defer st.inFlightMu.Unlock()
	return st.markFinalizeLocked(wtPath, cancel)
}

// MarkFinalizeInFlightOrQueue is MarkFinalizeInFlight for the watch
// re-prepare path: when another finalize of wtPath is in flight it
// queues r on that finalize (coalesced per store) and returns
// false. Claiming and queueing share one critical section with
// UnmarkFinalizeInFlight, so a rerun can never be queued on a finalize
// that has already handed its queue back.
func (st *State) MarkFinalizeInFlightOrQueue(wtPath string, cancel context.CancelCauseFunc, r WatchRerun) bool {
	return st.markFinalizeOrQueue(wtPath, cancel, func(entry *inFlightFinalize) {
		_, all := entry.watchReruns[""]
		switch {
		case all:
			r.Store = ""
		case r.Store == "":
			clear(entry.watchReruns)
		}
		if entry.watchReruns == nil {
			entry.watchReruns = map[string]WatchRerun{}
		}
		entry.watchReruns[r.Store] = r
	})
}

// MarkFinalizeInFlightOrQueueHead is MarkFinalizeInFlightOrQueue for
// HEAD-triggered finalizes: a busy slot keeps only the latest r.
func (st *State) MarkFinalizeInFlightOrQueueHead(wtPath string, cancel context.CancelCauseFunc, r HeadRerun) bool {
	return st.markFinalizeOrQueue(wtPath, cancel, func(entry *inFlightFinalize) {
		entry.headRerun = &r
	})
}

func (st *State) markFinalizeOrQueue(wtPath string, cancel context.CancelCauseFunc, queue func(*inFlightFinalize)) bool {
	st.inFlightMu.Lock()
	defer st.inFlightMu.Unlock()
	if st.markFinalizeLocked(wtPath, cancel) {
		return true
	}
	entry := st.inFlightFinalizes[wtPath]
	queue(&entry)
	st.inFlightFinalizes[wtPath] = entry
	return false
}

func (st *State) markFinalizeLocked(wtPath string, cancel context.CancelCauseFunc) bool {
	if _, exists := st.inFlightFinalizes[wtPath]; exists {
		return false
	}
	if cancel == nil {
		cancel = func(error) {}
	}
	st.inFlightFinalizes[wtPath] = inFlightFinalize{cancel: cancel, startedAt: time.Now()}
	return true
}

// UnmarkFinalizeInFlight clears the in-flight marker for wtPath and
// returns the reruns queued on it. A queued HEAD rerun runs a full
// finalize, so it absorbs the watch reruns; otherwise they come back
// ordered by store id.
func (st *State) UnmarkFinalizeInFlight(wtPath string) QueuedReruns {
	st.inFlightMu.Lock()
	entry := st.inFlightFinalizes[wtPath]
	delete(st.inFlightFinalizes, wtPath)
	st.inFlightMu.Unlock()
	if entry.headRerun != nil {
		return QueuedReruns{Head: entry.headRerun}
	}
	reruns := slices.Collect(maps.Values(entry.watchReruns))
	slices.SortFunc(reruns, func(a, b WatchRerun) int { return cmp.Compare(a.Store, b.Store) })
	return QueuedReruns{Watch: reruns}
}

// MarkCreateInFlight records that a worktree_create task is running
// its git-front (git worktree add + registration) for repoPath. The
// caller MUST invoke the returned func when that phase ends.
func (st *State) MarkCreateInFlight(repoPath string) (unmark func()) {
	key := filepath.Clean(repoPath)
	st.inFlightMu.Lock()
	st.inFlightCreates[key]++
	st.inFlightMu.Unlock()
	return func() {
		st.inFlightMu.Lock()
		if st.inFlightCreates[key]--; st.inFlightCreates[key] <= 0 {
			delete(st.inFlightCreates, key)
		}
		st.inFlightMu.Unlock()
	}
}

// IsCreateInFlight reports whether any worktree_create task is in its
// git-front for repoPath.
func (st *State) IsCreateInFlight(repoPath string) bool {
	st.inFlightMu.Lock()
	defer st.inFlightMu.Unlock()
	return st.inFlightCreates[filepath.Clean(repoPath)] > 0
}

// IsFinalizeInFlight reports whether a FinalizeWorktree is
// currently running for wtPath. The lifecycle watcher uses this
// (alongside the active-row check) to suppress its own dispatch
// when the CLI is already handling the create.
func (st *State) IsFinalizeInFlight(wtPath string) bool {
	st.inFlightMu.Lock()
	_, ok := st.inFlightFinalizes[wtPath]
	st.inFlightMu.Unlock()
	return ok
}

// CancelFinalize fires the cancel func registered for wtPath if a
// FinalizeWorktree is currently in flight. Idempotent — safe to call
// when no finalize is running. Returns true when a cancel was fired.
//
// Called by TeardownWorktree to preempt any in-flight finalize so
// `prepare.Run` doesn't race the cleanup and resurrect databases
// after the worktree has been removed.
func (st *State) CancelFinalize(wtPath string) bool {
	st.inFlightMu.Lock()
	entry, ok := st.inFlightFinalizes[wtPath]
	st.inFlightMu.Unlock()
	if !ok || entry.cancel == nil {
		return false
	}
	entry.cancel(errFinalizePreempted)
	return true
}

// SnapshotInFlightFinalizes returns a copy of (wtPath, startedAt) for
// every FinalizeWorktree currently running. Used by the watchdog to
// detect finalizes whose owning child has wedged past the prepare
// timeout. Copying the map (rather than handing back the live one)
// keeps the inFlightMu critical section short.
func (st *State) SnapshotInFlightFinalizes() map[string]time.Time {
	st.inFlightMu.Lock()
	defer st.inFlightMu.Unlock()
	out := make(map[string]time.Time, len(st.inFlightFinalizes))
	for p, e := range st.inFlightFinalizes {
		out[p] = e.startedAt
	}
	return out
}

// WaitFinalizeCleared blocks until no FinalizeWorktree is in flight
// for wtPath or `timeout` elapses. Returns an error when the
// finalize slot is still occupied after the deadline. Used by
// TeardownWorktree to serialise after a cancelled finalize so the
// cleanup observes a stable, post-finalize state of the DB and
// registry.
func (st *State) WaitFinalizeCleared(ctx context.Context, wtPath string, timeout time.Duration) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := st.awaitFinalizeCleared(waitCtx, wtPath)
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("finalize still in flight for %s after %s", wtPath, timeout)
	}
	return err
}

// awaitFinalizeCleared blocks until no FinalizeWorktree is in flight
// for wtPath or ctx is done.
func (st *State) awaitFinalizeCleared(ctx context.Context, wtPath string) error {
	ticker := time.NewTicker(finalizeClearedPoll)
	defer ticker.Stop()
	for st.IsFinalizeInFlight(wtPath) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

const finalizeClearedPoll = 100 * time.Millisecond

// Goroutine labels for safeGo's panic logs. Same colon-hierarchy style
// as the event types in store/eventtypes.go — one constant per
// goroutine role, so the labels stay consistent and greppable instead
// of being scattered string literals. The dynamic disambiguator (a
// worktree/repo path) is passed to safeGo as `detail`, never glued
// into the label.
const (
	lblLifecycle         = "lifecycle"
	lblConfigReload      = "config:reload"
	lblPlanRun           = "plan:run"
	lblWorktreeFinalize  = "worktree:finalize"
	lblWorktreeReap      = "worktree:reap"
	lblWorktreeReapDrain = "worktree:reap:drain"
	lblEngineCleanup     = "worktree:engine-cleanup"
	lblTeardownResume    = "worktree:teardown:resume"
	lblHeadFinalize      = "head:finalize"
	lblHeadSync          = "head:sync"
	lblWatcherHead       = "watcher:head"
	lblWatcherFS         = "watcher:fs"
	lblWatchActions      = "watch:actions"
	lblWatchFinalize     = "watch:finalize"
	lblPrivateServer     = "private-server"
	lblServiceActivator  = services.GoLabelActivator
	lblServiceExit       = services.GoLabelExit
	lblServiceFollower   = services.GoLabelFollower
	lblServiceRestart    = "service:restart"
	lblCreateRetry       = "worktree:create:retry"
	lblNotify            = "notify:dispatch"
	lblPlanLane          = "plan:lane"
	lblPlanTask          = "plan:task"
	lblSubscribeHangup   = "subscribe:hangup"
)

// safeGo runs fn in a daemon goroutine with panic recovery (delegates
// to safe_go.Go). label is an lbl* constant; detail is the worktree/repo
// path the goroutine acts on ("" when process-wide).
func safeGo(label, detail string, fn func()) {
	safe_go.Go(label, detail, fn)
}

// withRepoTeardown runs fn holding the per-repo teardown mutex, which
// serialises the git operations of every TeardownWorktree for a repo
// so concurrent teardowns queue instead of fanning out disk + DB I/O.
// The unlock is deferred: a panic in fn (recovered by safego) must not
// leave every later teardown in the repo blocked forever.
func (st *State) withRepoTeardown(repoPath string, fn func()) {
	mu := st.repoTeardownLock(repoPath)
	mu.Lock()
	defer mu.Unlock()
	fn()
}

func (st *State) repoTeardownLock(repoPath string) *sync.Mutex {
	st.teardownMu.Lock()
	defer st.teardownMu.Unlock()
	mu, ok := st.teardownLks[repoPath]
	if !ok {
		mu = &sync.Mutex{}
		st.teardownLks[repoPath] = mu
	}
	return mu
}

// withWorktreePrepare runs fn holding the per-worktree engine-prepare
// mutex. Every caller that runs a prepare entry point (prepare.Run,
// RunFiltered, ResetAndReseed, ResetBranchScoped, SaveBranchScoped) for a
// worktree must go through it, so concurrent builds queue instead of
// colliding on the same source database (see prepareLks). The unlock is
// deferred: a panic in fn (recovered by safego) must not leave every
// later prepare, finalize or reset of the worktree blocked forever.
func (st *State) withWorktreePrepare(wtPath string, fn func()) {
	mu := st.worktreePrepareLock(wtPath)
	mu.Lock()
	defer mu.Unlock()
	fn()
}

func (st *State) worktreePrepareLock(wtPath string) *sync.Mutex {
	st.prepareMu.Lock()
	defer st.prepareMu.Unlock()
	mu, ok := st.prepareLks[wtPath]
	if !ok {
		mu = &sync.Mutex{}
		st.prepareLks[wtPath] = mu
	}
	return mu
}

// WatcherCount returns how many repos currently have a live watcher.
func (st *State) WatcherCount() uint32 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return uint32(len(st.watchers)) //nolint:gosec // watcher count is small and non-negative
}

// RegisterWatcher inserts (or replaces) an entry; Phase 10 wires the
// actual fsnotify spawn. The prior entry's Cancel runs after the map
// mutation and the mutex are released so watcher-goroutine cleanup
// callbacks that try to take st.mu (e.g. self-unregistering on exit)
// can't deadlock.
func (st *State) RegisterWatcher(repoPath string, e *WatcherEntry) {
	st.mu.Lock()
	prev := st.watchers[repoPath]
	st.watchers[repoPath] = e
	st.mu.Unlock()
	if prev != nil && prev.Cancel != nil {
		prev.Cancel()
	}
}

// UnregisterWatcher cancels + drops a watcher entry. Cancel runs after
// the mutex is released (see RegisterWatcher).
func (st *State) UnregisterWatcher(repoPath string) bool {
	st.mu.Lock()
	e, ok := st.watchers[repoPath]
	if !ok {
		st.mu.Unlock()
		return false
	}
	delete(st.watchers, repoPath)
	st.mu.Unlock()
	if e.Cancel != nil {
		e.Cancel()
	}
	return true
}

// ListWatchers snapshots the current watcher map for the
// WatcherList RPC.
func (st *State) ListWatchers() []WatcherSummary {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]WatcherSummary, 0, len(st.watchers))
	for k, v := range st.watchers {
		out = append(out, WatcherSummary{Repo: k, WorktreeCount: v.WorktreeCount})
	}
	return out
}

// HasWtWatcher reports whether the HEAD watcher of `wtPath` is
// registered.
func (st *State) HasWtWatcher(wtPath string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	_, ok := st.wtWatchers[wtPath]
	return ok
}

// HasInputsWatcher reports whether the inputs watcher of `wtPath` is
// registered.
func (st *State) HasInputsWatcher(wtPath string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	e, ok := st.wtWatchers[wtPath]
	return ok && e.Inputs
}

// attachInputsWatcher adds stop to the registered watcher entry of
// wtPath and marks it as running the inputs watcher. It reports false,
// attaching nothing, when wtPath has no entry or its entry already runs
// one; the caller then owns stop.
func (st *State) attachInputsWatcher(wtPath string, stop func()) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	e, ok := st.wtWatchers[wtPath]
	if !ok || e.Inputs {
		return false
	}
	headStop := e.Cancel
	st.wtWatchers[wtPath] = &WatcherEntry{
		RepoPath: e.RepoPath,
		Cancel: func() {
			headStop()
			stop()
		},
		Inputs: true,
	}
	return true
}

// RegisterWtWatcher inserts a per-worktree watcher entry, cancelling
// and replacing any prior one for the same path.
func (st *State) RegisterWtWatcher(wtPath string, e *WatcherEntry) {
	st.mu.Lock()
	prev := st.wtWatchers[wtPath]
	st.wtWatchers[wtPath] = e
	st.mu.Unlock()
	if prev != nil && prev.Cancel != nil {
		prev.Cancel()
	}
}

// UnregisterWtWatcher cancels + drops a per-worktree watcher.
func (st *State) UnregisterWtWatcher(wtPath string) bool {
	st.mu.Lock()
	e, ok := st.wtWatchers[wtPath]
	if !ok {
		st.mu.Unlock()
		return false
	}
	delete(st.wtWatchers, wtPath)
	st.mu.Unlock()
	if e.Cancel != nil {
		e.Cancel()
	}
	return true
}

// RegisterLifecycleWatcher inserts (or replaces) a lifecycle-watcher
// entry for repoPath, cancelling any prior watcher for the same path.
func (st *State) RegisterLifecycleWatcher(repoPath string, e *WatcherEntry) {
	st.mu.Lock()
	prev := st.lifecycleWatchers[repoPath]
	st.lifecycleWatchers[repoPath] = e
	st.mu.Unlock()
	if prev != nil && prev.Cancel != nil {
		prev.Cancel()
	}
}

// UnregisterLifecycleWatcher cancels + drops the lifecycle watcher
// entry for repoPath.
func (st *State) UnregisterLifecycleWatcher(repoPath string) bool {
	st.mu.Lock()
	e, ok := st.lifecycleWatchers[repoPath]
	if !ok {
		st.mu.Unlock()
		return false
	}
	delete(st.lifecycleWatchers, repoPath)
	st.mu.Unlock()
	if e.Cancel != nil {
		e.Cancel()
	}
	return true
}

// HasLifecycleWatcher reports whether repoPath currently has a live
// lifecycle watcher.
func (st *State) HasLifecycleWatcher(repoPath string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	_, ok := st.lifecycleWatchers[repoPath]
	return ok
}

// ListWtWatcherPaths returns the registered per-worktree watcher paths.
// Used by daemon_state to surface which worktrees are observed.
func (st *State) ListWtWatcherPaths() []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]string, 0, len(st.wtWatchers))
	for p := range st.wtWatchers {
		out = append(out, p)
	}
	return out
}

// ListLifecycleWatcherPaths returns the repo paths currently
// covered by a lifecycle watcher.
func (st *State) ListLifecycleWatcherPaths() []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]string, 0, len(st.lifecycleWatchers))
	for p := range st.lifecycleWatchers {
		out = append(out, p)
	}
	return out
}

// SnapshotInFlightTeardowns returns the set of worktree paths whose
// primary TeardownWorktree is currently running.
func (st *State) SnapshotInFlightTeardowns() []string {
	st.inFlightMu.Lock()
	defer st.inFlightMu.Unlock()
	out := make([]string, 0, len(st.inFlightTeardowns))
	for p := range st.inFlightTeardowns {
		out = append(out, p)
	}
	return out
}

// SnapshotSyncBackoffs returns a copy of (repoPath, consec_failures,
// next_retry_unix) for every repo currently in backoff. Entries with
// no backoff window are omitted.
func (st *State) SnapshotSyncBackoffs() map[string]struct {
	Failures      int
	NextRetryUnix int64
} {
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	out := make(map[string]struct {
		Failures      int
		NextRetryUnix int64
	}, len(st.syncBackoff))
	for repo, t := range st.syncBackoff {
		out[repo] = struct {
			Failures      int
			NextRetryUnix int64
		}{
			Failures:      st.syncFailCount[repo],
			NextRetryUnix: t.Unix(),
		}
	}
	return out
}

// SnapshotSyncLastSkips returns a copy of the most-recent skip reason
// per worktree (e.g. dirty, no-upstream). Read by daemon_state.
func (st *State) SnapshotSyncLastSkips() map[string]string {
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	out := make(map[string]string, len(st.syncLastSkip))
	maps.Copy(out, st.syncLastSkip)
	return out
}

// WatcherSummary mirrors `rpc.WatcherSummary` — duplicated to keep
// the dependency direction clean (daemon → store, not daemon → rpc).
type WatcherSummary struct {
	Repo          string
	WorktreeCount uint32
}
