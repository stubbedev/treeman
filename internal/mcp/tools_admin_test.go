package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/slug"
)

// TestDaemonControl_InvalidAction — the action validator rejects unknown
// actions before any RPC/daemonctl call.
func TestDaemonControl_InvalidAction(t *testing.T) {
	if _, _, err := daemonControlTool(context.Background(), nil, daemonControlIn{Action: "frobnicate"}); err == nil {
		t.Fatalf("expected error for unknown action")
	}
}

// TestMainWorktree_InvalidAction — likewise for main_worktree.
func TestMainWorktree_InvalidAction(t *testing.T) {
	repo := newTempRepo(t)
	if _, _, err := mainWorktreeTool(context.Background(), nil, mainWorktreeIn{Action: "nope", Repo: repo}); err == nil {
		t.Fatalf("expected error for unknown action")
	}
}

// TestMainWorktree_PatchEnables — enable flips main_worktree.enabled in
// .treeman.yaml even with no daemon running (reload failure is tolerated
// and surfaced in Detail, not returned as an error).
func TestMainWorktree_PatchEnables(t *testing.T) {
	repo := newTempRepo(t)
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "t.db"))

	if err := patchMainWorktreeEnabled(repo, true); err != nil {
		t.Fatalf("patchMainWorktreeEnabled: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(repo, ".treeman.yaml"))
	if err != nil {
		t.Fatalf("config not written: %v", err)
	}
	if !strings.Contains(string(body), "enabled: true") {
		t.Errorf("main_worktree.enabled not set:\n%s", body)
	}
	// Flip back off.
	if err := patchMainWorktreeEnabled(repo, false); err != nil {
		t.Fatalf("patch off: %v", err)
	}
	body, _ = os.ReadFile(filepath.Join(repo, ".treeman.yaml"))
	if !strings.Contains(string(body), "enabled: false") {
		t.Errorf("main_worktree.enabled not cleared:\n%s", body)
	}
}

// TestWorktreeFinalize_UnknownIdentifier — a stale slug that matches no
// registered worktree must error like logs_query does, not resolve to
// <cwd>/<name> and report queued=true (issue #23).
func TestWorktreeFinalize_UnknownIdentifier(t *testing.T) {
	repo := newTempRepo(t)
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "t.db"))

	_, out, err := worktreeFinalizeTool(context.Background(), nil, worktreeFinalizeIn{
		Worktree: "no_such_worktree_slug",
		Repo:     repo,
	})
	if err == nil {
		t.Fatalf("expected error, got queued=%v path=%q", out.Queued, out.WorktreePath)
	}
	if !strings.Contains(err.Error(), "no worktree matches") {
		t.Errorf("error should mention 'no worktree matches', got: %v", err)
	}
}

// TestNotifyTest_NoneRejected — backend "none" mutes everything, so the
// test refuses it (before touching any sender).
func TestNotifyTest_NoneRejected(t *testing.T) {
	if _, _, err := notifyTestTool(context.Background(), nil, notifyTestIn{Backend: "none"}); err == nil {
		t.Fatalf("expected error for backend=none")
	}
}

func TestPurgeMainDatabasesReportsBranchListingFailure(t *testing.T) {
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "tm.db"))
	notARepo := t.TempDir()

	n, err := purgeMainDatabases(t.Context(), notARepo, config.Config{})
	if err == nil {
		t.Fatalf("purge outside a git repo purged %d, want the git error", n)
	}
	if !strings.Contains(err.Error(), "list the local branches of "+notARepo) {
		t.Errorf("error %q does not report the failed branch listing of %s", err, notARepo)
	}
}

func TestPurgeMainDatabasesReportsFailingBranch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory the failure depends on")
	}
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "tm.db"))
	repo := newTempRepo(t)
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("checkout", "-q", "-b", "main")
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	git("branch", "feature")

	baseDir := t.TempDir()
	dataDir := filepath.Join(baseDir, "data")
	if err := os.Mkdir(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	featureSlug := slug.ForMain(repo, "feature").Value
	if err := os.WriteFile(filepath.Join(dataDir, featureSlug+".db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dataDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o755) })
	cfg := config.Config{
		Stores:      map[string]config.StoreConfig{"sqlite": {Engine: "sqlite", Name: "data/{slug}.db"}},
		Connections: config.ConnectionsConfig{Sqlite: &config.SqliteConn{BaseDir: baseDir}},
	}

	n, err := purgeMainDatabases(t.Context(), repo, cfg)
	if err == nil {
		t.Fatalf("purge with an undeletable feature database succeeded, purged %d", n)
	}
	for _, want := range []string{"branch feature", featureSlug, "stores.sqlite (sqlite)", "permission denied"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if n != 1 {
		t.Errorf("purged = %d, want 1 (main tears down, feature fails)", n)
	}
}
