package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/enginecleanup"
	"github.com/stubbedev/treeman/internal/store"
)

// cleanupKey names the namespaces an engine cleanup drops: they are
// rendered from the repo's config and the worktree's slug.
type cleanupKey struct {
	repoID int64
	slug   string
}

func keyOf(t enginecleanup.Target) cleanupKey {
	return cleanupKey{repoID: t.RepoID, slug: t.Slug}
}

// cleanupClaim is one engine cleanup this daemon has taken on for a
// key. Claims of the same key run one after another.
type cleanupClaim struct {
	key    cleanupKey
	wtPath string
	after  <-chan struct{}
	done   chan struct{}
	// running is set, under engineCleanups.mu, once the claim has
	// checked that no live worktree has its slug and starts dropping.
	running bool
}

// awaitTurn blocks until the claim of the same key before this one has
// finished.
func (c *cleanupClaim) awaitTurn(ctx context.Context) error {
	if c.after == nil {
		return nil
	}
	select {
	case <-c.after:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for the earlier engine cleanup of slug %s: %w", c.key.slug, context.Cause(ctx))
	}
}

// engineCleanups tracks the engine cleanups this daemon runs, so a
// worktree re-created on the same slug waits for the one dropping its
// namespaces, the retry sweep leaves them alone and shutdown can wait
// for them.
type engineCleanups struct {
	mu     sync.Mutex
	claims map[cleanupKey][]*cleanupClaim
}

func newEngineCleanups() *engineCleanups {
	return &engineCleanups{claims: map[cleanupKey][]*cleanupClaim{}}
}

// claim queues a cleanup of key behind every claim of it already held.
func (e *engineCleanups) claim(key cleanupKey, wtPath string) *cleanupClaim {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.claimLocked(key, wtPath)
}

func (e *engineCleanups) claimLocked(key cleanupKey, wtPath string) *cleanupClaim {
	var after <-chan struct{}
	if held := e.claims[key]; len(held) > 0 {
		after = held[len(held)-1].done
	}
	c := &cleanupClaim{key: key, wtPath: wtPath, after: after, done: make(chan struct{})}
	e.claims[key] = append(e.claims[key], c)
	return c
}

// claimIdle claims key only when no cleanup of it is held.
func (e *engineCleanups) claimIdle(key cleanupKey, wtPath string) (*cleanupClaim, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.claims[key]) > 0 {
		return nil, false
	}
	return e.claimLocked(key, wtPath), true
}

// begin marks c running unless slugHeld reports that a live worktree
// has its slug: the namespaces are that worktree's then. Checking and
// marking under one lock means a waiter either sees c running or c sees
// the waiter's worktree.
func (e *engineCleanups) begin(c *cleanupClaim, slugHeld func() (bool, error)) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	held, err := slugHeld()
	if err != nil || held {
		return false, err
	}
	c.running = true
	return true, nil
}

func (e *engineCleanups) release(c *cleanupClaim) {
	e.mu.Lock()
	defer e.mu.Unlock()
	close(c.done)
	held := slices.DeleteFunc(e.claims[c.key], func(h *cleanupClaim) bool { return h == c })
	if len(held) == 0 {
		delete(e.claims, c.key)
		return
	}
	e.claims[c.key] = held
}

// running returns the done channel of the cleanup of key that is
// dropping, nil when none is.
func (e *engineCleanups) running(key cleanupKey) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.claims[key] {
		if c.running {
			return c.done
		}
	}
	return nil
}

func (e *engineCleanups) paths() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, held := range e.claims {
		for _, c := range held {
			out = append(out, c.wtPath)
		}
	}
	slices.Sort(out)
	return out
}

// WaitEngineCleanup blocks until the engine cleanup of slug in repoID
// that this daemon is dropping has finished. A cleanup still waiting
// for its turn or a slot does not hold the caller up: it finds the
// caller's live worktree on the slug and drops nothing.
func (st *State) WaitEngineCleanup(ctx context.Context, repoID int64, slug string) error {
	done := st.engineCleanups.running(cleanupKey{repoID: repoID, slug: slug})
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for the engine cleanup of slug %s: %w", slug, context.Cause(ctx))
	}
}

// WaitEngineCleanupsDrained blocks until no engine cleanup is held or
// ctx is done, and returns the worktree paths still held at that point.
func (st *State) WaitEngineCleanupsDrained(ctx context.Context) []string {
	return waitDrained(ctx, st.engineCleanups.paths)
}

