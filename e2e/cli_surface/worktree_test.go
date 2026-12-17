//go:build e2e

package cli_surface_e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/clierr"
)

// makeWorktreeFixture lays down a git repo + .treeman.yaml, registers
// two worktrees in the SQLite DB, and writes a few seed events.
// Returns the repo root and the two worktree paths the tests then
// invoke commands against.
func makeWorktreeFixture(t *testing.T, e *env) (repo, wtA, wtB string) {
	t.Helper()
	repo = newGitRepo(t)
	// `wt delete` against this fixture auto-spawns a daemon that does the
	// git-worktree teardown inside `repo` asynchronously. Stop + drain it
	// before the repo's temp dir is removed (registered after newGitRepo
	// so it runs first under LIFO cleanup) to avoid a RemoveAll race.
	t.Cleanup(func() { stopDaemon(t, e) })
	writeConfig(t, repo, minimalConfig)
	wtA = filepath.Join(repo, ".worktrees", "feat_a")
	wtB = filepath.Join(repo, ".worktrees", "feat_b")
	for _, d := range []string{wtA, wtB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	st := openStore(t, e)
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	aID, err := st.EnsureWorktree(ctx, repoID, wtA, "feat_a", "feature/a")
	if err != nil {
		t.Fatal(err)
	}
	bID, err := st.EnsureWorktree(ctx, repoID, wtB, "feat_b", "feature/b")
	if err != nil {
		t.Fatal(err)
	}
	// Seed an event per worktree so `wt show` and `wt logs` have
	// something to print.
	for _, w := range []struct {
		id   int64
		slug string
	}{{aID, "feat_a"}, {bID, "feat_b"}} {
		if _, err := st.DB.ExecContext(ctx,
			`INSERT INTO events(ts, level, repo_id, worktree_id, event_type, message, payload_json)
			 VALUES (?, 'info', ?, ?, 'fixture_event', ?, '{}')`,
			time.Now().UnixMilli(), repoID, w.id, "seeded for "+w.slug); err != nil {
			t.Fatal(err)
		}
	}
	return repo, wtA, wtB
}

// ── treeman wt list ──────────────────────────────────────────────

func TestWtList(t *testing.T) {
	t.Run("empty registry prints info line, exits 0", func(t *testing.T) {
		repo := newGitRepo(t)
		e := newEnv(t)
		res := e.run(t, repo, "worktree", "list")
		if res.err != nil {
			t.Fatalf("wt list: %v\nstderr:\n%s", res.err, res.stderr)
		}
		// No worktrees → expected to print a "no worktrees" hint
		// rather than an empty table.
		combined := strings.ToLower(res.stdout + res.stderr)
		if !strings.Contains(combined, "no active worktrees") &&
			!strings.Contains(combined, "id") {
			t.Errorf("wt list empty output unexpected:\nstdout:\n%s\nstderr:\n%s",
				res.stdout, res.stderr)
		}
	})

	t.Run("populated registry prints rows", func(t *testing.T) {
		e := newEnv(t)
		repo, _, _ := makeWorktreeFixture(t, e)
		res := e.run(t, repo, "worktree", "list")
		if res.err != nil {
			t.Fatalf("wt list: %v\nstderr:\n%s", res.err, res.stderr)
		}
		for _, want := range []string{"feat_a", "feat_b"} {
			if !strings.Contains(res.stdout, want) {
				t.Errorf("wt list missing %q in:\n%s", want, res.stdout)
			}
		}
	})

	t.Run("--json shape", func(t *testing.T) {
		e := newEnv(t)
		repo, _, _ := makeWorktreeFixture(t, e)
		res := e.run(t, repo, "worktree", "list", "--json")
		if res.err != nil {
			t.Fatalf("wt list --json: %v\nstderr:\n%s", res.err, res.stderr)
		}
		var rows []map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &rows); err != nil {
			t.Fatalf("decode wt list JSON: %v\nstdout:\n%s", err, res.stdout)
		}
		if len(rows) != 2 {
			t.Errorf("expected 2 rows, got %d: %v", len(rows), rows)
		}
	})

	t.Run("--columns selects and orders columns", func(t *testing.T) {
		e := newEnv(t)
		repo, _, _ := makeWorktreeFixture(t, e)
		res := e.run(t, repo, "worktree", "list", "--columns", "path,branch")
		if res.err != nil {
			t.Fatalf("wt list --columns path,branch: %v\nstderr:\n%s", res.err, res.stderr)
		}
		for line := range strings.SplitSeq(strings.TrimSpace(res.stdout), "\n") {
			if fields := strings.Count(line, "\t"); fields != 1 {
				t.Errorf("--columns path,branch row has %d tabs, want 1: %q", fields, line)
			}
		}
		if !strings.Contains(res.stdout, filepath.Join(".worktrees", "feat_a")+"\tfeature/a") {
			t.Errorf("--columns path,branch did not print the relative path then branch:\n%s", res.stdout)
		}
	})

	t.Run("--sort visited is accepted", func(t *testing.T) {
		e := newEnv(t)
		repo, _, _ := makeWorktreeFixture(t, e)
		res := e.run(t, repo, "worktree", "list", "--sort", "visited")
		if res.err != nil {
			t.Errorf("wt list --sort visited: %v\nstderr:\n%s", res.err, res.stderr)
		}
	})

	t.Run("--repo override scopes the listing", func(t *testing.T) {
		e := newEnv(t)
		repo, _, _ := makeWorktreeFixture(t, e)
		other := newGitRepo(t)
		res := e.run(t, other, "worktree", "list", "--repo", repo)
		if res.err != nil {
			t.Fatalf("wt list --repo: %v\nstderr:\n%s", res.err, res.stderr)
		}
		if !strings.Contains(res.stdout, "feat_a") {
			t.Errorf("--repo override should surface registered worktrees:\n%s", res.stdout)
		}
	})
}

