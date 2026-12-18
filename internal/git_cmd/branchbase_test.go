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

func TestForkParent(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(run func(args ...string))
		branch string
		want   string
	}{
		{
			name: "pushed feature off a moved-on develop, beside a sibling",
			setup: func(run func(args ...string)) {
				run("switch", "-q", "-c", "develop")
				run("commit", "-q", "--allow-empty", "-m", "develop work")
				run("switch", "-q", "-c", "feature/a")
				run("commit", "-q", "--allow-empty", "-m", "a")
				run("switch", "-q", "-c", "feature/b", "develop")
				run("commit", "-q", "--allow-empty", "-m", "b")
				run("switch", "-q", "develop")
				run("commit", "-q", "--allow-empty", "-m", "more develop work")
			},
			branch: "feature/a",
			want:   "develop",
		},
		{
			name: "feature off another feature",
			setup: func(run func(args ...string)) {
				run("switch", "-q", "-c", "develop")
				run("commit", "-q", "--allow-empty", "-m", "develop work")
				run("switch", "-q", "-c", "feature/a")
				run("commit", "-q", "--allow-empty", "-m", "a")
				run("switch", "-q", "-c", "feature/a-follow-up")
				run("commit", "-q", "--allow-empty", "-m", "follow-up")
			},
			branch: "feature/a-follow-up",
			want:   "feature/a",
		},
		{
			name: "a branch forked off this one is not its parent",
			setup: func(run func(args ...string)) {
				run("switch", "-q", "-c", "develop")
				run("commit", "-q", "--allow-empty", "-m", "develop work")
				run("switch", "-q", "-c", "feature/a")
				run("commit", "-q", "--allow-empty", "-m", "a")
				run("switch", "-q", "-c", "child")
				run("commit", "-q", "--allow-empty", "-m", "child")
			},
			branch: "feature/a",
			want:   "develop",
		},
		{
			name: "fresh branch without commits of its own",
			setup: func(run func(args ...string)) {
				run("switch", "-q", "-c", "develop")
				run("commit", "-q", "--allow-empty", "-m", "develop work")
				run("branch", "feature/a")
			},
			branch: "feature/a",
			want:   "develop",
		},
		{
			name: "default branch wins a tie",
			setup: func(run func(args ...string)) {
				run("branch", "develop")
				run("switch", "-q", "-c", "feature/a")
				run("commit", "-q", "--allow-empty", "-m", "a")
			},
			branch: "feature/a",
			want:   "main",
		},
		{
			name: "orphan branch shares no history",
			setup: func(run func(args ...string)) {
				run("switch", "-q", "--orphan", "feature/orphan")
				run("commit", "-q", "--allow-empty", "-m", "orphan")
			},
			branch: "feature/orphan",
			want:   "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo, run := newBranchBaseRepo(t)
			c.setup(run)
			run("fetch", "-q", "origin")
			got, err := ForkParent(context.Background(), repo, c.branch, "main")
			if err != nil || got != c.want {
				t.Fatalf("ForkParent(%s) = %q, %v; want %q", c.branch, got, err, c.want)
			}
		})
	}
}
