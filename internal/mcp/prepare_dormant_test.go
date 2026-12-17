package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stubbedev/treeman/internal/rpctest"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func TestPrepareOfADormantWorktreeQueuesItsSetupOnTheDaemon(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("TREEMAN_CONFIG", "")
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "t.db"))
	repo := newTempRepo(t)
	cfg := "auto_fetch:\n  enabled: false\nhooks:\n  create-after-engines:\n    - run: touch after-ran\n"
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(repo, ".worktrees", "feat")
	for _, args := range [][]string{
		{"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"},
		{"worktree", "add", "-q", "-b", "feat", wt},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	d := rpctest.Serve(t)

	run, err := runPrepare(context.Background(), wt, repo)
	if err != nil {
		t.Fatal(err)
	}
	if !run.SetupQueued || len(run.Outcomes) != 0 {
		t.Fatalf("prepare of a dormant worktree = %+v, want its setup queued", run)
	}
	if _, err := os.Stat(filepath.Join(wt, "after-ran")); err == nil {
		t.Fatal("prepare of a dormant worktree ran in process instead of through the daemon")
	}
	reqs := d.Requests()
	if len(reqs) != 1 || reqs[0].RunPlan == nil || reqs[0].RunPlan.Wait {
		t.Fatalf("daemon requests = %+v, want one detached plan", reqs)
	}
	groups := reqs[0].RunPlan.Groups
	if len(groups) != 1 || len(groups[0]) != 1 {
		t.Fatalf("plan groups = %+v, want one task", groups)
	}
	if task := groups[0][0]; task.Type != rpc.TaskWorktreeFinalize || task.WorktreePath != wt || task.RepoPath != repo {
		t.Fatalf("queued task = %+v, want the finalize of %s", task, wt)
	}
}
