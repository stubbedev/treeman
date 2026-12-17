package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func TestTheCatchUpCleanupQueuesEveryLinkedWorktreeThatPredatesIt(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	repoID, err := s.EnsureRepo(ctx, "/r", "r")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureMainWorktree(ctx, repoID, "/r", "main_main", "main"); err != nil {
		t.Fatal(err)
	}
	live, err := s.EnsureWorktree(ctx, repoID, "/r/.worktrees/a", "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	gone, err := s.EnsureWorktree(ctx, repoID, "/r/.worktrees/b", "b", "b")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkWorktreeDeleted(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if got, err := s.CatchUpCleanups(ctx); err != nil || len(got) != 0 {
		t.Fatalf("a fresh store queued %v (err %v); worktrees created after the migration had no catch-up", got, err)
	}
	if _, err := s.DB.ExecContext(ctx, "DROP TABLE catch_up_cleanup"); err != nil {
		t.Fatal(err)
	}
	body, err := migrationsFS.ReadFile("migrations/0032_catch_up_cleanup.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, string(body)); err != nil {
		t.Fatalf("apply the catch-up cleanup migration to a database that predates it: %v", err)
	}
	want := []CatchUpCleanup{
		{WorktreeID: live, RepoID: repoID, RepoPath: "/r", WorktreePath: "/r/.worktrees/a", Slug: "a"},
		{WorktreeID: gone, RepoID: repoID, RepoPath: "/r", WorktreePath: "/r/.worktrees/b", Slug: "b", Deleted: true},
	}
	got, err := s.CatchUpCleanups(ctx)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("queued %+v (err %v), want %+v", got, err, want)
	}
	if err := s.FinishCatchUpCleanup(ctx, live); err != nil {
		t.Fatal(err)
	}
	if got, err := s.CatchUpCleanups(ctx); err != nil || !reflect.DeepEqual(got, want[1:]) {
		t.Fatalf("after finishing %d: %+v (err %v)", live, got, err)
	}
}
