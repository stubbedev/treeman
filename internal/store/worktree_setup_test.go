package store

import (
	"context"
	"path/filepath"
	"testing"
)

func openSetupStore(t *testing.T) (*Store, int64) {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	repoID, err := s.EnsureRepo(ctx, "/r", "r")
	if err != nil {
		t.Fatal(err)
	}
	return s, repoID
}

func setupAt(t *testing.T, s *Store, id int64) *int64 {
	t.Helper()
	var at *int64
	if err := s.DB.QueryRowContext(context.Background(),
		"SELECT setup_at FROM worktrees WHERE id = ?", id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func TestANewLinkedWorktreeIsDormantUntilMarkedSetUp(t *testing.T) {
	ctx := context.Background()
	s, repoID := openSetupStore(t)
	id, err := s.EnsureWorktree(ctx, repoID, "/r/.worktrees/a", "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	if setUp, err := s.WorktreeSetUp(ctx, id); err != nil || setUp {
		t.Fatalf("WorktreeSetUp of a new worktree = %v, %v; want false", setUp, err)
	}
	if err := s.MarkWorktreeSetUp(ctx, id); err != nil {
		t.Fatal(err)
	}
	if setUp, err := s.WorktreeSetUp(ctx, id); err != nil || !setUp {
		t.Fatalf("WorktreeSetUp after the mark = %v, %v; want true", setUp, err)
	}
}

func TestMarkWorktreeSetUpKeepsTheFirstTime(t *testing.T) {
	ctx := context.Background()
	s, repoID := openSetupStore(t)
	id, err := s.EnsureWorktree(ctx, repoID, "/r/.worktrees/a", "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, "UPDATE worktrees SET setup_at = 42 WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkWorktreeSetUp(ctx, id); err != nil {
		t.Fatal(err)
	}
	if at := setupAt(t, s, id); at == nil || *at != 42 {
		t.Fatalf("setup_at after a second mark = %v, want the first time 42", at)
	}
}

func TestDormantWorktreesListsNeverSetUpAndUnknownIDs(t *testing.T) {
	ctx := context.Background()
	s, repoID := openSetupStore(t)
	dormant, err := s.EnsureWorktree(ctx, repoID, "/r/.worktrees/dormant", "dormant", "dormant")
	if err != nil {
		t.Fatal(err)
	}
	setUp, err := s.EnsureWorktree(ctx, repoID, "/r/.worktrees/used", "used", "used")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkWorktreeSetUp(ctx, setUp); err != nil {
		t.Fatal(err)
	}
	const unknown = int64(9999)
	got, err := s.DormantWorktrees(ctx, []int64{dormant, setUp, unknown})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[dormant]; !ok {
		t.Error("a worktree that was never set up must be listed")
	}
	if _, ok := got[unknown]; !ok {
		t.Error("an id without a row must be listed")
	}
	if _, ok := got[setUp]; ok {
		t.Error("a set-up worktree must not be listed")
	}
	if none, err := s.DormantWorktrees(ctx, nil); err != nil || len(none) != 0 {
		t.Fatalf("DormantWorktrees(nil) = %v, %v; want empty", none, err)
	}
}

func TestTheMainWorktreeIsAlwaysSetUp(t *testing.T) {
	ctx := context.Background()
	s, repoID := openSetupStore(t)
	id, err := s.EnsureMainWorktree(ctx, repoID, "/r", "main", "main")
	if err != nil {
		t.Fatal(err)
	}
	if setUp, err := s.WorktreeSetUp(ctx, id); err != nil || !setUp {
		t.Fatalf("WorktreeSetUp of a new main worktree = %v, %v; want true", setUp, err)
	}
	if _, err := s.DB.ExecContext(ctx, "UPDATE worktrees SET setup_at = NULL WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureMainWorktree(ctx, repoID, "/r", "main", "main"); err != nil {
		t.Fatal(err)
	}
	if setUp, err := s.WorktreeSetUp(ctx, id); err != nil || !setUp {
		t.Fatalf("WorktreeSetUp of a re-enrolled main worktree = %v, %v; want true", setUp, err)
	}
}

func TestRecreatingADeletedWorktreeStartsDormantUnlessItsCleanupIsPending(t *testing.T) {
	for _, tt := range []struct {
		name           string
		cleanupPending bool
		wantSetUp      bool
	}{
		{name: "cleaned up", cleanupPending: false, wantSetUp: false},
		{name: "cleanup pending", cleanupPending: true, wantSetUp: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			s, repoID := openSetupStore(t)
			const path = "/r/.worktrees/a"
			id, err := s.EnsureWorktree(ctx, repoID, path, "a", "a")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.MarkWorktreeSetUp(ctx, id); err != nil {
				t.Fatal(err)
			}
			if err := s.MarkWorktreeDeleted(ctx, id); err != nil {
				t.Fatal(err)
			}
			if tt.cleanupPending {
				if err := s.SetTeardownError(ctx, id, "engines still hold data"); err != nil {
					t.Fatal(err)
				}
			}
			again, err := s.EnsureWorktree(ctx, repoID, path, "a", "a")
			if err != nil {
				t.Fatal(err)
			}
			if again != id {
				t.Fatalf("recreated worktree id = %d, want the reused row %d", again, id)
			}
			if setUp, err := s.WorktreeSetUp(ctx, id); err != nil || setUp != tt.wantSetUp {
				t.Fatalf("WorktreeSetUp after recreate = %v, %v; want %v", setUp, err, tt.wantSetUp)
			}
		})
	}
}

func TestTheSetupMigrationMarksEveryExistingWorktreeSetUp(t *testing.T) {
	ctx := context.Background()
	s, repoID := openSetupStore(t)
	id, err := s.EnsureWorktree(ctx, repoID, "/r/.worktrees/a", "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, "ALTER TABLE worktrees DROP COLUMN setup_at"); err != nil {
		t.Fatal(err)
	}
	body, err := migrationsFS.ReadFile("migrations/0031_worktree_setup.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, string(body)); err != nil {
		t.Fatalf("apply the setup migration to a database that predates it: %v", err)
	}
	var createdAt int64
	if err := s.DB.QueryRowContext(ctx, "SELECT created_at FROM worktrees WHERE id = ?", id).Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	if at := setupAt(t, s, id); at == nil || *at != createdAt {
		t.Fatalf("setup_at after the migration = %v, want created_at %d", at, createdAt)
	}
}
