package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/fs_path"
	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/git_workflow"
)

func newGitRepo(t *testing.T) (string, func(args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := fs_path.Canonical(t.TempDir())
	run := func(args ...string) string {
		t.Helper()
		full := append([]string{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)
		out, err := exec.Command("git", full...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	writeFile(t, filepath.Join(repo, "f"), "base")
	run("add", ".")
	run("commit", "-qm", "init")
	return repo, run
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWipeChangesKeepsExistingStashWhenNothingIsStashed(t *testing.T) {
	repo, run := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "f"), "keep me")
	run("stash", "push", "-m", "precious")

	wiped, err := wipeChanges(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if wiped {
		t.Error("wiped = true on a clean tree")
	}
	if got := run("stash", "list"); !strings.Contains(got, "precious") {
		t.Fatalf("pre-existing stash was dropped; stash list = %q", got)
	}
}

func TestWipeChangesDiscardsWorkAndLeavesStashStack(t *testing.T) {
	repo, run := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "f"), "keep me")
	run("stash", "push", "-m", "precious")
	writeFile(t, filepath.Join(repo, "f"), "throw away")
	writeFile(t, filepath.Join(repo, "untracked"), "throw away")

	wiped, err := wipeChanges(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if !wiped {
		t.Error("wiped = false on a dirty tree")
	}
	if got := run("status", "--porcelain"); got != "" {
		t.Errorf("tree still dirty: %q", got)
	}
	if got := run("stash", "list"); strings.Count(got, "\n") != 0 || !strings.Contains(got, "precious") {
		t.Fatalf("stash stack changed; stash list = %q", got)
	}
}

// With one modified file the porcelain's leading space was trimmed off
// and the row lost ("Nothing to stage"); a path with a space came back
// C-quoted and could not be staged or discarded.
func TestStageRowsSeesEveryChange(t *testing.T) {
	repo, _ := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "f"), "modified")
	writeFile(t, filepath.Join(repo, "a b.txt"), "new")

	rows, err := stageRows(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	want := []git_workflow.StageRow{
		{Kind: git_workflow.StageModified, Path: "f"},
		{Kind: git_workflow.StageAdded, Path: "a b.txt"},
	}
	if !slices.Equal(rows, want) {
		t.Errorf("stageRows = %+v, want %+v", rows, want)
	}
}

// currentBranch used to read <dir>/.git/HEAD, so from any subdirectory
// it saw no branch: push reported a detached HEAD and commit lost its
// ticket prefix.
func TestCurrentBranchFromSubdirectory(t *testing.T) {
	repo, run := newGitRepo(t)
	run("switch", "-q", "-c", "feature/KON-7-x")
	sub := filepath.Join(repo, "src", "deep")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, dir := range []string{repo, sub} {
		if got, err := currentBranch(ctx, dir); err != nil || got != "feature/KON-7-x" {
			t.Errorf("currentBranch(%s) = %q, %v", dir, got, err)
		}
	}
	run("switch", "-q", "--detach")
	if got, err := currentBranch(ctx, sub); err != nil || got != "" {
		t.Errorf("detached: currentBranch = %q, %v; want \"\", nil", got, err)
	}
	if _, err := currentBranch(ctx, t.TempDir()); err == nil {
		t.Error("outside a repo: want an error")
	}
}

func TestCurrentBranchBaseUsesRecordedBase(t *testing.T) {
	repo, run := newGitRepo(t)
	run("branch", "develop")
	run("switch", "-q", "--no-track", "-c", "feature/KON-8", "develop")
	run("config", "branch.feature/KON-8.treemanBase", "develop")

	if got, err := currentBranchBase(context.Background(), repo); err != nil || got != "develop" {
		t.Fatalf("currentBranchBase = %q, %v; want develop", got, err)
	}
}

func TestGitSwitchMovesTheCurrentWorktreeInPlace(t *testing.T) {
	repo, run := newGitRepo(t)
	run("branch", "other")
	linked := filepath.Join(fs_path.Canonical(t.TempDir()), "linked")
	run("worktree", "add", "-q", "-b", "feature/KON-11", linked)
	t.Chdir(linked)

	if err := gitSwitch().Run(context.Background(), []string{"switch", "other"}); err != nil {
		t.Fatalf("git switch other: %v", err)
	}
	ctx := context.Background()
	if got, err := currentBranch(ctx, linked); err != nil || got != "other" {
		t.Errorf("linked worktree branch = %q, %v; want other", got, err)
	}
	if got, err := currentBranch(ctx, repo); err != nil || got != "main" {
		t.Errorf("main worktree branch = %q, %v; want main", got, err)
	}
}

func TestGitSwitchCreatesAMissingBranchInPlace(t *testing.T) {
	repo, run := newGitRepo(t)
	linked := filepath.Join(fs_path.Canonical(t.TempDir()), "linked")
	run("worktree", "add", "-q", "-b", "develop", linked)
	t.Chdir(linked)

	if err := gitSwitch().Run(context.Background(), []string{"switch", "feature/KON-13"}); err != nil {
		t.Fatalf("git switch feature/KON-13: %v", err)
	}
	ctx := context.Background()
	if got, err := currentBranch(ctx, linked); err != nil || got != "feature/KON-13" {
		t.Errorf("linked worktree branch = %q, %v; want feature/KON-13", got, err)
	}
	if got, err := currentBranch(ctx, repo); err != nil || got != "main" {
		t.Errorf("main worktree branch = %q, %v; want main", got, err)
	}
	if got := git_cmd.BranchBase(ctx, linked, "feature/KON-13"); got != "develop" {
		t.Errorf("recorded base = %q, want develop", got)
	}
}

func TestSwitchableBranchesSkipsCheckedOutBranches(t *testing.T) {
	repo, run := newGitRepo(t)
	run("branch", "free")
	run("worktree", "add", "-q", "-b", "feature/KON-12", filepath.Join(fs_path.Canonical(t.TempDir()), "linked"))
	run("remote", "add", "origin", repo)
	run("fetch", "-q", "origin")
	run("branch", "-q", "-D", "free")

	if got, want := switchableBranches(repo), []string{"free"}; !slices.Equal(got, want) {
		t.Errorf("switchableBranches = %v, want %v", got, want)
	}
	if got, want := allBranches(repo), []string{"feature/KON-12", "free", "main"}; !slices.Equal(got, want) {
		t.Errorf("allBranches = %v, want %v", got, want)
	}
}

func TestCurrentBranchBaseInfersForkParentWithoutRecordedBase(t *testing.T) {
	repo, run := newGitRepo(t)
	run("switch", "-q", "-c", "develop")
	run("commit", "-q", "--allow-empty", "-m", "develop work")
	run("switch", "-q", "--no-track", "-c", "feature/KON-10")
	run("commit", "-q", "--allow-empty", "-m", "feature work")
	run("remote", "add", "origin", repo)
	run("fetch", "-q", "origin")

	if got, err := currentBranchBase(context.Background(), repo); err != nil || got != "develop" {
		t.Fatalf("currentBranchBase = %q, %v; want develop", got, err)
	}
}

func TestCurrentBranchBaseFailsWithoutKnownBase(t *testing.T) {
	repo, run := newGitRepo(t)
	run("switch", "-q", "--no-track", "-c", "feature/KON-9", "main")

	_, err := currentBranchBase(context.Background(), repo)
	if err == nil || !strings.Contains(err.Error(), "feature/KON-9") {
		t.Fatalf("currentBranchBase err = %v; want a no-base error naming the branch", err)
	}
}

func TestCurrentBranchBaseFailsOnDetachedHead(t *testing.T) {
	repo, run := newGitRepo(t)
	run("switch", "-q", "--detach")

	if _, err := currentBranchBase(context.Background(), repo); err == nil {
		t.Fatal("detached HEAD: want an error")
	}
}
