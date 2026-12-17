//go:build e2e

package cli_surface_e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/store"
)

type goFixture struct {
	e        *env
	repo     string
	existing string
	st       *store.Store
	repoID   int64
}

func newGoFixture(t *testing.T) goFixture {
	t.Helper()
	e := newEnv(t)
	repo := newGitRepo(t)
	t.Cleanup(func() { stopDaemon(t, e) })
	writeConfig(t, repo, "worktrees:\n  root: .worktrees\n")
	existing := filepath.Join(repo, ".worktrees", "existing")
	mustGit(t, repo, "worktree", "add", "-q", "-b", "feature/existing", existing)
	ctx := context.Background()
	st := openStore(t, e)
	f := goFixture{e: e, repo: repo, existing: existing, st: st}
	var err error
	if f.repoID, err = st.EnsureRepo(ctx, repo, "repo"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.EnsureMainWorktree(ctx, f.repoID, repo, "main_main", "main"); err != nil {
		t.Fatal(err)
	}
	id, err := st.EnsureWorktree(ctx, f.repoID, existing, "existing", "feature/existing")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeSetUp(ctx, id); err != nil {
		t.Fatal(err)
	}
	return f
}

func assertGoStdoutPath(t *testing.T, res cliResult, want string) {
	t.Helper()
	if res.err != nil {
		t.Fatalf("go: %v\nstdout:\n%s\nstderr:\n%s", res.err, res.stdout, res.stderr)
	}
	if res.stdout != want+"\n" {
		t.Errorf("stdout = %q, want exactly one line %q", res.stdout, want)
	}
}

func assertMainCheckoutUnchanged(t *testing.T, repo, wantBranch, wantHead string) {
	t.Helper()
	if got := strings.TrimSpace(gitOut(t, repo, "branch", "--show-current")); got != wantBranch {
		t.Errorf("main checkout branch = %q, want %q", got, wantBranch)
	}
	if got := strings.TrimSpace(gitOut(t, repo, "rev-parse", "HEAD")); got != wantHead {
		t.Errorf("main checkout HEAD = %q, want %q", got, wantHead)
	}
}

func TestGo(t *testing.T) {
	t.Run("existing worktree", func(t *testing.T) {
		f := newGoFixture(t)
		head := strings.TrimSpace(gitOut(t, f.repo, "rev-parse", "HEAD"))
		res := f.e.run(t, f.repo, "go", "feature/existing")
		assertGoStdoutPath(t, res, f.existing)
		assertMainCheckoutUnchanged(t, f.repo, "main", head)
	})

	t.Run("path", func(t *testing.T) {
		f := newGoFixture(t)
		head := strings.TrimSpace(gitOut(t, f.repo, "rev-parse", "HEAD"))
		res := f.e.run(t, f.repo, "go", f.existing)
		assertGoStdoutPath(t, res, f.existing)
		assertMainCheckoutUnchanged(t, f.repo, "main", head)
	})

	t.Run("main", func(t *testing.T) {
		f := newGoFixture(t)
		head := strings.TrimSpace(gitOut(t, f.repo, "rev-parse", "HEAD"))
		res := f.e.run(t, f.repo, "go", "main")
		assertGoStdoutPath(t, res, f.repo)
		assertMainCheckoutUnchanged(t, f.repo, "main", head)
	})

	t.Run("previous", func(t *testing.T) {
		f := newGoFixture(t)
		head := strings.TrimSpace(gitOut(t, f.repo, "rev-parse", "HEAD"))
		visited := f.e.run(t, f.repo, "go", "feature/existing")
		assertGoStdoutPath(t, visited, f.existing)
		res := f.e.run(t, f.repo, "go", "-")
		assertGoStdoutPath(t, res, f.existing)
		assertMainCheckoutUnchanged(t, f.repo, "main", head)
	})

	t.Run("new branch", func(t *testing.T) {
		f := newGoFixture(t)
		head := strings.TrimSpace(gitOut(t, f.repo, "rev-parse", "HEAD"))
		res := f.e.run(t, f.repo, "go", "feature/new")
		created := filepath.Join(f.repo, ".worktrees", "feature", "new")
		assertGoStdoutPath(t, res, created)
		if _, err := os.Stat(created); err != nil {
			t.Fatalf("created worktree %s is missing: %v", created, err)
		}
		if got := strings.TrimSpace(gitOut(t, created, "branch", "--show-current")); got != "feature/new" {
			t.Errorf("new worktree branch = %q, want feature/new", got)
		}
		assertMainCheckoutUnchanged(t, f.repo, "main", head)
	})

	t.Run("remote-only branch", func(t *testing.T) {
		f := newGoFixture(t)
		head := strings.TrimSpace(gitOut(t, f.repo, "rev-parse", "HEAD"))
		origin := t.TempDir()
		mustGit(t, origin, "init", "-q", "--bare", "-b", "main")
		mustGit(t, f.repo, "remote", "add", "origin", origin)
		mustGit(t, f.repo, "push", "-q", "-u", "origin", "main")
		mustGit(t, f.repo, "push", "-q", "origin", "HEAD:refs/heads/feature/remote")
		mustGit(t, f.repo, "fetch", "-q", "origin")
		if out := strings.TrimSpace(gitOut(t, f.repo, "branch", "--list", "feature/remote")); out != "" {
			t.Fatalf("feature/remote unexpectedly exists locally before go: %q", out)
		}

		res := f.e.run(t, f.repo, "go", "feature/remote")
		created := filepath.Join(f.repo, ".worktrees", "feature", "remote")
		assertGoStdoutPath(t, res, created)
		if got := strings.TrimSpace(gitOut(t, created, "branch", "--show-current")); got != "feature/remote" {
			t.Errorf("remote worktree branch = %q, want feature/remote", got)
		}
		if got := strings.TrimSpace(gitOut(t, created, "rev-parse", "HEAD")); got != head {
			t.Errorf("remote worktree HEAD = %q, want remote tip %q", got, head)
		}
		assertMainCheckoutUnchanged(t, f.repo, "main", head)
	})

	t.Run("--no-create on an unknown name exits 4 and creates nothing", func(t *testing.T) {
		f := newGoFixture(t)
		beforeWorktrees := gitOut(t, f.repo, "worktree", "list", "--porcelain")
		beforeBranches := gitOut(t, f.repo, "branch", "--list")
		var beforeRows int
		if err := f.st.DB.QueryRowContext(context.Background(), `SELECT count(*) FROM worktrees`).Scan(&beforeRows); err != nil {
			t.Fatal(err)
		}
		res := f.e.run(t, f.repo, "go", "--no-create", "feature/ghost")
		if code := exitCode(res.err); code != notFoundExit {
			t.Fatalf("exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, notFoundExit, res.stdout, res.stderr)
		}
		if res.stdout != "" {
			t.Errorf("stdout = %q, want empty on failure", res.stdout)
		}
		if after := gitOut(t, f.repo, "worktree", "list", "--porcelain"); after != beforeWorktrees {
			t.Errorf("--no-create changed git worktrees:\nbefore:\n%s\nafter:\n%s", beforeWorktrees, after)
		}
		if after := gitOut(t, f.repo, "branch", "--list"); after != beforeBranches {
			t.Errorf("--no-create changed branches:\nbefore:\n%s\nafter:\n%s", beforeBranches, after)
		}
		var afterRows int
		if err := f.st.DB.QueryRowContext(context.Background(), `SELECT count(*) FROM worktrees`).Scan(&afterRows); err != nil {
			t.Fatal(err)
		}
		if afterRows != beforeRows {
			t.Errorf("--no-create changed registry rows from %d to %d", beforeRows, afterRows)
		}
		if _, err := os.Stat(filepath.Join(f.repo, ".worktrees", "feature", "ghost")); err == nil {
			t.Error("--no-create created the worktree directory")
		}
	})

	t.Run("shell shim tm - goes to the previous worktree", func(t *testing.T) {
		shell, err := exec.LookPath("bash")
		if err != nil {
			t.Skip("bash not on PATH")
		}
		f := newGoFixture(t)
		other := filepath.Join(f.repo, ".worktrees", "other")
		mustGit(t, f.repo, "worktree", "add", "-q", "-b", "feature/other", other)
		id, err := f.st.EnsureWorktree(context.Background(), f.repoID, other, "other", "feature/other")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.st.MarkWorktreeSetUp(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		for _, branch := range []string{"feature/existing", "feature/other"} {
			if res := f.e.run(t, f.repo, "go", branch); res.err != nil {
				t.Fatalf("go %s: %v\nstderr:\n%s", branch, res.err, res.stderr)
			}
		}
		binDir := t.TempDir()
		if err := os.Symlink(sharedBin(t), filepath.Join(binDir, "treeman")); err != nil {
			t.Fatal(err)
		}
		env := f.e.block()
		for i, kv := range env {
			if strings.HasPrefix(kv, "PATH=") {
				env[i] = "PATH=" + binDir + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
			}
		}
		cmd := exec.Command(shell, "--noprofile", "--norc", "-c", `eval "$(treeman shell-init bash)"; tm -; pwd`)
		cmd.Dir = other
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tm -: %v\n%s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != f.existing {
			t.Errorf("tm - landed in %q, want %q\n%s", got, f.existing, out)
		}
	})
}
