//go:build e2e

// Package lifecycle_e2e tests the full worktree create/delete pipeline
// through internal/daemon:
//
//	FinalizeWorktree → create-before-engines → engine prepare →
//	  create-after-engines
//	TeardownWorktree → delete-before-engines → engine drop →
//	  delete-after-engines
//
// Hooks write touchstone files we can stat to confirm each phase
// actually fired in the documented order.
package lifecycle_e2e

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/e2e/harness"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/daemon"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/store"
)

func TestLifecycleHooksFireInOrder(t *testing.T) {
	harness.SkipIfNoDocker(t)
	composeDir := harness.MustAbs(".")
	t.Cleanup(harness.ComposeUp(t, composeDir))

	harness.WaitForReady(t, "mysql:13316", 60*time.Second, func() error {
		c, err := net.DialTimeout("tcp", "127.0.0.1:13316", 1*time.Second)
		if err != nil {
			return err
		}
		_ = c.Close()
		return nil
	})

	// repo and worktree are the same dir for this test (simulates a
	// single-worktree project).
	repoRoot := t.TempDir()
	touchstones := filepath.Join(repoRoot, "touchstones")
	if err := os.MkdirAll(touchstones, 0o755); err != nil {
		t.Fatal(err)
	}

	// .env exposes the DB password to the credential resolver
	// (process env is intentionally NOT consulted by `password_env`).
	if err := os.WriteFile(filepath.Join(repoRoot, ".env"),
		[]byte("MYSQL_E2E_PW=rootpw\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	yaml := fmt.Sprintf(`
worktrees:
  root: .worktrees

env_sources:
  - .env

connections:
  mysql:
    host: 127.0.0.1
    port: 13316
    user: root
    password: $MYSQL_E2E_PW

databases:
  - engine: mysql
    name_template: tm_lc_{slug}

hooks:
  create-before-engines:
    - run: "touch %s/01_before_engines"
  create-after-engines:
    - run: "touch %s/02_after_engines"
  delete-before-engines:
    - run: "touch %s/03_before_delete"
  delete-after-engines:
    - run: "touch %s/04_after_delete"
`, touchstones, touchstones, touchstones, touchstones)
	if err := os.WriteFile(filepath.Join(repoRoot, ".treeman.yaml"),
		[]byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}

	// Init a fake .git so detectBranch() picks something deterministic.
	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, ".git/HEAD"),
		[]byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MYSQL_E2E_PW", "rootpw")

	// Stand up a real daemon State.
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "tm.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	state := daemon.NewState(ctx, st, config.DefaultLifecycleSlots)

	// ── FinalizeWorktree → setup + prepare + post-setup hooks ──
	env := map[string]string{
		"PATH":         os.Getenv("PATH"),
		"MYSQL_E2E_PW": "rootpw",
	}
	if err := daemon.FinalizeWorktree(ctx, state, repoRoot, repoRoot, env, false); err != nil {
		t.Fatalf("FinalizeWorktree: %v", err)
	}

	// Hooks run async (safeGo); wait briefly for the touchstones.
	waitFor(t, filepath.Join(touchstones, "01_before_engines"), 10*time.Second)
	waitFor(t, filepath.Join(touchstones, "02_after_engines"), 10*time.Second)

	// before_engines must beat after_engines in mtime (sequenced
	// around the prepare step, not parallel).
	beforeStat, err := os.Stat(filepath.Join(touchstones, "01_before_engines"))
	if err != nil {
		t.Fatal(err)
	}
	afterStat, err := os.Stat(filepath.Join(touchstones, "02_after_engines"))
	if err != nil {
		t.Fatal(err)
	}
	if !beforeStat.ModTime().Before(afterStat.ModTime()) &&
		!beforeStat.ModTime().Equal(afterStat.ModTime()) {
		t.Errorf("before_engines mtime (%s) is AFTER after_engines (%s) — order broken",
			beforeStat.ModTime(), afterStat.ModTime())
	}

	// ── TeardownWorktree → delete hooks + DB drop ──
	if err := daemon.TeardownWorktree(ctx, state, repoRoot, repoRoot, true, env); err != nil {
		// TeardownWorktree may try to `git worktree remove` the path
		// which won't work for our fake .git layout — that's fine, we
		// only care that the delete hooks fired.
		if !strings.Contains(err.Error(), "worktree remove") &&
			!strings.Contains(err.Error(), "git") {
			t.Fatalf("TeardownWorktree: %v", err)
		}
	}
	waitFor(t, filepath.Join(touchstones, "03_before_delete"), 10*time.Second)
	waitFor(t, filepath.Join(touchstones, "04_after_delete"), 10*time.Second)
}

type dormantFixture struct {
	ctx              context.Context
	st               *store.Store
	state            *daemon.State
	repoRoot, wtPath string
	repoID, wtID     int64
	env              map[string]string
	git              func(dir string, args ...string)
}

// newDormantFixture registers a linked worktree of a fresh repo whose
// config points at the suite's MySQL and adds extraYAML.
func newDormantFixture(t *testing.T, extraYAML string) dormantFixture {
	t.Helper()
	harness.SkipIfNoDocker(t)
	composeDir := harness.MustAbs(".")
	t.Cleanup(harness.ComposeUp(t, composeDir))
	harness.WaitForReady(t, "mysql:13316", 60*time.Second, func() error {
		c, err := net.DialTimeout("tcp", "127.0.0.1:13316", 1*time.Second)
		if err != nil {
			return err
		}
		_ = c.Close()
		return nil
	})

	repoRoot := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("", "init", "-q", "-b", "main", repoRoot)
	if err := os.WriteFile(filepath.Join(repoRoot, ".env"), []byte("MYSQL_E2E_PW=rootpw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	yaml := `
auto_fetch:
  enabled: false
env_sources:
  - .env
connections:
  mysql:
    host: 127.0.0.1
    port: 13316
    user: root
    password: $MYSQL_E2E_PW
databases:
  - engine: mysql
    name_template: tm_dormant_{slug}
` + extraYAML
	if err := os.WriteFile(filepath.Join(repoRoot, ".treeman.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	git(repoRoot, "commit", "-q", "--allow-empty", "-m", "init")
	wtPath := filepath.Join(repoRoot, ".worktrees", "feat")
	git(repoRoot, "worktree", "add", "-q", "-b", "feat", wtPath)
	if err := os.WriteFile(filepath.Join(wtPath, ".env"), []byte("MYSQL_E2E_PW=rootpw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MYSQL_E2E_PW", "rootpw")

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	daemonState := daemon.NewState(ctx, st, config.DefaultLifecycleSlots)
	repoID, err := st.EnsureRepo(ctx, repoRoot, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, wtPath, "feat", "feat")
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"PATH": os.Getenv("PATH"), "MYSQL_E2E_PW": "rootpw"}
	return dormantFixture{
		ctx: ctx, st: st, state: daemonState, repoRoot: repoRoot, wtPath: wtPath,
		repoID: repoID, wtID: wtID, env: env, git: git,
	}
}

// TestDormantWorktreeIsSetUpOnFirstUse drives a linked worktree through
// the dormant lifecycle against a real engine: the create tail leaves it
// dormant (no hooks, no database), the setup `worktree go` dispatches
// makes it ready, and a later branch switch runs the full pipeline
// again because the worktree is now set up.
func TestDormantWorktreeIsSetUpOnFirstUse(t *testing.T) {
	f := newDormantFixture(t, `
hooks:
  create-before-engines:
    - run: "echo before >> setup-ran"
`)
	ctx, st, daemonState, repoRoot, wtPath, wtID, env := f.ctx, f.st, f.state, f.repoRoot, f.wtPath, f.wtID, f.env
	git := f.git
	assertState := func(want string) {
		t.Helper()
		st.FlushEvents(ctx)
		last, err := st.LatestWorktreeStateEvent(ctx, wtID)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := store.DeriveWorktreeState(last); got != want {
			t.Fatalf("state = %q (%s: %s), want %q", got, last.EventType, last.Message, want)
		}
	}
	setupRuns := func() int {
		t.Helper()
		runs, err := st.QueryHookRuns(ctx, wtID, 0)
		if err != nil {
			t.Fatal(err)
		}
		return len(slices.DeleteFunc(runs, func(r store.HookRun) bool { return r.Phase != hooks.CreateBeforeEngines.String() }))
	}
	t.Cleanup(func() { _ = daemon.TeardownWorktree(ctx, daemonState, repoRoot, wtPath, true, env) })

	if err := daemon.FinalizeWorktree(ctx, daemonState, repoRoot, wtPath, env, false); err != nil {
		t.Fatalf("create tail: %v", err)
	}
	assertState(store.StateDormant)
	if n := setupRuns(); n != 0 {
		t.Fatalf("the create tail of a dormant worktree ran %d setup hook(s)", n)
	}

	if err := daemon.SetUpWorktree(ctx, daemonState, repoRoot, wtPath, env, false); err != nil {
		t.Fatalf("setup on first use: %v", err)
	}
	assertState(store.StateReady)
	if n := setupRuns(); n != 1 {
		t.Fatalf("first use ran %d setup hook(s), want 1", n)
	}

	git(wtPath, "switch", "-q", "-c", "feat-2")
	if err := daemon.FinalizeWorktreeForHead(ctx, daemonState, repoRoot, wtPath, env); err != nil {
		t.Fatalf("branch switch: %v", err)
	}
	assertState(store.StateReady)
	if n := setupRuns(); n != 2 {
		t.Fatalf("a branch switch of a set-up worktree ran %d setup hook(s) in all, want the full pipeline again (2)", n)
	}
}

func waitFor(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("touchstone never appeared: %s", path)
}

// TestDormantWorktreeDeleteIsACheckoutRemoval deletes a worktree that
// was never set up: no delete hook runs, no engine is touched, the
// delete finishes well under a second and the same path can be
// re-created at once.
func TestDormantWorktreeDeleteIsACheckoutRemoval(t *testing.T) {
	f := newDormantFixture(t, `
hooks:
  delete-before-engines:
    - run: "touch ../../delete-hook-ran"
  delete-after-engines:
    - run: "touch ../../delete-hook-ran"
`)
	if err := daemon.FinalizeWorktree(f.ctx, f.state, f.repoRoot, f.wtPath, f.env, false); err != nil {
		t.Fatalf("create tail: %v", err)
	}

	started := time.Now()
	if err := daemon.TeardownWorktree(f.ctx, f.state, f.repoRoot, f.wtPath, false, f.env); err != nil {
		t.Fatalf("delete of a dormant worktree: %v", err)
	}
	if took := time.Since(started); took >= time.Second {
		t.Fatalf("delete of a dormant worktree took %s, want well under a second", took)
	}

	if _, err := os.Stat(filepath.Join(f.repoRoot, "delete-hook-ran")); !os.IsNotExist(err) {
		t.Fatalf("a dormant worktree's delete must run no delete hook, marker stat err = %v", err)
	}
	f.st.FlushEvents(f.ctx)
	evs, err := f.st.QueryEvents(f.ctx, store.EventFilter{
		WorktreeID: f.wtID,
		EventTypes: []string{store.EvtWorktreeDeleteQueued, store.EvtHooksStart, store.EvtDBTeardownProgress, store.EvtDBDrop},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("a dormant worktree's delete must take no slot, run no hook and touch no engine, got %+v", evs)
	}
	pending, err := f.st.ListPendingTeardowns(f.ctx, f.repoID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("a dormant worktree's delete must leave no engine cleanup pending, got %+v", pending)
	}

	f.git(f.repoRoot, "worktree", "add", "-q", f.wtPath, "feat")
	if _, err := f.st.EnsureWorktree(f.ctx, f.repoID, f.wtPath, "feat", "feat"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.TeardownWorktree(f.ctx, f.state, f.repoRoot, f.wtPath, true, f.env) })
	if err := daemon.FinalizeWorktree(f.ctx, f.state, f.repoRoot, f.wtPath, f.env, false); err != nil {
		t.Fatalf("re-create on the freed path: %v", err)
	}
}