// retireThenClean ends a set-up worktree from the user's side and
// leaves its engines to a background cleanup. It records the cleanup
// as pending, runs retire (the checkout removal or the orphan's
// forgetting, which marks the row deleted) and starts the cleanup. The
// claim comes first so the retry sweep never picks the row up between
// its deletion and the cleanup's start.
func (st *State) retireThenClean(ctx context.Context, cfg *config.Config, t enginecleanup.Target, retire func() error) error {
	if !enginecleanup.Due(cfg) {
		return retire()
	}
	c := st.engineCleanups.claim(keyOf(t), t.WtPath)
	if err := st.Store.MarkEngineCleanupPending(ctx, t.WtID); err != nil {
		st.engineCleanups.release(c)
		return err
	}
	if err := retire(); err != nil {
		st.engineCleanups.release(c)
		if clearErr := st.Store.ClearTeardownError(context.WithoutCancel(ctx), t.WtID); clearErr != nil {
			return fmt.Errorf("%w; clear the pending engine cleanup of %s: %w", err, t.WtPath, clearErr)
		}
		return err
	}
	t.HooksOwed = true
	st.startEngineCleanup(c, cfg, t)
	return nil
}

// startEngineCleanup runs the claimed cleanup of t on the daemon's
// lifetime context, in the background unless no daemon outlives the
// call (SyncFinalize).
func (st *State) startEngineCleanup(c *cleanupClaim, cfg *config.Config, t enginecleanup.Target) {
	run := func() { st.runEngineCleanup(st.BgCtx, c, cfg, t) }
	if st.SyncFinalize {
		run()
		return
	}
	safeGo(lblEngineCleanup, t.WtPath, run)
}

// runEngineCleanup runs the claimed cleanup c of t and releases the
// claim. Whatever stops it leaves the row pending for the retry sweep.
func (st *State) runEngineCleanup(ctx context.Context, c *cleanupClaim, cfg *config.Config, t enginecleanup.Target) {
	defer st.engineCleanups.release(c)
	if err := st.cleanEnginesInTurn(ctx, c, cfg, t); err != nil {
		slog.Warn("engine cleanup did not finish; the retry sweep resumes it", "wt", t.WtPath, "err", err)
	}
}

// cleanEnginesInTurn waits for c's turn and a lifecycle slot, then
// drops t's namespaces and runs its delete-after-engines hooks, unless
// a live worktree has taken the slug by then.
func (st *State) cleanEnginesInTurn(ctx context.Context, c *cleanupClaim, cfg *config.Config, t enginecleanup.Target) error {
	if err := c.awaitTurn(ctx); err != nil {
		return err
	}
	releaseSlot, err := st.acquireEngineCleanupSlot(ctx, t)
	if err != nil {
		return err
	}
	defer releaseSlot()
	ok, err := st.beginCleanup(ctx, c, t)
	if err != nil || !ok {
		return err
	}
	return st.cleanEngines(ctx, cfg, t)
}

// acquireEngineCleanupSlot takes a lifecycle slot for t's engine
// cleanup, recording db:teardown:queued when it has to wait for one.
func (st *State) acquireEngineCleanupSlot(ctx context.Context, t enginecleanup.Target) (func(), error) {
	return st.lifecycleSlots.acquire(ctx, func() {
		_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtDBTeardownQueued, st.lifecycleSlots.queuedMessage(),
			t.RepoID, t.WtID, "", 0, queuedPayload(ctx, t.WtPath))
	})
}

// beginCleanup marks the claim c running unless a live worktree has
// t's slug by now, which leaves the row as it is: the namespaces
// belong to that worktree.
func (st *State) beginCleanup(ctx context.Context, c *cleanupClaim, t enginecleanup.Target) (bool, error) {
	ok, err := st.engineCleanups.begin(c, func() (bool, error) {
		return st.Store.SlugHeldByLiveWorktree(ctx, t.RepoID, t.Slug)
	})
	if err != nil || ok {
		return ok, err
	}
	slog.Info("engine cleanup skipped: a live worktree has the slug and owns its namespaces", "wt", t.WtPath, "slug", t.Slug)
	return false, nil
}

// cleanEngines drops t's namespaces and runs its owed hooks.
func (st *State) cleanEngines(ctx context.Context, cfg *config.Config, t enginecleanup.Target) error {
	return enginecleanup.Run(ctx, st.Store, cfg, t, func(ctx context.Context) error {
		return dropDatabasesWithHeartbeat(ctx, cfg, t.Slug, t.RepoID, t.WtID, st.Store, st.cloneSlots)
	})
}
