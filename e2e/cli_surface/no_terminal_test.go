//go:build e2e

package cli_surface_e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/clierr"
	"github.com/stubbedev/treeman/internal/store"
)

var (
	usageExit    = clierr.KindUsage.ExitCode()
	notFoundExit = clierr.KindNotFound.ExitCode()
)

// noTerminalDeadline is how long a command run without a terminal may
// take to refuse: it must fail at once, never wait for a key press.
const noTerminalDeadline = time.Second

// exitCode is the process exit status behind a cliResult error.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// noTerminalFixture is a repo every picker and confirmation has
// something to offer in: registered linked worktrees (one merged and
// clean, one dirty), a stash, a spare branch, uncommitted changes, a
// protected main ahead of its origin, and a second repo without a
// config for the commands that scaffold one.
type noTerminalFixture struct {
	repo     string
	bare     string
	origin   string
	clean    string
	dirty    string
	registry *store.Store
}

func newNoTerminalFixture(t *testing.T, e *env) noTerminalFixture {
	t.Helper()
	f := noTerminalFixture{repo: newGitRepo(t), bare: newGitRepo(t), origin: t.TempDir()}
	t.Cleanup(func() { stopDaemon(t, e) })
	mustGit(t, f.origin, "init", "-q", "--bare", "-b", "main")
	writeConfig(t, f.repo, minimalConfig)
	mustGit(t, f.repo, "add", "-A")
	mustGit(t, f.repo, "commit", "-q", "-m", "config")
	mustGit(t, f.repo, "remote", "add", "origin", f.origin)
	mustGit(t, f.repo, "push", "-q", "-u", "origin", "main")
	mustGit(t, f.repo, "config", "gp.protected", "main")
	mustGit(t, f.repo, "commit", "-q", "--allow-empty", "-m", "unpushed")
	mustGit(t, f.repo, "branch", "topic")

	f.clean = filepath.Join(f.repo, ".worktrees", "feat_clean")
	f.dirty = filepath.Join(f.repo, ".worktrees", "feat_dirty")
	mustGit(t, f.repo, "worktree", "add", "-q", "-b", "feature/clean", f.clean)
	mustGit(t, f.repo, "worktree", "add", "-q", "-b", "feature/dirty", f.dirty)
	writeFile(t, filepath.Join(f.dirty, "wip.txt"), "unsaved\n")

	writeFile(t, filepath.Join(f.repo, "stashed.txt"), "stash me\n")
	mustGit(t, f.repo, "stash", "push", "-q", "-u")
	writeFile(t, filepath.Join(f.repo, "pending.txt"), "pending\n")
	writeFile(t, filepath.Join(f.repo, "README.md"), "edited\n")

	ctx := context.Background()
	f.registry = openStore(t, e)
	repoID, err := f.registry.EnsureRepo(ctx, f.repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []struct{ path, slug, branch string }{
		{f.clean, "feat_clean", "feature/clean"},
		{f.dirty, "feat_dirty", "feature/dirty"},
	} {
		if _, err := f.registry.EnsureWorktree(ctx, repoID, w.path, w.slug, w.branch); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// snapshot captures everything a refused command must leave alone: the
// registry, every checkout's status, the stash, the branches, the
// origin's main and the files of the unconfigured repo.
func (f noTerminalFixture) snapshot(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	rows, err := f.registry.DB.QueryContext(context.Background(),
		`SELECT r.path, w.path, COALESCE(w.branch, ''), COALESCE(w.deleted_at, 0)
		   FROM worktrees w JOIN repos r ON r.id = w.repo_id
		  ORDER BY w.id`)
	if err != nil {
		t.Fatalf("read the registry: %v", err)
	}
	for rows.Next() {
		var repo, path, branch string
		var deleted int64
		if err := rows.Scan(&repo, &path, &branch, &deleted); err != nil {
			t.Fatalf("scan the registry: %v", err)
		}
		fmt.Fprintf(&b, "registry %s %s %s %d\n", repo, path, branch, deleted)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("read the registry: %v", err)
	}
	for _, dir := range []string{f.repo, f.clean, f.dirty, f.bare} {
		fmt.Fprintf(&b, "status %s\n%s", dir, gitOut(t, dir, "status", "--porcelain", "--untracked-files=all"))
	}
	fmt.Fprintf(&b, "stash\n%s", gitOut(t, f.repo, "stash", "list"))
	fmt.Fprintf(&b, "branches\n%s", gitOut(t, f.repo, "branch", "--list"))
	fmt.Fprintf(&b, "origin %s", gitOut(t, f.origin, "rev-parse", "main"))
	return b.String()
}

// runWithoutTerminal runs treeman with stdin from /dev/null and stdout
// to a pipe, and reports how long it took.
func runWithoutTerminal(t *testing.T, e *env, cwd string, args ...string) (cliResult, time.Duration) {
	t.Helper()
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sharedBin(t), args...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), e.block()...)
	cmd.Stdin = devNull
	var sout, serr strings.Builder
	cmd.Stdout = &sout
	cmd.Stderr = &serr
	start := time.Now()
	err = cmd.Run()
	return cliResult{stdout: sout.String(), stderr: serr.String(), err: err}, time.Since(start)
}

// TestNoTerminalNeverPrompts runs every command that opens a picker or
// asks for confirmation without a terminal: each one fails at once
// with exit 2, says what it needed, and changes nothing.
func TestNoTerminalNeverPrompts(t *testing.T) {
	e := newEnv(t)
	f := newNoTerminalFixture(t, e)
	const (
		needsTerminal   = "needs a terminal"
		confirmRequired = "confirmation required; pass --yes"
	)
	cases := []struct {
		name string
		dir  string
		args []string
		want []string
	}{
		{
			"worktree delete picker",
			f.repo,
			[]string{"worktree", "delete"},
			[]string{
				"treeman worktree delete: <worktree> is required when not running in a terminal",
				"usage: treeman worktree delete",
			},
		},
		{
			"worktree go without a name", f.repo,
			[]string{"worktree", "go"},
			[]string{"treeman worktree go: <name-or-branch> is required", "usage: treeman worktree go"},
		},
		{
			"git switch picker", f.repo,
			[]string{"git", "switch"},
			[]string{"treeman git switch: <branch> is required when not running in a terminal", "usage: treeman git switch"},
		},
		{
			"git switch branch wizard", f.repo,
			[]string{"git", "switch", "newthing"},
			[]string{"treeman git switch: a branch name with a prefix (feature/newthing) is required when not running in a terminal"},
		},
		{"git stash pop picker", f.repo, []string{"git", "stash", "pop"}, []string{"treeman git stash pop: " + needsTerminal}},
		{
			"git diff --pick", f.repo,
			[]string{"git", "diff", "--pick"},
			[]string{"treeman git diff: <branch> is required when not running in a terminal"},
		},
		{"git pull --pick", f.repo, []string{"git", "pull", "--pick"}, []string{"treeman git pull: " + needsTerminal}},
		{"git branch-delete", f.repo, []string{"git", "branch-delete"}, []string{"treeman git branch-delete: " + needsTerminal}},
		{"git discard", f.repo, []string{"git", "discard"}, []string{"treeman git discard: " + needsTerminal}},
		{"git add", f.repo, []string{"git", "add", "pending.txt"}, []string{"treeman git add: " + needsTerminal}},
		{"git fixup", f.repo, []string{"git", "fixup"}, []string{"treeman git fixup: " + needsTerminal}},
		{"git log", f.repo, []string{"git", "log"}, []string{"treeman git log: " + needsTerminal}},
		{"tui", f.repo, []string{"tui"}, []string{"treeman tui: " + needsTerminal}},
		{
			"init --interactive", f.bare,
			[]string{"init", "--interactive"},
			[]string{"treeman init: --engine is required when not running in a terminal"},
		},
		{
			"worktree delete of a dirty worktree", f.repo,
			[]string{"worktree", "delete", "feature/dirty"},
			[]string{"treeman worktree delete: " + confirmRequired, f.dirty, "uncommitted changes"},
		},
		{
			"worktree delete of several", f.repo,
			[]string{"worktree", "delete", "feature/clean", "feature/dirty"},
			[]string{"treeman worktree delete: " + confirmRequired, f.dirty + " (feature/dirty) — uncommitted changes"},
		},
		{
			"worktree gc", f.repo,
			[]string{"worktree", "gc", "--merged=main"},
			[]string{"treeman worktree gc: " + confirmRequired, "feature/clean", "reclaimable:"},
		},
		{
			"git stash clear", f.repo,
			[]string{"git", "stash", "clear"},
			[]string{"treeman git stash clear: " + confirmRequired, "Drop all 1 stash(es)?"},
		},
		{"git wipe", f.repo, []string{"git", "wipe"}, []string{"treeman git wipe: " + confirmRequired}},
		{"git wipe --all", f.repo, []string{"git", "wipe", "--all"}, []string{"treeman git wipe: " + confirmRequired}},
		{
			"git push to a protected branch", f.repo,
			[]string{"git", "push"},
			[]string{"treeman git push: " + confirmRequired, "protected branch"},
		},
		{"daemon uninstall", f.repo, []string{"daemon", "uninstall"}, []string{"treeman daemon uninstall: " + confirmRequired}},
		{
			"doctor --fix", f.bare,
			[]string{"doctor", "--fix"},
			[]string{"treeman doctor: " + confirmRequired, "scaffold " + filepath.Join(f.bare, ".treeman.yaml")},
		},
		{
			"registry remove", f.repo,
			[]string{"registry", "remove"},
			[]string{"treeman registry remove: " + confirmRequired, f.repo},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := f.snapshot(t)
			res, took := runWithoutTerminal(t, e, tc.dir, tc.args...)
			if code := exitCode(res.err); code != usageExit {
				t.Fatalf("exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, usageExit, res.stdout, res.stderr)
			}
			if took > noTerminalDeadline {
				t.Errorf("took %s to refuse, want under %s", took, noTerminalDeadline)
			}
			for _, want := range tc.want {
				if !strings.Contains(res.stderr, want) {
					t.Errorf("stderr does not contain %q:\n%s", want, res.stderr)
				}
			}
			if res.stdout != "" {
				t.Errorf("stdout must stay empty, got:\n%s", res.stdout)
			}
			if after := f.snapshot(t); after != before {
				t.Errorf("the refused command changed state:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// TestNoTerminalYesProceeds pins the other half of the contract: with
// --yes a confirmation proceeds without a terminal and says on stderr
// what it assumed.
func TestNoTerminalYesProceeds(t *testing.T) {
	e := newEnv(t)
	f := newNoTerminalFixture(t, e)
	res, _ := runWithoutTerminal(t, e, f.repo, "--yes", "git", "stash", "clear")
	if res.err != nil {
		t.Fatalf("git stash clear --yes: %v\nstderr:\n%s", res.err, res.stderr)
	}
	if !strings.Contains(res.stderr, "Drop all 1 stash(es)? → yes (--yes)") {
		t.Errorf("stderr does not say what --yes assumed:\n%s", res.stderr)
	}
	if stashes := gitOut(t, f.repo, "stash", "list"); stashes != "" {
		t.Errorf("the stash survived a confirmed clear:\n%s", stashes)
	}
}
