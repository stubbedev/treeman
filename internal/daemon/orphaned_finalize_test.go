package daemon

import (
	"context"
	"testing"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

const orphanWt = "/repo/wt"

func openFinalize(t *testing.T, st *State, eventType string) int64 {
	t.Helper()
	ctx := context.Background()
	repoID, err := st.Store.EnsureRepo(ctx, "/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, repoID, orphanWt, "slug", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Store.WriteEvent(ctx, store.LevelInfo, eventType,
		"local setup + prepare beginning", repoID, wtID, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	return wtID
}

func holdFinalizeLock(t *testing.T) {
	t.Helper()
	release, err := worktree_lock.Acquire(context.Background(), worktree_lock.Finalize, orphanWt, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
}

func orphanCreateErrors(t *testing.T, st *State, wtID int64) []store.Event {
	t.Helper()
	ctx := context.Background()
	st.Store.FlushEvents(ctx)
	evs, err := st.Store.QueryEvents(ctx, store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtWorktreeCreateError},
		Limit:      5,
	})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestOrphanedFinalizeSweepClosesAFinalizeWhoseProcessExited(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	ctx := context.Background()
	wtID := openFinalize(t, st, store.EvtWorktreeCreateStart)

	sweepOrphanedFinalizes(ctx, st)

	if got := len(orphanCreateErrors(t, st, wtID)); got != 1 {
		t.Fatalf("create:error events = %d, want 1", got)
	}
	latest, err := st.Store.LatestWorktreeStateEvent(ctx, wtID)
	if err != nil {
		t.Fatal(err)
	}
	if state, _ := store.DeriveWorktreeState(latest); state == store.StatePreparing {
		t.Fatalf("state = %q after its owner exited, want it closed", state)
	}
	pending, err := st.Store.PendingCreateRetries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Retry.Cause != store.RetryOwnerExited {
		t.Fatalf("pending retries = %+v, want one %q retry", pending, store.RetryOwnerExited)
	}
}

func TestOrphanedFinalizeSweepLeavesARunningFinalizeAlone(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	wtID := openFinalize(t, st, store.EvtWorktreeCreateStart)
	holdFinalizeLock(t)

	sweepOrphanedFinalizes(context.Background(), st)

	if got := len(orphanCreateErrors(t, st, wtID)); got != 0 {
		t.Fatalf("create:error events = %d for a finalize whose owner holds its lock, want 0", got)
	}
}

func TestOrphanedFinalizeSweepLeavesQueuedFinalizesToTheDaemon(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	wtID := openFinalize(t, st, store.EvtWorktreeCreateQueued)

	sweepOrphanedFinalizes(context.Background(), st)

	if got := len(orphanCreateErrors(t, st, wtID)); got != 0 {
		t.Fatalf("create:error events = %d for a queued finalize, want 0", got)
	}
}

func TestSweepStalePreparingSparesAFinalizeRunningInAnotherProcess(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	wtID := openFinalize(t, st, store.EvtWorktreeCreateStart)
	holdFinalizeLock(t)

	SweepStalePreparing(context.Background(), st)

	if got := len(orphanCreateErrors(t, st, wtID)); got != 0 {
		t.Fatalf("create:error events = %d for a finalize still running across the restart, want 0", got)
	}
}
