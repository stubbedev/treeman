package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func TestMainPurgeDBsReportsBranchListingFailure(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	st := newTestState(t)
	notARepo := t.TempDir()

	payload, err := runTaskMainPurgeDBs(t.Context(), st, rpc.Task{Type: rpc.TaskMainPurgeDBs, RepoPath: notARepo})
	if err == nil {
		t.Fatalf("main purge outside a git repo succeeded with %s, want the git error", payload)
	}
	if !strings.Contains(err.Error(), "list the local branches of "+notARepo) {
		t.Errorf("error %q does not report the failed branch listing of %s", err, notARepo)
	}
}

func TestMainPurgeDBsReportsFailingBranch(t *testing.T) {
	requireGitHW(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory the failure depends on")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	st := newTestState(t)

	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	run("commit", "-q", "--allow-empty", "-m", "init")
	run("branch", "feature")

	baseDir := t.TempDir()
	cfg := "connections:\n  sqlite:\n    base_dir: " + baseDir + "\ndatabases:\n  - engine: sqlite\n    name_template: data/{slug}.db\n"
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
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

	payload, err := runTaskMainPurgeDBs(t.Context(), st, rpc.Task{Type: rpc.TaskMainPurgeDBs, RepoPath: repo})
	if err == nil {
		t.Fatalf("main purge with an undeletable feature database succeeded with %s", payload)
	}
	for _, want := range []string{"branch feature", featureSlug, "sqlite database", "permission denied"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "branch main") {
		t.Errorf("error %q blames branch main, which has nothing to drop", err)
	}
	var got struct{ Purged int }
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatalf("decode payload %s: %v", payload, err)
	}
	if got.Purged != 1 {
		t.Errorf("purged = %d, want 1 (main tears down, feature fails)", got.Purged)
	}
}
