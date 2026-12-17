package daemon

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

// engineCleanupFixture is a set-up worktree whose config has one
// Elasticsearch store served by a test server that holds every drop
// until release is closed, and a delete-after-engines hook that appends
// its cwd to hookLog.
type engineCleanupFixture struct {
	st                 *State
	repo, wt, hookLog  string
	repoID, wtID       int64
	entered            chan struct{}
	drops              *atomic.Int32
	releaseDropsAtOnce func()
}

func newEngineCleanupFixture(t *testing.T) engineCleanupFixture {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	var drops atomic.Int32
	server := httptest.NewServer(blockedOrphanDropHandler(entered, release, &drops))
	t.Cleanup(server.Close)
	hookLog := filepath.Join(t.TempDir(), "after-engines.log")
	cfg := fmt.Sprintf(`auto_fetch:
  enabled: false
connections:
  elasticsearch:
    url: %s
stores:
  search:
    engine: elasticsearch
    name: '{slug}_'
hooks:
  delete-after-engines:
    - run: 'pwd >> %s'
`, server.URL, hookLog)
	st, repo, wt := newUnregisteredWorktreeWithConfig(t, cfg)
	wtID := registerSetUpWorktree(t, st, repo, wt)
	repoID, err := st.Store.LookupRepoID(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	f := engineCleanupFixture{
		st: st, repo: repo, wt: wt, hookLog: hookLog, repoID: repoID, wtID: wtID,
		entered: entered, drops: &drops,
	}
	var released atomic.Bool
	f.releaseDropsAtOnce = func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	}
	t.Cleanup(f.releaseDropsAtOnce)
	return f
}

func (f engineCleanupFixture) teardown(t *testing.T) {
	t.Helper()
	if err := TeardownWorktree(t.Context(), f.st, f.repo, f.wt, false, nil); err != nil {
		t.Fatalf("teardown of a set-up worktree: %v", err)
	}
}

func (f engineCleanupFixture) drain(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if held := f.st.WaitEngineCleanupsDrained(ctx); len(held) != 0 {
		t.Fatalf("engine cleanups did not finish: %v", held)
	}
}

func (f engineCleanupFixture) hookRuns(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(f.hookLog)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

func (f engineCleanupFixture) assertPending(t *testing.T, want bool) {
	t.Helper()
	pending, err := f.st.Store.TeardownPending(t.Context(), f.wtID)
	if err != nil {
		t.Fatal(err)
	}
	if pending != want {
		t.Fatalf("engine cleanup pending = %v, want %v", pending, want)
	}
}

func holdLifecycleSlots(t *testing.T, st *State) (release func()) {
	t.Helper()
	releases := make([]func(), 0, st.lifecycleSlots.capacity())
	for range st.lifecycleSlots.capacity() {
		r, err := st.lifecycleSlots.acquire(t.Context(), func() { t.Fatal("a free lifecycle slot must not queue") })
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, r)
	}
	release = func() {
		for _, r := range releases {
			r()
		}
	}
	t.Cleanup(release)
	return release
}

