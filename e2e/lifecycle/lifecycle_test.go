//go:build e2e

// Package lifecycle_e2e tests the full worktree create/delete pipeline
// through internal/daemon:
//
//	FinalizeWorktree → create-before-engines → engine prepare →
//	  create-after-engines
//	TeardownWorktree → delete-before-engines → checkout removal →
//	  background engine drop → delete-after-engines
//
// Hooks write touchstone files we can stat to confirm each phase
// actually fired in the documented order.
package lifecycle_e2e

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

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

stores:
  mysql:
    engine: mysql
    name: tm_lc_{slug}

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
	if held := state.WaitEngineCleanupsDrained(ctx); len(held) != 0 {
		t.Fatalf("engine cleanup did not finish: %v", held)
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

// dormantStores is the stores block of the dormant fixtures that need
// no data of their own.
const dormantStores = `
stores:
  mysql:
    engine: mysql
    name: tm_dormant_{slug}
`

// newDormantFixture registers a linked worktree of a fresh repo whose
// config points at the suite's MySQL and adds extraYAML, which names
// the stores.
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
	f := newDormantFixture(t, dormantStores+`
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
	f := newDormantFixture(t, dormantStores+`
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
		EventTypes: []string{store.EvtDBTeardownQueued, store.EvtHooksStart, store.EvtDBTeardownProgress, store.EvtDBDrop},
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

// TestRecreatedBranchResumesItsDataAfterTheBackgroundEngineCleanup
// deletes a set-up worktree with a branch_scoped store and re-creates
// the same branch at the same path while the engine cleanup runs: the
// delete frees the path before any drop, the new worktree's prepare
// starts only after the cleanup's last drop, and it resumes the data the
// cleanup captured.
func TestRecreatedBranchResumesItsDataAfterTheBackgroundEngineCleanup(t *testing.T) {
	f := newDormantFixture(t, `
stores:
  mysql:
    engine: mysql
    name: tm_recreate_{slug}
    per: branch
`)
	t.Cleanup(func() {
		_ = daemon.TeardownWorktree(f.ctx, f.state, f.repoRoot, f.wtPath, true, f.env)
		f.state.WaitEngineCleanupsDrained(f.ctx)
	})
	if err := daemon.SetUpWorktree(f.ctx, f.state, f.repoRoot, f.wtPath, f.env, false); err != nil {
		t.Fatalf("set up: %v", err)
	}
	db := openMySQL(t)
	active := onlyDatabase(t, db, "tm_recreate_")
	for _, q := range []string{
		"CREATE TABLE `" + active + "`.items (v VARCHAR(32))",
		"INSERT INTO `" + active + "`.items VALUES ('preserved')",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	if err := daemon.TeardownWorktree(f.ctx, f.state, f.repoRoot, f.wtPath, false, f.env); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(f.wtPath); !os.IsNotExist(err) {
		t.Fatalf("the delete must free the path before the engine cleanup, stat err = %v", err)
	}
	deleteEnd := lastEvent(t, f, store.EvtWorktreeDeleteEnd)
	waitForEventAfter(t, f, store.EvtDBTeardownProgress, deleteEnd)

	f.git(f.repoRoot, "worktree", "add", "-q", f.wtPath, "feat")
	if err := os.WriteFile(filepath.Join(f.wtPath, ".env"), []byte("MYSQL_E2E_PW=rootpw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.EnsureWorktree(f.ctx, f.repoID, f.wtPath, "feat", "feat"); err != nil {
		t.Fatal(err)
	}
	if err := daemon.SetUpWorktree(f.ctx, f.state, f.repoRoot, f.wtPath, f.env, false); err != nil {
		t.Fatalf("set up the re-created worktree: %v", err)
	}

	f.st.FlushEvents(f.ctx)
	evs, err := f.st.QueryEvents(f.ctx, store.EventFilter{
		WorktreeID: f.wtID, EventTypes: []string{store.EvtDBDrop, store.EvtPrepareStart}, OldestFirst: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var lastDrop, firstPrepare int64
	for _, e := range evs {
		if e.ID < deleteEnd {
			continue
		}
		switch {
		case e.EventType == store.EvtDBDrop:
			lastDrop = e.ID
		case firstPrepare == 0:
			firstPrepare = e.ID
		}
	}
	if lastDrop == 0 || firstPrepare == 0 || firstPrepare < lastDrop {
		t.Fatalf("the re-created worktree's prepare (#%d) must start after the cleanup's last db:drop (#%d): %+v",
			firstPrepare, lastDrop, evs)
	}
	var v string
	if err := db.QueryRow("SELECT v FROM `" + active + "`.items").Scan(&v); err != nil || v != "preserved" {
		t.Fatalf("the re-created branch must resume the captured data, got %q (err %v)", v, err)
	}
}

func openMySQL(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", "root:rootpw@tcp(127.0.0.1:13316)/")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func onlyDatabase(t *testing.T, db *sql.DB, prefix string) string {
	t.Helper()
	rows, err := db.Query("SHOW DATABASES LIKE '" + prefix + "%'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	if len(names) != 1 {
		t.Fatalf("databases with prefix %s = %v, want exactly one", prefix, names)
	}
	return names[0]
}

func lastEvent(t *testing.T, f dormantFixture, eventType string) int64 {
	t.Helper()
	id := newestEvent(t, f, eventType)
	if id == 0 {
		t.Fatalf("no %s for worktree #%d", eventType, f.wtID)
	}
	return id
}

func newestEvent(t *testing.T, f dormantFixture, eventType string) int64 {
	t.Helper()
	f.st.FlushEvents(f.ctx)
	evs, err := f.st.QueryEvents(f.ctx, store.EventFilter{WorktreeID: f.wtID, EventTypes: []string{eventType}, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) == 0 {
		return 0
	}
	return evs[0].ID
}

func waitForEventAfter(t *testing.T, f dormantFixture, eventType string, after int64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for newestEvent(t, f, eventType) <= after {
		if time.Now().After(deadline) {
			t.Fatalf("no %s after event #%d", eventType, after)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
