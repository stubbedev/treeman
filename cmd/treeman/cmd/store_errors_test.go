package cmd

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/wt"
	"github.com/stubbedev/treeman/pkg/cliout"
)

func newBrokenStoreFixture(t *testing.T) (st *store.Store, wtID int64) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "treeman.db")
	t.Setenv("TREEMAN_DB_PATH", dbPath)
	t.Chdir(t.TempDir())
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err = st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt", "feat", "feat")
	if err != nil {
		t.Fatal(err)
	}
	return st, wtID
}

func dropTable(t *testing.T, st *store.Store, table string) {
	t.Helper()
	if _, err := st.DB.ExecContext(context.Background(), "DROP TABLE "+table); err != nil {
		t.Fatal(err)
	}
}

func TestWorktreeShowFailsWhenAReadFails(t *testing.T) {
	for _, tc := range []struct {
		table, want string
		modes       []ui.Mode
	}{
		{"worktree_ports", "ports", []ui.Mode{ui.ModeHuman, ui.ModeJSON}},
		{"active_branch_db", "branch_scoped", []ui.Mode{ui.ModeHuman}},
	} {
		for _, mode := range tc.modes {
			t.Run(tc.table, func(t *testing.T) {
				st, _ := newBrokenStoreFixture(t)
				dropTable(t, st, tc.table)
				err := showWorktree(newCapturedOutput(t, mode).ctx, "feat")
				if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "worktree #") {
					t.Fatalf(
						"show (mode %v) with %s unreadable: want an error naming %q and the worktree, got %v",
						mode,
						tc.table,
						tc.want,
						err,
					)
				}
			})
		}
	}
}

func TestWorktreeShowDoesNotReadHookRuns(t *testing.T) {
	st, _ := newBrokenStoreFixture(t)
	dropTable(t, st, "hook_runs")
	if err := showWorktree(newCapturedOutput(t, ui.ModePlain).ctx, "feat"); err != nil {
		t.Fatalf("show no longer renders hook runs and must not require the table: %v", err)
	}
}

func TestStoreStatusesFailWhenTheyCannotBeRead(t *testing.T) {
	st, wtID := newBrokenStoreFixture(t)
	ctx := context.Background()
	view := wt.View{Worktree: cliout.Worktree{Stores: []cliout.Store{{ID: "app", Engine: "mysql", Name: "app_feat"}}}}
	dropTable(t, st, "events")
	if _, err := storeStatuses(ctx, st, wtID, view); err == nil {
		t.Fatal("an unreadable event log must fail the store status, not print no builds")
	}
	if _, err := finalizeAnchor(ctx, st, wtID); err == nil {
		t.Fatal("an unreadable event log must fail `worktree wait`'s anchor lookup, not anchor at creation time")
	}
}

func TestPatchTemplateContextSurfacesStoreErrors(t *testing.T) {
	st, _ := newBrokenStoreFixture(t)
	dropTable(t, st, "worktree_ports")
	if _, err := buildTemplateContext(context.Background(), &config.Config{}, "/tmp/repo", "/tmp/repo/wt"); err == nil ||
		!strings.Contains(err.Error(), "/tmp/repo/wt") {
		t.Fatalf("an unreadable ports table must surface naming the worktree, got %v", err)
	}
	if _, err := buildTemplateContext(context.Background(), &config.Config{}, "/tmp/other", "/tmp/other/wt"); err != nil {
		t.Fatalf("an unregistered repo still renders from the path slug: %v", err)
	}
}

func TestPickerSourcesSurfaceStoreErrors(t *testing.T) {
	st, _ := newBrokenStoreFixture(t)
	dropTable(t, st, "worktrees")
	if _, err := branchOccupancy(context.Background(), "/tmp/repo"); err == nil {
		t.Error("branchOccupancy must fail on an unreadable registry")
	}
	if _, err := tearingDownPaths(context.Background(), "/tmp/repo"); err == nil {
		t.Error("tearingDownPaths must fail on an unreadable registry")
	}
	if _, _, err := registryWorktreeForBranch(context.Background(), "/tmp/repo", "feat"); err == nil {
		t.Error("registryWorktreeForBranch must fail on an unreadable registry")
	}
	if _, err := liveWorktreePaths(context.Background(), "/tmp/repo"); err == nil {
		t.Error("liveWorktreePaths must fail on an unreadable registry")
	}
	if _, err := registrySlug(context.Background(), "/tmp/repo", "/tmp/repo/wt"); err == nil {
		t.Error("registrySlug must fail on an unreadable registry")
	}
}
