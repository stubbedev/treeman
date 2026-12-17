package store

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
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

func TestSetupStepDonorsOrderAndFilter(t *testing.T) {
	ctx := context.Background()
	st, repoID := openSetupStore(t)
	otherRepo, err := st.EnsureRepo(ctx, "/r2", "r2")
	if err != nil {
		t.Fatal(err)
	}
	mk := func(repo int64, path, slug string, setUp bool, visited int64) int64 {
		t.Helper()
		id, err := st.EnsureWorktree(ctx, repo, path, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		if setUp {
			if err := st.MarkWorktreeSetUp(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.DB.ExecContext(ctx,
			"UPDATE worktrees SET last_visited_at = ? WHERE id = ?", visited, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	exactOld := mk(repoID, "/r/.worktrees/exact-old", "exact-old", true, 100)
	exactNew := mk(repoID, "/r/.worktrees/exact-new", "exact-new", true, 300)
	otherNew := mk(repoID, "/r/.worktrees/other-new", "other-new", true, 500)
	dormant := mk(repoID, "/r/.worktrees/dormant", "dormant", false, 900)
	deleted := mk(repoID, "/r/.worktrees/deleted", "deleted", true, 950)
	otherStep := mk(repoID, "/r/.worktrees/other-step", "other-step", true, 990)
	otherRepoWt := mk(otherRepo, "/r2/.worktrees/a", "a", true, 1000)
	record := func(id int64, step, hash string) {
		t.Helper()
		if err := st.RecordSetupStep(ctx, id, step, hash); err != nil {
			t.Fatal(err)
		}
	}
	record(exactOld, "composer", "h1")
	record(exactNew, "composer", "h1")
	record(otherNew, "composer", "h2")
	record(dormant, "composer", "h1")
	record(deleted, "composer", "h1")
	record(otherStep, "node", "h1")
	record(otherRepoWt, "composer", "h1")
	if err := st.MarkWorktreeDeleted(ctx, deleted); err != nil {
		t.Fatal(err)
	}

	donors, err := st.SetupStepDonors(ctx, repoID, "composer", "h1")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]int64, 0, len(donors))
	for _, d := range donors {
		got = append(got, d.ID)
		if d.InputsHash == "" {
			t.Fatalf("donor %d has empty InputsHash", d.ID)
		}
	}
	want := []int64{exactNew, exactOld, otherNew}
	if !slices.Equal(got, want) {
		t.Fatalf("donors = %v, want %v", got, want)
	}
	if donors[0].InputsHash != "h1" || donors[2].InputsHash != "h2" {
		t.Fatalf("donor hashes = %q, %q", donors[0].InputsHash, donors[2].InputsHash)
	}
}

func TestSetupStepDonorsUsesRepoVisitedIndexAndStepPrimaryKey(t *testing.T) {
	ctx := context.Background()
	st, _ := openSetupStore(t)
	rows, err := st.DB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+setupStepDonorsQuery, "composer", 1, "h1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(details, "\n")
	if !strings.Contains(joined, "idx_worktrees_repo_visited") {
		t.Fatalf("donor query plan does not use idx_worktrees_repo_visited:\n%s", joined)
	}
	if !strings.Contains(joined, "PRIMARY KEY") {
		t.Fatalf("donor query plan does not use the setup_steps primary key:\n%s", joined)
	}
}
