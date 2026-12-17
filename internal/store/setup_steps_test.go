package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestSetupStepsRoundTripAndUpsert(t *testing.T) {
	ctx := context.Background()
	st, repoID := openSetupStore(t)
	wtID, err := st.EnsureWorktree(ctx, repoID, "/r/.worktrees/a", "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.SetupStepHash(ctx, wtID, "composer"); err != nil || got != "" {
		t.Fatalf("missing hash = %q, %v; want empty", got, err)
	}
	if err := st.RecordSetupStep(ctx, wtID, "composer", "h1"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.SetupStepHash(ctx, wtID, "composer"); err != nil || got != "h1" {
		t.Fatalf("hash = %q, %v; want h1", got, err)
	}
	if err := st.RecordSetupStep(ctx, wtID, "node", "h2"); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSetupStep(ctx, wtID, "composer", "h1b"); err != nil {
		t.Fatal(err)
	}
	all, err := st.SetupStepHashes(ctx, wtID)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all["composer"] != "h1b" || all["node"] != "h2" {
		t.Fatalf("hashes = %v, want upserted composer and node", all)
	}
	if err := st.ClearSetupSteps(ctx, wtID); err != nil {
		t.Fatal(err)
	}
	if all, err := st.SetupStepHashes(ctx, wtID); err != nil || len(all) != 0 {
		t.Fatalf("after clear = %v, %v; want empty", all, err)
	}
}

func TestTeardownAndResurrectionDropSetupSteps(t *testing.T) {
	ctx := context.Background()
	st, repoID := openSetupStore(t)
	const path = "/r/.worktrees/a"
	wtID, err := st.EnsureWorktree(ctx, repoID, path, "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSetupStep(ctx, wtID, "composer", "h1"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeDeleted(ctx, wtID); err != nil {
		t.Fatal(err)
	}
	if got, err := st.SetupStepHash(ctx, wtID, "composer"); err != nil || got != "" {
		t.Fatalf("soft delete left %q, %v", got, err)
	}
	// A row left on a deleted worktree is cleared when the row is resurrected.
	if err := st.RecordSetupStep(ctx, wtID, "composer", "stale"); err != nil {
		t.Fatal(err)
	}
	again, err := st.EnsureWorktree(ctx, repoID, path, "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	if again != wtID {
		t.Fatalf("resurrected id = %d, want %d", again, wtID)
	}
	if got, err := st.SetupStepHash(ctx, wtID, "composer"); err != nil || got != "" {
		t.Fatalf("resurrected worktree kept setup step %q, %v", got, err)
	}
}

func TestRemoveRepoCascadesSetupSteps(t *testing.T) {
	ctx := context.Background()
	st, repoID := openSetupStore(t)
	wtID, err := st.EnsureWorktree(ctx, repoID, "/r/.worktrees/a", "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSetupStep(ctx, wtID, "composer", "h1"); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveRepo(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM setup_steps").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d setup_steps rows survived repo removal", n)
	}
}

func TestSetupStepsMigrationAppliesToExistingDB(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "old.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx, "DROP TABLE setup_steps"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx, "DELETE FROM _treeman_migrations WHERE filename = '0033_setup_steps.sql'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx, "PRAGMA user_version = 0"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var name string
	if err := st.DB.QueryRowContext(ctx,
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'setup_steps'").Scan(&name); err != nil {
		t.Fatalf("reopening an existing db did not apply 0033_setup_steps.sql: %v", err)
	}
}
