package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/git_env"
)

const trackedFile = "app.txt"

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func assertBody(t *testing.T, path, want string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != want {
		t.Fatalf("%s = %q, want %q", path, body, want)
	}
}

func createDeferred(t *testing.T) (res CreateResult, tail CreateTail) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	st := withTempStore(t)
	repo := gitRepo(t, "main")
	if err := os.WriteFile(filepath.Join(repo, trackedFile), []byte("tracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, repo, "add", trackedFile)
	gitOut(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "app")
	hook := filepath.Join(repo, ".git", "hooks", postCheckoutHook)
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho \"$1 $2 $3\" >> \"$(git rev-parse --git-dir)/hook-args\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, tail, err := CreateInStore(t.Context(), CreateRequest{RepoRoot: repo, Branch: "feat", DeferCheckout: true}, st, NoopSink{})
	if err != nil {
		t.Fatal(err)
	}
	return res, tail
}

func gitDirOf(t *testing.T, wtPath string) string {
	t.Helper()
	dir, err := git_env.GitDir(wtPath)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDeferredCheckoutMatchesAnOrdinaryOne(t *testing.T) {
	res, tail := createDeferred(t)
	if _, err := os.Stat(filepath.Join(res.WtPath, trackedFile)); err == nil {
		t.Fatal("a deferred create wrote the tracked files itself")
	}
	if tail.Checkout == nil || !tail.Finalize {
		t.Fatalf("tail = %+v, want a checkout and a finalize", tail)
	}
	if err := tail.Checkout.Apply(t.Context(), NoopSink{}); err != nil {
		t.Fatal(err)
	}
	assertBody(t, filepath.Join(res.WtPath, trackedFile), "tracked\n")
	if dirty := gitOut(t, res.WtPath, "status", "--porcelain"); dirty != "" {
		t.Fatalf("worktree is dirty after its checkout:\n%s", dirty)
	}
	head := gitOut(t, res.WtPath, "rev-parse", "HEAD")
	assertBody(t, filepath.Join(gitDirOf(t, res.WtPath), "hook-args"), strings.Repeat("0", len(head))+" "+head+" 1\n")
}

func TestFinishCheckoutResumesAfterAnInterruptedOne(t *testing.T) {
	res, _ := createDeferred(t)
	if err := os.WriteFile(filepath.Join(gitDirOf(t, res.WtPath), git_env.IndexLock), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := FinishCheckout(t.Context(), res.WtPath); err != nil {
		t.Fatal(err)
	}
	assertBody(t, filepath.Join(res.WtPath, trackedFile), "tracked\n")
}

func TestFinishCheckoutKeepsTheUsersWork(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, wtPath string)
	}{
		{"already finished", func(t *testing.T, wtPath string) {
			t.Helper()
			if err := FinishCheckout(t.Context(), wtPath); err != nil {
				t.Fatal(err)
			}
		}},
		{"checked out by the user", func(t *testing.T, wtPath string) {
			t.Helper()
			gitOut(t, wtPath, "reset", "--hard", "-q")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, _ := createDeferred(t)
			tc.prepare(t, res.WtPath)
			edited := filepath.Join(res.WtPath, trackedFile)
			if err := os.WriteFile(edited, []byte("mine\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := FinishCheckout(t.Context(), res.WtPath); err != nil {
				t.Fatal(err)
			}
			assertBody(t, edited, "mine\n")
		})
	}
}

func TestFinishCheckoutLeavesAForeignNoCheckoutWorktreeEmpty(t *testing.T) {
	repo, _ := makeLinkedWorktree(t, map[string]string{trackedFile: "tracked\n"})
	wtPath := filepath.Join(repo, ".worktrees", "sparse")
	gitOut(t, repo, "worktree", "add", "-q", "--no-checkout", "-b", "sparse", wtPath)
	if err := FinishCheckout(t.Context(), wtPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wtPath, trackedFile)); err == nil {
		t.Fatal("files were written into a worktree the user added with --no-checkout")
	}
}

func TestDeferredCheckoutExcludesSkipHooks(t *testing.T) {
	_, _, err := CreateInStore(
		t.Context(),
		CreateRequest{RepoRoot: "/r", Branch: "b", SkipHooks: true, DeferCheckout: true},
		nil,
		NoopSink{},
	)
	if err == nil || !strings.Contains(err.Error(), "cannot defer its checkout") {
		t.Fatalf("err = %v, want the combination refused", err)
	}
}