// ── treeman wt show ──────────────────────────────────────────────

func TestWtShow(t *testing.T) {
	e := newEnv(t)
	repo, wtA, _ := makeWorktreeFixture(t, e)

	t.Run("by slug prints the identity card without history", func(t *testing.T) {
		res := e.run(t, repo, "worktree", "show", "feat_a")
		if res.err != nil {
			t.Fatalf("wt show: %v\nstderr:\n%s", res.err, res.stderr)
		}
		for _, want := range []string{"feature/a", "feat_a", wtA, "treeman db status"} {
			if !strings.Contains(res.stdout, want) {
				t.Errorf("wt show missing %q:\n%s", want, res.stdout)
			}
		}
		if strings.Contains(res.stdout, "fixture_event") {
			t.Errorf("wt show must not print event history:\n%s", res.stdout)
		}
	})

	t.Run("by branch", func(t *testing.T) {
		res := e.run(t, repo, "worktree", "show", "feature/b")
		if res.err != nil {
			t.Fatalf("wt show feature/b: %v\nstderr:\n%s", res.err, res.stderr)
		}
		if !strings.Contains(res.stdout, "feat_b") {
			t.Errorf("wt show by branch should resolve to slug:\n%s", res.stdout)
		}
	})

	t.Run("unknown name is not found", func(t *testing.T) {
		res := e.run(t, repo, "worktree", "show", "ghost")
		if code := exitCode(res.err); code != notFoundExit {
			t.Errorf("unknown worktree: exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, notFoundExit, res.stdout, res.stderr)
		}
		if !strings.Contains(res.stderr, `no worktree matches "ghost"`) {
			t.Errorf("unknown worktree must be named:\n%s", res.stderr)
		}
	})

	t.Run("--events and --hooks point at logs", func(t *testing.T) {
		for _, tc := range []struct{ flag, want string }{
			{"--events", "treeman logs -w"},
			{"--hooks", "treeman logs hooks"},
		} {
			res := e.run(t, repo, "worktree", "show", "feat_a", tc.flag, "1")
			if code := exitCode(res.err); code != clierr.KindUsage.ExitCode() {
				t.Errorf("wt show %s: exit = %d, want 2\nstderr:\n%s", tc.flag, code, res.stderr)
			}
			if !strings.Contains(res.stderr, tc.want) {
				t.Errorf("wt show %s: stderr does not name %q:\n%s", tc.flag, tc.want, res.stderr)
			}
		}
	})

	t.Run("get and env print single facts", func(t *testing.T) {
		res := e.run(t, repo, "worktree", "get", "path", "feat_a")
		if res.err != nil {
			t.Fatalf("worktree get path: %v\nstderr:\n%s", res.err, res.stderr)
		}
		if strings.TrimSpace(res.stdout) != wtA {
			t.Errorf("get path = %q, want %q", strings.TrimSpace(res.stdout), wtA)
		}
		res = e.run(t, repo, "worktree", "get", "store.app.name", "feature/a")
		if res.err != nil {
			t.Fatalf("worktree get store.app.name: %v\nstderr:\n%s", res.err, res.stderr)
		}
		if strings.TrimSpace(res.stdout) != "app_feat_a" {
			t.Errorf("get store.app.name = %q, want app_feat_a", strings.TrimSpace(res.stdout))
		}
		res = e.run(t, repo, "worktree", "get", "no-such-field", "feat_a")
		if code := exitCode(res.err); code != clierr.KindNotFound.ExitCode() {
			t.Errorf("get unknown field: exit = %d, want 4\nstderr:\n%s", code, res.stderr)
		}
		if !strings.Contains(res.stderr, "valid fields") {
			t.Errorf("get unknown field must list the valid fields:\n%s", res.stderr)
		}
		res = e.run(t, repo, "worktree", "get", "path", "ghost")
		if code := exitCode(res.err); code != clierr.KindNotFound.ExitCode() {
			t.Errorf("get unknown worktree: exit = %d, want 4\nstderr:\n%s", code, res.stderr)
		}
		res = e.run(t, repo, "worktree", "env", "feat_a")
		if res.err != nil {
			t.Fatalf("worktree env: %v\nstderr:\n%s", res.err, res.stderr)
		}
		for _, want := range []string{"TREEMAN_SLUG=feat_a", "TREEMAN_STORE_APP_NAME=app_feat_a"} {
			if !strings.Contains(res.stdout, want) {
				t.Errorf("env missing %q:\n%s", want, res.stdout)
			}
		}
	})
}

// ── treeman wt go / back / prev ──────────────────────────────────

func TestWtGoAndBack(t *testing.T) {
	e := newEnv(t)
	repo, wtA, _ := makeWorktreeFixture(t, e)

	t.Run("wt go by name prints path on stdout", func(t *testing.T) {
		res := e.run(t, repo, "worktree", "go", "feat_a")
		if res.err != nil {
			t.Fatalf("wt go: %v\nstderr:\n%s", res.err, res.stderr)
		}
		if strings.TrimSpace(res.stdout) != wtA {
			t.Errorf("wt go stdout = %q, want %q", strings.TrimSpace(res.stdout), wtA)
		}
	})

	t.Run("wt go unknown name errors", func(t *testing.T) {
		res := e.run(t, repo, "worktree", "go", "ghost")
		if res.err == nil {
			t.Errorf("expected error for unknown name, got stdout:\n%s", res.stdout)
		}
	})

	t.Run("wt back from worktree prints main repo path", func(t *testing.T) {
		res := e.run(t, wtA, "worktree", "back")
		if res.err != nil {
			t.Fatalf("wt back: %v\nstderr:\n%s", res.err, res.stderr)
		}
		// In a non-git linked-worktree (fixture path is just a dir
		// under the main repo), "back" resolves through repo-root
		// discovery → the main repo path.
		if !strings.Contains(strings.TrimSpace(res.stdout), repo) {
			t.Errorf("wt back stdout %q should contain repo root %q",
				strings.TrimSpace(res.stdout), repo)
		}
	})
}

func TestWtGoResolveByBranch(t *testing.T) {
	e := newEnv(t)
	repo, wtA, _ := makeWorktreeFixture(t, e)

	t.Run("by branch returns worktree path", func(t *testing.T) {
		res := e.run(t, repo, "worktree", "go", "feature/a")
		if res.err != nil {
			t.Fatalf("wt go: %v\nstderr:\n%s", res.err, res.stderr)
		}
		if strings.TrimSpace(res.stdout) != wtA {
			t.Errorf("wt go = %q, want %q", strings.TrimSpace(res.stdout), wtA)
		}
	})

	t.Run("unknown branch exits nonzero", func(t *testing.T) {
		res := e.run(t, repo, "worktree", "go", "no/such/branch")
		if res.err == nil {
			t.Errorf("expected nonzero exit, got stdout:\n%s", res.stdout)
		}
	})
}

func TestWtPrev(t *testing.T) {
	e := newEnv(t)
	repo, _, _ := makeWorktreeFixture(t, e)

	// With no prior visits there's no "previous" worktree; the command
	// should exit non-zero rather than print a blank path the shell
	// would `cd` into.
	res := e.run(t, repo, "worktree", "prev")
	if res.err == nil && strings.TrimSpace(res.stdout) != "" {
		t.Errorf("expected nonzero exit when no prev worktree, got stdout %q", res.stdout)
	}
}

// ── treeman wt register / unregister ─────────────────────────────

func TestWtRegisterUnregister(t *testing.T) {
	e := newEnv(t)
	repo := newGitRepo(t)
	writeConfig(t, repo, minimalConfig)
	wtPath := filepath.Join(repo, ".worktrees", "manual")
	if err := os.MkdirAll(wtPath, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("register adds a row to the registry", func(t *testing.T) {
		res := e.run(t, wtPath, "worktree", "register", "--branch", "manual-branch")
		if res.err != nil {
			t.Fatalf("wt register: %v\nstderr:\n%s", res.err, res.stderr)
		}
		// Confirm via wt list.
		res = e.run(t, repo, "worktree", "list", "--json")
		if res.err != nil {
			t.Fatalf("wt list: %v\nstderr:\n%s", res.err, res.stderr)
		}
		if !strings.Contains(res.stdout, "manual") {
			t.Errorf("registered worktree not in list:\n%s", res.stdout)
		}
	})

	t.Run("unregister marks deleted without touching filesystem", func(t *testing.T) {
		res := e.run(t, wtPath, "worktree", "unregister", "--json")
		if res.err != nil {
			t.Fatalf("wt unregister: %v\nstderr:\n%s", res.err, res.stderr)
		}
		// The --json surface echoes the resolved row: id + path.
		var out struct {
			WorktreeID int64  `json:"worktree_id"`
			Path       string `json:"path"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &out); err != nil {
			t.Fatalf("decode wt unregister --json: %v\nstdout:\n%s", err, res.stdout)
		}
		if out.WorktreeID == 0 {
			t.Errorf("wt unregister --json missing worktree_id:\n%s", res.stdout)
		}
		if out.Path != wtPath {
			t.Errorf("wt unregister --json path = %q, want %q", out.Path, wtPath)
		}
		if _, err := os.Stat(wtPath); err != nil {
			t.Errorf("wt unregister should leave fs alone, but path is gone: %v", err)
		}
		// Active list should no longer show it.
		res = e.run(t, repo, "worktree", "list", "--json")
		if strings.Contains(res.stdout, `"manual"`) {
			t.Errorf("expected unregistered worktree to drop from active list:\n%s", res.stdout)
		}
	})
}

// ── treeman wt logs (shorthand for `logs tail --worktree`) ──────

func TestWtLogsShorthand(t *testing.T) {
	e := newEnv(t)
	repo, _, _ := makeWorktreeFixture(t, e)
	res := e.run(t, repo, "worktree", "logs", "feat_a")
	if res.err != nil {
		t.Fatalf("wt logs: %v\nstderr:\n%s", res.err, res.stderr)
	}
	if !strings.Contains(res.stdout, "fixture_event") {
		t.Errorf("wt logs shorthand should surface seeded event:\n%s", res.stdout)
	}
}

// ── treeman wt wait (no daemon → timeout error fast) ────────────

func TestWtWait(t *testing.T) {
	e := newEnv(t)
	repo, _, _ := makeWorktreeFixture(t, e)
	// 1s timeout is plenty to confirm exit-nonzero behavior without
	// blocking the test suite. A missing finalize event = the wait
	// should NOT find one in the registry and should report so.
	res := e.run(t, repo, "worktree", "wait", "feat_a", "--timeout", "1s", "--quiet")
	wantExit(t, res, clierr.KindTimeout.ExitCode())
}

// TestColorFlag pins the --color global override on a pipe: never and
// auto emit no ANSI, always does not colour plain output either, and an
// invalid value is an error.
func TestColorFlag(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)

	res := e.run(t, repo, "--color=never", "wt", "list")
	if strings.Contains(res.stdout+res.stderr, "\x1b[") {
		t.Errorf("--color=never emitted ANSI codes:\n%q", res.stdout)
	}

	res = e.run(t, repo, "wt", "list")
	if strings.Contains(res.stdout+res.stderr, "\x1b[") {
		t.Errorf("auto on a pipe emitted ANSI codes:\n%q", res.stdout)
	}

	// Piped stdout is plain output, which is never coloured, even when
	// colour is forced.
	res = e.runColor(t, repo, "--color=always", "wt", "list")
	if strings.Contains(res.stdout+res.stderr, "\x1b[") {
		t.Errorf("--color=always coloured plain output:\n%q", res.stdout)
	}

	// NO_COLOR beats --color=always (ecosystem convention).
	res = e.run(t, repo, "--color=always", "wt", "list")
	if strings.Contains(res.stdout+res.stderr, "\x1b[") {
		t.Errorf("NO_COLOR=1 must suppress --color=always:\n%q", res.stdout)
	}

	res = e.run(t, repo, "--color=bogus", "wt", "list")
	if res.err == nil {
		t.Error("invalid --color value must error")
	}
}

// ── treeman wt delete dispatches to daemon ───────────────────────

func TestWtDeleteDispatch(t *testing.T) {
	// Engine teardown + git worktree removal are daemon-driven and
	// covered by the cli/ + engine-specific suites. Here we just
	// confirm the CLI surface accepts the command shape and emits the
	// "queued/teardown" status line — that's what the cd-substitution
	// shell shim depends on for the early-return contract.
	e := newEnv(t)
	repo, wtA, _ := makeWorktreeFixture(t, e)
	// --yes skips the dirty/unpushed confirm (the fixture dir isn't a
	// real git worktree, so the guard reads it as dirty); this test
	// pins the dispatch surface, not the confirm policy — that's
	// TestWtDeleteConfirmNonTTY.
	res := e.run(t, repo, "worktree", "delete", "--force", "--yes", "feat_a")
	combined := res.stdout + res.stderr
	if !strings.Contains(combined, "queued") && !strings.Contains(combined, "teardown") &&
		!strings.Contains(combined, "daemon") {
		t.Errorf("wt delete should mention queued/teardown/daemon status:\nstdout:\n%s\nstderr:\n%s",
			res.stdout, res.stderr)
	}
	// A clean worktree gets no confirmation, so the announcement line
	// naming the resolved target is the only pre-teardown output.
	if !strings.Contains(combined, "deleting "+wtA) {
		t.Errorf("wt delete should announce the resolved target %q:\nstdout:\n%s\nstderr:\n%s",
			wtA, res.stdout, res.stderr)
	}
}

// TestWtDeleteConfirmNonTTY pins the destructive-confirm refusal: a
// piped (non-TTY) `wt delete` of a DIRTY worktree must not auto-answer
// the destroy prompt — it exits with the usage code, names the worktree
// and the --yes that answers it, and leaves it registered (#197, #314);
// --yes is the scripting opt-in that proceeds.
func TestWtDeleteConfirmNonTTY(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	dirty := filepath.Join(repo, ".worktrees", "dirty")
	mustGit(t, repo, "worktree", "add", "-b", "dirty-branch", dirty, "HEAD")
	if err := os.WriteFile(filepath.Join(dirty, "uncommitted.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := e.run(t, dirty, "worktree", "register", "--branch", "dirty-branch")
	if res.err != nil {
		t.Fatalf("worktree register: %v\nstderr:\n%s", res.err, res.stderr)
	}

	res = e.run(t, repo, "worktree", "delete", "dirty")
	if code := exitCode(res.err); code != usageExit {
		t.Fatalf("refused delete: exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, usageExit, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stderr, dirty) {
		t.Errorf("refused delete must name the worktree it left intact:\nstderr:\n%s", res.stderr)
	}
	if !strings.Contains(res.stdout+res.stderr, "--yes") {
		t.Errorf("refused dirty delete should hint at --yes:\nstdout:\n%s\nstderr:\n%s", res.stdout, res.stderr)
	}
	res = e.run(t, repo, "worktree", "list", "--json")
	if !strings.Contains(res.stdout, `"dirty-branch"`) {
		t.Errorf("refused delete must leave the worktree registered:\n%s", res.stdout)
	}

	// --yes is the non-interactive opt-in that lets the teardown run.
	res = e.run(t, repo, "worktree", "delete", "--yes", "dirty")
	if res.err != nil {
		t.Fatalf("delete --yes: %v\nstderr:\n%s", res.err, res.stderr)
	}
}

// TestWtDeleteBatchConfirm pins the multi-target confirmation (#77):
// two dirty targets non-interactively refuse as a batch (one --yes
// hint, both worktrees intact, the usage exit code, both named); with
// --yes the teardown runs with zero prompts.
func TestWtDeleteBatchConfirm(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	makeDirty := func(name string) string {
		p := filepath.Join(repo, ".worktrees", name)
		mustGit(t, repo, "worktree", "add", "-b", name+"-branch", p, "HEAD")
		if err := os.WriteFile(filepath.Join(p, "uncommitted.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		res := e.run(t, p, "worktree", "register", "--branch", name+"-branch")
		if res.err != nil {
			t.Fatalf("register %s: %v\nstderr:\n%s", name, res.err, res.stderr)
		}
		return p
	}
	alpha := makeDirty("alpha")
	beta := makeDirty("beta")

	// Without --yes: the batch confirm refuses (non-TTY) after naming
	// BOTH targets with their reasons — and nothing is destroyed.
	res := e.run(t, repo, "worktree", "delete", alpha, beta)
	if code := exitCode(res.err); code != usageExit {
		t.Fatalf("refused batch delete: exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, usageExit, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stderr, "destroy 2 worktrees with unregenerable state?") {
		t.Errorf("refused batch delete must ask about both worktrees in one question:\nstderr:\n%s", res.stderr)
	}
	combined := res.stdout + res.stderr
	for _, want := range []string{"unregenerable state", "alpha", "beta", "uncommitted changes"} {
		if !strings.Contains(combined, want) {
			t.Errorf("batch confirm output missing %q:\nstdout:\n%s\nstderr:\n%s", want, res.stdout, res.stderr)
		}
	}
	if strings.Count(combined, "--yes") != 1 {
		t.Errorf(
			"batch refusal should hint --yes exactly once (one batch question, not one per target):\nstdout:\n%s\nstderr:\n%s",
			res.stdout,
			res.stderr,
		)
	}
	list := e.run(t, repo, "worktree", "list", "--json")
	if !strings.Contains(list.stdout, `"alpha-branch"`) || !strings.Contains(list.stdout, `"beta-branch"`) {
		t.Errorf("declined batch must leave both worktrees registered:\n%s", list.stdout)
	}

	// With --yes: zero prompts, both torn down; the picked-set summary
	// (picker path only) is absent for named args, but the batch block
	// must not appear either.
	res = e.run(t, repo, "worktree", "delete", "--yes", alpha, beta)
	if res.err != nil {
		t.Fatalf("batch delete --yes: %v\nstderr:\n%s", res.err, res.stderr)
	}
	// Teardown dispatches to the daemon and returns immediately —
	// poll until both rows leave the registry.
	deadline := time.Now().Add(15 * time.Second)
	for {
		list = e.run(t, repo, "worktree", "list", "--json")
		if !strings.Contains(list.stdout, `"alpha-branch"`) && !strings.Contains(list.stdout, `"beta-branch"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("batch --yes must delete both worktrees; still registered:\n%s", list.stdout)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// TestWtDeleteBatchRelativeTargets pins #197 and #314 for a batch of
// sibling worktrees named by cwd-relative `../` paths: without a
// terminal a batch with one risky target is refused as a whole (usage
// exit, the risky worktree named, nothing deleted, the clean one
// included, so a script never gets a partial delete it did not ask
// for); with --yes both are torn down.
func TestWtDeleteBatchRelativeTargets(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	addSibling := func(name string) string {
		p := filepath.Join(filepath.Dir(repo), name)
		mustGit(t, repo, "worktree", "add", "-b", name+"-branch", p, "HEAD")
		res := e.run(t, p, "worktree", "register", "--branch", name+"-branch")
		if res.err != nil {
			t.Fatalf("register %s: %v\nstderr:\n%s", name, res.err, res.stderr)
		}
		return p
	}
	clean := addSibling("clean")
	risky := addSibling("risky")
	if err := os.WriteFile(filepath.Join(risky, "uncommitted.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := e.run(t, repo, "worktree", "delete", "../clean", "../risky")
	if code := exitCode(res.err); code != usageExit {
		t.Fatalf("refused batch: exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, usageExit, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stderr, risky+" (risky-branch) — uncommitted changes") {
		t.Errorf("the refusal must name the risky worktree %s:\nstderr:\n%s", risky, res.stderr)
	}
	if strings.Contains(res.stdout+res.stderr, "deleting ") {
		t.Errorf("a refused batch must delete nothing:\nstdout:\n%s\nstderr:\n%s", res.stdout, res.stderr)
	}
	list := e.run(t, repo, "worktree", "list", "--json")
	if !strings.Contains(list.stdout, `"clean-branch"`) || !strings.Contains(list.stdout, `"risky-branch"`) {
		t.Fatalf("a refused batch must leave both worktrees registered:\n%s", list.stdout)
	}

	res = e.run(t, repo, "--yes", "worktree", "delete", "../clean", "../risky")
	if res.err != nil {
		t.Fatalf("batch delete --yes: %v\nstderr:\n%s", res.err, res.stderr)
	}
	for _, p := range []string{clean, risky} {
		if !strings.Contains(res.stdout+res.stderr, "deleting "+p) {
			t.Errorf("--yes must delete %s:\nstdout:\n%s\nstderr:\n%s", p, res.stdout, res.stderr)
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		list = e.run(t, repo, "worktree", "list", "--json")
		if !strings.Contains(list.stdout, `"clean-branch"`) && !strings.Contains(list.stdout, `"risky-branch"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("both targets must be torn down; still registered:\n%s", list.stdout)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// TestWtDeleteBatchRemovesStaleTarget pins #201: a non-interactive
// multi-target `delete --force` whose batch includes a registered
// worktree with its directory already removed treats that stale target
// as clean instead of failing the whole batch on its git probe. Both
// targets are torn down and the run exits 0.
func TestWtDeleteBatchRemovesStaleTarget(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	addSibling := func(name string) string {
		p := filepath.Join(filepath.Dir(repo), name)
		mustGit(t, repo, "worktree", "add", "-b", name+"-branch", p, "HEAD")
		res := e.run(t, p, "worktree", "register", "--branch", name+"-branch")
		if res.err != nil {
			t.Fatalf("register %s: %v\nstderr:\n%s", name, res.err, res.stderr)
		}
		return p
	}
	clean := addSibling("clean")
	stale := addSibling("stale")
	if err := os.RemoveAll(stale); err != nil {
		t.Fatal(err)
	}

	res := e.run(t, repo, "worktree", "delete", "--force", "stale-branch", "clean-branch")
	if res.err != nil {
		t.Fatalf("batch delete with a stale target must succeed: %v\nstdout:\n%s\nstderr:\n%s", res.err, res.stdout, res.stderr)
	}
	for _, p := range []string{stale, clean} {
		if !strings.Contains(res.stderr, "deleting "+p) {
			t.Errorf("target %s must be deleted:\nstdout:\n%s\nstderr:\n%s", p, res.stdout, res.stderr)
		}
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		list := e.run(t, repo, "worktree", "list", "--json")
		if !strings.Contains(list.stdout, `"clean-branch"`) && !strings.Contains(list.stdout, `"stale-branch"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("both targets must be torn down; still registered:\n%s", list.stdout)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// TestWtSwitchAlwaysLandsInWorktree pins the zsh `gwt` contract that
// #91 broke (#117): `worktree switch` lands in the branch's worktree —
// the existing one, else a new linked worktree — and never checks out
// in the main checkout. `go --checkout` (the gcb policy) still agrees
// with it when the branch already has a worktree.
func TestWtSwitchAlwaysLandsInWorktree(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	t.Cleanup(func() { stopDaemon(t, e) })
	writeConfig(t, repo, "worktrees:\n  root: .worktrees\n")
	wtA := filepath.Join(repo, ".worktrees", "feat_a")
	mustGit(t, repo, "worktree", "add", "-b", "feature/a", wtA, "HEAD")
	res := e.run(t, wtA, "worktree", "register", "--branch", "feature/a")
	if res.err != nil {
		t.Fatalf("register: %v\nstderr:\n%s", res.err, res.stderr)
	}

	t.Run("existing worktree: switch and go --checkout print its path", func(t *testing.T) {
		viaSwitch := e.run(t, repo, "worktree", "switch", "feature/a")
		viaGo := e.run(t, repo, "worktree", "go", "--checkout", "feature/a")
		if viaSwitch.err != nil {
			t.Fatalf("switch: %v\nstderr:\n%s", viaSwitch.err, viaSwitch.stderr)
		}
		if viaGo.err != nil {
			t.Fatalf("go --checkout: %v\nstderr:\n%s", viaGo.err, viaGo.stderr)
		}
		if got := strings.TrimSpace(viaSwitch.stdout); got != wtA {
			t.Errorf("switch stdout = %q, want %q", got, wtA)
		}
		if strings.TrimSpace(viaSwitch.stdout) != strings.TrimSpace(viaGo.stdout) {
			t.Errorf("switch and go --checkout diverge:\nswitch: %q\ngo:     %q", viaSwitch.stdout, viaGo.stdout)
		}
	})

	t.Run("local branch without worktree gets a linked worktree", func(t *testing.T) {
		mustGit(t, repo, "branch", "feature/b")
		res := e.run(t, repo, "worktree", "switch", "feature/b")
		if res.err != nil {
			t.Fatalf("switch: %v\nstderr:\n%s", res.err, res.stderr)
		}
		dest := strings.TrimSpace(res.stdout)
		if dest == repo || dest == "" {
			t.Fatalf("switch stdout = %q — must be a linked worktree, not the main checkout", dest)
		}
		if b := strings.TrimSpace(gitOut(t, repo, "branch", "--show-current")); b != "main" {
			t.Errorf("main checkout moved to %q — switch must never check out in main", b)
		}
		if b := strings.TrimSpace(gitOut(t, dest, "branch", "--show-current")); b != "feature/b" {
			t.Errorf("worktree %s is on %q, want feature/b", dest, b)
		}
	})

	t.Run("help lists switch with its own policy", func(t *testing.T) {
		res := e.run(t, repo, "worktree", "--help")
		if res.err != nil {
			t.Fatalf("worktree --help: %v\nstderr:\n%s", res.err, res.stderr)
		}
		out := res.stdout + res.stderr
		if !strings.Contains(out, "never checks out in the main repo") {
			t.Errorf("switch entry missing from help:\n%s", out)
		}
		if !strings.Contains(out, "worktree go") {
			t.Errorf("go entry missing from help:\n%s", out)
		}
	})
}

// ── treeman wt alias ──────────────────────────────────────────

func TestWtAlias(t *testing.T) {
	t.Run("alias routes identically to the full spelling", func(t *testing.T) {
		repo := newGitRepo(t)
		e := newEnv(t)
		viaAlias := e.run(t, repo, "wt", "list")
		viaFull := e.run(t, repo, "worktree", "list")
		if viaAlias.err != nil {
			t.Fatalf("wt list: %v\nstderr:\n%s", viaAlias.err, viaAlias.stderr)
		}
		if viaAlias.stdout != viaFull.stdout {
			t.Errorf("wt list output diverges from worktree list:\nalias:\n%s\nfull:\n%s",
				viaAlias.stdout, viaFull.stdout)
		}
	})

	t.Run("bare wt shows the worktree help", func(t *testing.T) {
		e := newEnv(t)
		res := e.run(t, e.home, "wt")
		if res.err != nil {
			t.Fatalf("bare wt: %v\nstderr:\n%s", res.err, res.stderr)
		}
		combined := res.stdout + res.stderr
		for _, want := range []string{"worktree lifecycle", "worktree [command"} {
			if !strings.Contains(combined, want) {
				t.Errorf("bare wt help missing %q:\n%s", want, combined)
			}
		}
	})

	t.Run("typo near the alias suggests wt", func(t *testing.T) {
		e := newEnv(t)
		res := e.run(t, e.home, "wtt", "list")
		if res.err == nil {
			t.Errorf("expected wtt to fail as an unknown command")
		}
		if !strings.Contains(res.stdout+res.stderr, "wt") {
			t.Errorf("wtt should suggest wt:\nstdout:\n%s\nstderr:\n%s", res.stdout, res.stderr)
		}
	})
}

// TestWtCreateWaitSurfacesFailure pins #117: a create whose plan
// fails instantly (here: a .treeman.yaml that does not parse) must exit
// non-zero with the cause under --wait, not hang waiting for a
// terminal event the subscription missed — and must not have dispatched
// the create twice.
func TestWtCreateWaitSurfacesFailure(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	t.Cleanup(func() { stopDaemon(t, e) })
	writeConfig(t, repo, "connections:\n  mysql: {host: 127.0.0.1, port: not-a-port}\n")

	done := make(chan cliResult, 1)
	go func() { done <- e.run(t, repo, "worktree", "create", "feature/x", "--wait") }()
	select {
	case res := <-done:
		if res.err == nil {
			t.Fatalf("create --wait succeeded on a broken config\nstdout:\n%s", res.stdout)
		}
		if !strings.Contains(res.stderr, "connections.mysql") {
			t.Errorf("stderr lacks the config error:\n%s", res.stderr)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("create --wait hung on a failing plan")
	}
	if out := gitOut(t, repo, "worktree", "list", "--porcelain"); strings.Contains(out, "feature/x") {
		t.Errorf("worktree created despite the failed plan:\n%s", out)
	}
}

// TestSwitchSurfacesSetupFailure pins issue #129: a create whose setup
// hook fails must not look like a success. `switch --wait` blocks
// until setup ends and exits non-zero naming the hook, without handing
// the cd shim a path; a later plain switch into that worktree warns on
// stderr; and a create with --wait only reports ready once its hooks ran.
func TestSwitchSurfacesSetupFailure(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	t.Cleanup(func() { stopDaemon(t, e) })
	gate := filepath.Join(repo, "setup-ok")
	writeConfig(t, repo, `worktrees:
  root: .worktrees
  setup: on-create
hooks:
  create-before-engines:
    - run: "test -e `+gate+` || { echo setup-broke >&2; exit 3; }"
    - run: "touch setup-ran"
`)

	failed := e.run(t, repo, "worktree", "switch", "feature/x", "--wait")
	if failed.err == nil {
		t.Fatalf("switch --wait with a failing hook exited 0\nstdout:\n%s\nstderr:\n%s", failed.stdout, failed.stderr)
	}
	if !strings.Contains(failed.stderr, "create-before-engines") {
		t.Errorf("failure does not name the hook:\n%s", failed.stderr)
	}
	if strings.TrimSpace(failed.stdout) != "" {
		t.Errorf("failed switch --wait printed a path for the cd shim: %q", failed.stdout)
	}
	wtX := filepath.Join(repo, ".worktrees", "feature", "x")
	if _, err := os.Stat(wtX); err != nil {
		t.Fatalf("checkout of the failed create is gone: %v", err)
	}

	again := e.run(t, repo, "worktree", "switch", "feature/x")
	if again.err != nil {
		t.Fatalf("switch into the existing worktree: %v\nstderr:\n%s", again.err, again.stderr)
	}
	if got := strings.TrimSpace(again.stdout); got != wtX {
		t.Errorf("switch stdout = %q, want %q", got, wtX)
	}
	if !strings.Contains(again.stderr, "last setup of") || !strings.Contains(again.stderr, "create-before-engines") {
		t.Errorf("switch into a failed worktree did not warn:\n%s", again.stderr)
	}

	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ok := e.run(t, repo, "worktree", "create", "feature/y", "--wait")
	if ok.err != nil {
		t.Fatalf("create --wait: %v\nstderr:\n%s", ok.err, ok.stderr)
	}
	if _, err := os.Stat(filepath.Join(repo, ".worktrees", "feature", "y", "setup-ran")); err != nil {
		t.Errorf("create --wait returned before its setup hooks ran: %v", err)
	}
}