func TestSetUpTeardownFreesTheCheckoutBeforeItsEngineCleanup(t *testing.T) {
	f := newEngineCleanupFixture(t)

	f.teardown(t)

	if _, err := os.Stat(f.wt); !os.IsNotExist(err) {
		t.Fatalf("the checkout must be gone when the delete returns, stat err = %v", err)
	}
	ends := lifecycleEvents(t, f.st, f.wtID, store.EvtWorktreeDeleteEnd)
	if len(ends) != 1 {
		t.Fatalf("the delete must end once the checkout is gone, got %+v", ends)
	}
	waitEngineDrop(t, f.entered)
	f.assertPending(t, true)
	if runs := f.hookRuns(t); len(runs) != 0 {
		t.Fatalf("delete-after-engines ran before the engine drop finished: %v", runs)
	}
	gitRun(t, f.repo, "worktree", "add", "-q", f.wt, "feat")
	for _, e := range lifecycleEvents(t, f.st, f.wtID, store.EvtDBTeardownProgress, store.EvtDBDrop) {
		if e.ID < ends[0].ID {
			t.Fatalf("%s (#%d) was written before delete:end (#%d)", e.EventType, e.ID, ends[0].ID)
		}
	}

	f.releaseDropsAtOnce()
	f.drain(t)

	f.assertPending(t, false)
	runs := f.hookRuns(t)
	if len(runs) != 1 {
		t.Fatalf("delete-after-engines must run once after the drop, ran in %v", runs)
	}
	repo, err := filepath.EvalSymlinks(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	if runs[0] != repo {
		t.Fatalf("delete-after-engines ran in %s, want the repo root %s", runs[0], repo)
	}
}

func TestEngineCleanupQueuesBehindHeldLifecycleSlots(t *testing.T) {
	f := newEngineCleanupFixture(t)
	f.releaseDropsAtOnce()
	releaseSlots := holdLifecycleSlots(t, f.st)

	f.teardown(t)

	if _, err := os.Stat(f.wt); !os.IsNotExist(err) {
		t.Fatalf("held lifecycle slots must not keep the checkout, stat err = %v", err)
	}
	if evs := lifecycleEvents(t, f.st, f.wtID, store.EvtWorktreeDeleteEnd); len(evs) != 1 {
		t.Fatalf("held lifecycle slots must not hold up delete:end, got %+v", evs)
	}
	waitForEvent(t, f.st, store.EvtDBTeardownQueued)
	if n := f.drops.Load(); n != 0 {
		t.Fatalf("a queued engine cleanup dropped %d namespace(s)", n)
	}

	releaseSlots()
	f.drain(t)
	if f.drops.Load() == 0 {
		t.Fatal("the engine cleanup must drop once it gets a slot")
	}
	f.assertPending(t, false)
}

func TestRecreatedWorktreeWaitsForTheRunningEngineCleanup(t *testing.T) {
	f := newEngineCleanupFixture(t)
	f.teardown(t)
	waitEngineDrop(t, f.entered)

	gitRun(t, f.repo, "worktree", "add", "-q", f.wt, "feat")
	if _, err := f.st.Store.EnsureWorktree(t.Context(), f.repoID, f.wt, "feat", "feat"); err != nil {
		t.Fatal(err)
	}
	prepared := make(chan error, 1)
	go func() {
		_, err := f.st.prepareLinked(t.Context(), &config.Config{}, f.wt, slug.Slug{Value: "feat"}, false,
			f.repoID, f.wtID, nil, prepare.RunOptions{})
		prepared <- err
	}()
	select {
	case err := <-prepared:
		t.Fatalf("the re-created worktree's prepare ran while the old namespaces were still being dropped (err %v)", err)
	case <-time.After(200 * time.Millisecond):
	}

	f.releaseDropsAtOnce()
	select {
	case err := <-prepared:
		if err != nil {
			t.Fatalf("prepare after the engine cleanup: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the re-created worktree's prepare never ran after the engine cleanup finished")
	}
	f.drain(t)
}

func TestEngineCleanupDropsNothingOnceALiveWorktreeHasTheSlug(t *testing.T) {
	f := newEngineCleanupFixture(t)
	f.releaseDropsAtOnce()
	releaseSlots := holdLifecycleSlots(t, f.st)
	f.teardown(t)
	waitForEvent(t, f.st, store.EvtDBTeardownQueued)

	gitRun(t, f.repo, "worktree", "add", "-q", f.wt, "feat")
	if _, err := f.st.Store.EnsureWorktree(t.Context(), f.repoID, f.wt, "feat", "feat"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := f.st.WaitEngineCleanup(ctx, f.repoID, "feat"); err != nil {
		t.Fatalf("a queued engine cleanup must not hold up the worktree that took its slug: %v", err)
	}

	releaseSlots()
	f.drain(t)
	if n := f.drops.Load(); n != 0 {
		t.Fatalf("the cleanup dropped %d namespace(s) of the live worktree that took its slug", n)
	}
	if runs := f.hookRuns(t); len(runs) != 0 {
		t.Fatalf("a cleanup that dropped nothing ran delete-after-engines: %v", runs)
	}
}

func TestEngineCleanupCutOffByShutdownResumesAtTheNextStart(t *testing.T) {
	f := newEngineCleanupFixture(t)
	bg, shutdown := context.WithCancel(t.Context())
	stopped := NewState(bg, f.st.Store, config.DefaultLifecycleSlots)
	if err := TeardownWorktree(t.Context(), stopped, f.repo, f.wt, false, nil); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	waitEngineDrop(t, f.entered)
	shutdown()
	if held := stopped.WaitEngineCleanupsDrained(t.Context()); len(held) != 0 {
		t.Fatalf("a shutdown must stop the engine cleanup, still held: %v", held)
	}

	pending, err := f.st.Store.ListPendingTeardowns(t.Context(), f.repoID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].WorktreeID != f.wtID || !pending[0].HooksOwed() {
		t.Fatalf("a cut-off cleanup must stay pending with its hooks owed, pending = %+v", pending)
	}
	if runs := f.hookRuns(t); len(runs) != 0 {
		t.Fatalf("a cut-off cleanup ran delete-after-engines: %v", runs)
	}

	f.releaseDropsAtOnce()
	restarted := NewState(t.Context(), f.st.Store, config.DefaultLifecycleSlots)
	RetryPendingTeardowns(t.Context(), restarted)
	RetryPendingTeardowns(t.Context(), restarted)

	f.assertPending(t, false)
	if n := f.drops.Load(); n < 2 {
		t.Fatalf("the restarted daemon must drop the namespaces again, drops = %d", n)
	}
	if runs := f.hookRuns(t); len(runs) != 1 {
		t.Fatalf("delete-after-engines must run exactly once across the restart, ran in %v", runs)
	}
}

func TestRetryOfAFailedDropRunsNoHookAgain(t *testing.T) {
	f := newEngineCleanupFixture(t)
	f.releaseDropsAtOnce()
	if err := f.st.Store.SetTeardownError(t.Context(), f.wtID, "Error 1040: Too many connections"); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Store.MarkWorktreeDeleted(t.Context(), f.wtID); err != nil {
		t.Fatal(err)
	}

	RetryPendingTeardowns(t.Context(), f.st)

	f.assertPending(t, false)
	if runs := f.hookRuns(t); len(runs) != 0 {
		t.Fatalf("hooks that already ran with the failed drop must not run again: %v", runs)
	}
}

func TestInProcessTeardownCleansEnginesBeforeReturning(t *testing.T) {
	f := newEngineCleanupFixture(t)
	f.releaseDropsAtOnce()
	f.st.SyncFinalize = true

	f.teardown(t)

	if f.drops.Load() == 0 {
		t.Fatal("with no daemon to outlive it, the teardown must drop before it returns")
	}
	f.assertPending(t, false)
	if runs := f.hookRuns(t); len(runs) != 1 {
		t.Fatalf("delete-after-engines must have run once, ran in %v", runs)
	}
}

func TestEngineCleanupStaysPendingUntilItsAfterHooksFinish(t *testing.T) {
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	st, repo, wt := newUnregisteredWorktreeWithConfig(t, fmt.Sprintf(`auto_fetch:
  enabled: false
hooks:
  delete-after-engines:
    - run: 'touch %s; while [ ! -e %s ]; do sleep 0.05; done'
`, started, release))
	wtID := registerSetUpWorktree(t, st, repo, wt)

	if err := TeardownWorktree(t.Context(), st, repo, wt, false, nil); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	waitForFile(t, started)
	if pending, err := st.Store.TeardownPending(t.Context(), wtID); err != nil || !pending {
		t.Fatalf("while delete-after-engines runs: pending = %v err = %v, want pending", pending, err)
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if held := st.WaitEngineCleanupsDrained(ctx); len(held) != 0 {
		t.Fatalf("engine cleanup did not finish: %v", held)
	}
	if pending, err := st.Store.TeardownPending(t.Context(), wtID); err != nil || pending {
		t.Fatalf("after delete-after-engines: pending = %v err = %v, want none", pending, err)
	}
}
