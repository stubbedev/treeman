package git_cmd

import (
	"context"
	"os/exec"
	"testing"
)

func newBranchBaseRepo(t *testing.T) (string, func(args ...string)) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		full := append([]string{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)
		if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("commit", "-q", "--allow-empty", "-m", "init")
	run("remote", "add", "origin", repo)
	run("fetch", "-q", "origin")
	return repo, run
}

func TestStripRemotePrefix(t *testing.T) {
	repo, _ := newBranchBaseRepo(t)
	cases := []struct{ in, want string }{
		{"origin/develop", "develop"},
		{"origin/release/9.4.0", "release/9.4.0"},
		{"develop", "develop"},
		{"upstream/main", "upstream/main"},
	}
	for _, c := range cases {
		if got := StripRemotePrefix(context.Background(), repo, c.in); got != c.want {
			t.Errorf("StripRemotePrefix(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestResolveBranchBasePrefersRecordedBase(t *testing.T) {
	repo, run := newBranchBaseRepo(t)
	run("branch", "develop")
	run("branch", "--track", "feature/KON-1", "origin/main")
	ctx := context.Background()
	RecordBranchBase(ctx, repo, "feature/KON-1", "origin/develop")

	if got := ResolveBranchBase(ctx, repo, "feature/KON-1"); got != "develop" {
		t.Fatalf("ResolveBranchBase = %q, want develop", got)
	}
}

func TestResolveBranchBaseFallsBackToUpstream(t *testing.T) {
	repo, run := newBranchBaseRepo(t)
	run("branch", "--track", "feature/KON-1", "origin/main")

	if got := ResolveBranchBase(context.Background(), repo, "feature/KON-1"); got != "main" {
		t.Fatalf("ResolveBranchBase = %q, want main", got)
	}
}

func TestResolveBranchBaseIgnoresOwnUpstream(t *testing.T) {
	repo, run := newBranchBaseRepo(t)
	run("branch", "--set-upstream-to=origin/main", "main")

	if got := ResolveBranchBase(context.Background(), repo, "main"); got != "" {
		t.Fatalf("ResolveBranchBase(main tracking origin/main) = %q, want \"\"", got)
	}
}

func TestResolveBranchBaseEmptyWithoutBaseOrUpstream(t *testing.T) {
	repo, run := newBranchBaseRepo(t)
	run("branch", "--no-track", "feature/KON-1", "main")

	if got := ResolveBranchBase(context.Background(), repo, "feature/KON-1"); got != "" {
		t.Fatalf("ResolveBranchBase = %q, want \"\"", got)
	}
}
