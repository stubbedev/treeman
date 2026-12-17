package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestListPendingTeardowns(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, err := st.EnsureRepo(ctx, "/r", "r")
	if err != nil {
		t.Fatal(err)
	}
	add := func(path, slug string, deleted bool) int64 {
		t.Helper()
		id, err := st.EnsureWorktree(ctx, repoID, path, slug, "b")
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetTeardownError(ctx, id, "boom "+slug); err != nil {
			t.Fatal(err)
		}
		if deleted {
			if err := st.MarkWorktreeDeleted(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	pendingID := add("/r/.worktrees/a", "a", true)
	add("/r/.worktrees/live", "live", false)
	add("/r/.worktrees/old-b", "b", true)
	add("/r/.worktrees/new-b", "b", false)

	got, err := st.ListPendingTeardowns(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].WorktreeID != pendingID || got[0].Slug != "a" || got[0].Error != "boom a" {
		t.Fatalf("pending = %+v, want only the deleted worktree whose slug no live worktree owns", got)
	}

	if err := st.ClearTeardownError(ctx, pendingID); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ListPendingTeardowns(ctx, repoID); err != nil || len(got) != 0 {
		t.Fatalf("after clear: pending = %+v err=%v, want none", got, err)
	}
}

func TestRecreatingWorktreeDropsPendingTeardown(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, err := st.EnsureRepo(ctx, "/r", "r")
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.EnsureWorktree(ctx, repoID, "/r/.worktrees/a", "a", "b")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetTeardownError(ctx, id, "boom"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeDeleted(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureWorktree(ctx, repoID, "/r/.worktrees/a", "a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeDeleted(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ListPendingTeardowns(ctx, repoID); err != nil || len(got) != 0 {
		t.Fatalf("pending = %+v err=%v, want the re-created worktree's old error gone", got, err)
	}
}

func newPendingFixture(t *testing.T) (st *Store, repoID, wtID int64) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err = st.EnsureRepo(ctx, "/r", "r")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err = st.EnsureWorktree(ctx, repoID, "/r/.worktrees/a", "a", "b")
	if err != nil {
		t.Fatal(err)
	}
	return st, repoID, wtID
}

func TestSlugHeldByLiveWorktree(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID := newPendingFixture(t)
	if held, err := st.SlugHeldByLiveWorktree(ctx, repoID, "a"); err != nil || !held {
		t.Fatalf("a live worktree's slug: held = %v err = %v, want held", held, err)
	}
	if err := st.MarkWorktreeDeleted(ctx, wtID); err != nil {
		t.Fatal(err)
	}
	if held, err := st.SlugHeldByLiveWorktree(ctx, repoID, "a"); err != nil || held {
		t.Fatalf("a deleted worktree's slug: held = %v err = %v, want free", held, err)
	}
}

func TestEngineCleanupPendingOwesTheAfterHooks(t *testing.T) {
	ctx := context.Background()
	st, repoID, id := newPendingFixture(t)
	if pending, err := st.TeardownPending(ctx, id); err != nil || pending {
		t.Fatalf("a fresh worktree: pending = %v err = %v, want none", pending, err)
	}
	if err := st.MarkEngineCleanupPending(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeDeleted(ctx, id); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.TeardownPending(ctx, id); err != nil || !pending {
		t.Fatalf("after marking the cleanup pending: pending = %v err = %v", pending, err)
	}
	got, err := st.ListPendingTeardowns(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].HooksOwed() {
		t.Fatalf("pending = %+v, want the worktree with its hooks owed", got)
	}

	if err := st.SetTeardownError(ctx, id, "Error 1040: Too many connections"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ListPendingTeardowns(ctx, repoID); err != nil || len(got) != 1 || got[0].HooksOwed() {
		t.Fatalf("after a finished attempt failed: pending = %+v err = %v, want it queued with no hooks owed", got, err)
	}
	if _, err := st.TeardownPending(ctx, id+1); err == nil {
		t.Fatal("reading the pending cleanup of a missing worktree must fail")
	}
}
