//go:build e2e

package cli_surface_e2e

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestEveryWorktreeCommandTakesTheSameSelector pins #309: every command
// whose object is a worktree names it the same way — a branch, a path
// (absolute or ./), a #id, "." for the cwd's worktree and "-" for the
// previously visited one — through one resolver.
func TestEveryWorktreeCommandTakesTheSameSelector(t *testing.T) {
	e := newEnv(t)
	repo := newGitRepo(t)
	t.Cleanup(func() { stopDaemon(t, e) })
	writeConfig(t, repo, minimalConfig)
	wtA := filepath.Join(repo, ".worktrees", "feat_a")
	mustGit(t, repo, "worktree", "add", "-q", "-b", "feature/a", wtA)
	ctx := context.Background()
	st := openStore(t, e)
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	idA, err := st.EnsureWorktree(ctx, repoID, wtA, "feat_a", "feature/a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx,
		`INSERT INTO events(ts, level, repo_id, worktree_id, event_type, message, payload_json)
		 VALUES (?, 'info', ?, ?, 'fixture_event', 'seeded for feat_a', '{}')`,
		time.Now().UnixMilli(), repoID, idA); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchWorktreeVisited(ctx, idA); err != nil {
		t.Fatal(err)
	}

	selectors := []struct {
		name, cwd, selector string
	}{
		{"branch", repo, "feature/a"},
		{"slug", repo, "feat_a"},
		{"absolute path", repo, wtA},
		{"relative path", repo, "./" + filepath.Join(".worktrees", "feat_a")},
		{"id", repo, "#" + strconv.FormatInt(idA, 10)},
		{"cwd", wtA, "."},
		{"previous", repo, "-"},
	}
	commands := []struct {
		name string
		argv func(selector string) []string
		want string
		// refusedInside is the refusal a command gives when its
		// worktree is the one the shell stands in.
		refusedInside string
	}{
		{"go", func(s string) []string { return []string{"go", s} }, wtA, ""},
		{"worktree show", func(s string) []string { return []string{"worktree", "show", s, "--json"} }, `"slug":"feat_a"`, ""},
		{"logs -w", func(s string) []string { return []string{"logs", "-w", s, "--json"} }, "seeded for feat_a", ""},
		{"logs tail -w", func(s string) []string { return []string{"logs", "tail", "-w", s, "--json"} }, "seeded for feat_a", ""},
		{"logs hooks", func(s string) []string { return []string{"logs", "hooks", s, "--json"} }, "", ""},
		{"db status", func(s string) []string { return []string{"db", "status", s, "--json"} }, "", ""},
		{"db prepare --dry-run", func(s string) []string { return []string{"db", "prepare", s, "--dry-run", "--json"} }, "", ""},
		{
			"worktree delete --dry-run",
			func(s string) []string { return []string{"worktree", "delete", s, "--dry-run"} },
			wtA, "refusing to delete the worktree you're in",
		},
	}
	for _, cmd := range commands {
		for _, sel := range selectors {
			t.Run(cmd.name+"/"+sel.name, func(t *testing.T) {
				res := e.run(t, sel.cwd, cmd.argv(sel.selector)...)
				if cmd.refusedInside != "" && sel.cwd == wtA {
					if res.err == nil || !strings.Contains(res.stderr, cmd.refusedInside) {
						t.Fatalf("%v inside its worktree: %v; want the refusal %q\nstderr:\n%s",
							cmd.argv(sel.selector), res.err, cmd.refusedInside, res.stderr)
					}
					return
				}
				if res.err != nil {
					t.Fatalf("%v from %s: %v\nstdout:\n%s\nstderr:\n%s", cmd.argv(sel.selector), sel.cwd, res.err, res.stdout, res.stderr)
				}
				if !strings.Contains(res.stdout+res.stderr, cmd.want) {
					t.Errorf(
						"%v: output does not contain %q:\nstdout:\n%s\nstderr:\n%s",
						cmd.argv(sel.selector),
						cmd.want,
						res.stdout,
						res.stderr,
					)
				}
			})
		}
	}
}

// TestDirFlagIsRunningThere pins -C: a command run with -C <dir> from
// anywhere gives what it gives when run in <dir>.
func TestDirFlagIsRunningThere(t *testing.T) {
	e := newEnv(t)
	repo, wtA, _ := makeWorktreeFixture(t, e)
	outside := t.TempDir()
	for _, tc := range []struct {
		dir  string
		args []string
	}{
		{wtA, []string{"worktree", "show", "--json"}},
		{repo, []string{"worktree", "show", "feature/b", "--json"}},
		{repo, []string{"worktree", "list", "--json"}},
	} {
		inside := e.run(t, tc.dir, tc.args...)
		if inside.err != nil {
			t.Fatalf("%v in %s: %v\nstderr:\n%s", tc.args, tc.dir, inside.err, inside.stderr)
		}
		viaC := e.run(t, outside, append([]string{"-C", tc.dir}, tc.args...)...)
		if viaC.err != nil {
			t.Fatalf("-C %s %v: %v\nstderr:\n%s", tc.dir, tc.args, viaC.err, viaC.stderr)
		}
		if viaC.stdout != inside.stdout {
			t.Errorf("-C %s %v differs from running there:\n-C:\n%s\nthere:\n%s", tc.dir, tc.args, viaC.stdout, inside.stdout)
		}
	}
}

// TestRemovedSpellingsNameTheirReplacement pins the breaking half of
// #309: --repo and -w fail as usage errors that say what replaced them.
func TestRemovedSpellingsNameTheirReplacement(t *testing.T) {
	e := newEnv(t)
	repo, _, _ := makeWorktreeFixture(t, e)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"worktree", "show", "--repo", repo}, "-C <dir>"},
		{[]string{"db", "prepare", "-r", repo}, "-C <dir>"},
		{[]string{"db", "prepare", "-w", "feature/a"}, "[worktree] argument"},
		{[]string{"hook", "run", "pre-delete", "--worktree", "feature/a"}, "[worktree] argument"},
	} {
		res := e.run(t, repo, tc.args...)
		if code := exitCode(res.err); code != usageExit {
			t.Errorf("%v: exit = %d, want %d\nstderr:\n%s", tc.args, code, usageExit, res.stderr)
		}
		if !strings.Contains(res.stderr, tc.want) {
			t.Errorf("%v: stderr does not name %q:\n%s", tc.args, tc.want, res.stderr)
		}
	}
}

// TestUnknownWorktreeIsNotFound pins the no-match contract: exit 4 and
// the closest names.
func TestUnknownWorktreeIsNotFound(t *testing.T) {
	e := newEnv(t)
	repo, _, _ := makeWorktreeFixture(t, e)
	res := e.run(t, repo, "worktree", "show", "feature/aa")
	if code := exitCode(res.err); code != notFoundExit {
		t.Fatalf("exit = %d, want %d\nstderr:\n%s", code, notFoundExit, res.stderr)
	}
	for _, want := range []string{`no worktree matches "feature/aa"`, "did you mean: feature/a"} {
		if !strings.Contains(res.stderr, want) {
			t.Errorf("stderr does not contain %q:\n%s", want, res.stderr)
		}
	}
}
