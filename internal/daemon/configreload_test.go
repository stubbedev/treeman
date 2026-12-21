package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stubbedev/fsd"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/store"
)

// TestLockRepoSerialisesConcurrentReloads verifies the per-repo
// mutex added to ConfigReloader prevents two reloadOne goroutines
// from interleaving on the same repo. Uses lockRepo directly since
// the full reloadOne path needs a real git repo + fsd; the
// mutex itself is the contract we care about.
func TestLockRepoSerialisesConcurrentReloads(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	st := NewState(ctx, s, config.DefaultLifecycleSlots)
	cr, err := NewConfigReloader(st)
	if err != nil {
		t.Fatal(err)
	}

	var active atomic.Int32
	var maxActive atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			mu := cr.lockRepo("/repos/x")
			mu.Lock()
			defer mu.Unlock()
			n := active.Add(1)
			defer active.Add(-1)
			if n > maxActive.Load() {
				maxActive.Store(n)
			}
			time.Sleep(5 * time.Millisecond)
		})
	}
	wg.Wait()

	if got := maxActive.Load(); got != 1 {
		t.Errorf("max concurrent holders for /repos/x = %d, want 1", got)
	}
}

// TestLockRepoDifferentReposParallelise confirms the per-repo mutex
// only blocks reloads of the SAME repo. Reloads of different repos
// must still run in parallel; otherwise a busy ReloadAll sweep
// serialises every repo's reload behind every other repo's.
func TestLockRepoDifferentReposParallelise(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	st := NewState(ctx, s, config.DefaultLifecycleSlots)
	cr, err := NewConfigReloader(st)
	if err != nil {
		t.Fatal(err)
	}

	muA := cr.lockRepo("/repos/a")
	muB := cr.lockRepo("/repos/b")
	if muA == muB {
		t.Fatalf("different repos got the same mutex (memory aliasing)")
	}
	muA.Lock()
	defer muA.Unlock()
	// muB should be acquirable while muA is held.
	done := make(chan struct{})
	go func() {
		// muB must be acquirable while muA is held — independent
		// per-repo mutexes don't block each other.
		if muB.TryLock() {
			muB.Unlock()
			close(done)
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("muB blocked behind muA — per-repo mutexes are not independent")
	}
}

func TestConfigReloaderWatchesGlobalConfigPathDirectory(t *testing.T) {
	home, xdg := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("TREEMAN_CONFIG", "")
	st := newTestState(t)
	cr, err := NewConfigReloader(st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cr.fw.Close() })
	gp, ok := config.GlobalConfigPath()
	if !ok {
		t.Fatal("no global config path")
	}
	wantDir := watchPath(filepath.Dir(gp))
	hardcodedDir := filepath.Join(home, ".config", "treeman")
	cr.mu.Lock()
	got := cr.dirRefs[wantDir]
	hardcoded := cr.dirRefs[hardcodedDir]
	cr.mu.Unlock()
	if got == 0 {
		t.Errorf("global config dir %s is not watched", wantDir)
	}
	if hardcoded != 0 {
		t.Errorf("reloader watched hard-coded %s instead of GlobalConfigPath %s", hardcodedDir, wantDir)
	}
}

func TestReloadTriggeredByIncludedFragmentEdit(t *testing.T) {
	f := newReloadFixture(t)
	frag := filepath.Join(f.repo, "shared.yaml")
	f.write(t, frag, "debounce_ms: 101\n")
	f.write(t, filepath.Join(f.repo, ".treeman.yaml"), "include: [shared.yaml]\n")
	f.cr.AddRepo(f.repo)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.cr.loop(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	f.write(t, frag, "debounce_ms: 202\n")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f.cancelled.Load() > 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("editing an included fragment did not trigger a config reload")
}

func TestReloadTriggeredByAtomicConfigReplace(t *testing.T) {
	f := newReloadFixture(t)
	cfg := filepath.Join(f.repo, ".treeman.yaml")
	f.write(t, cfg, "debounce_ms: 101\n")
	f.cr.AddRepo(f.repo)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.cr.loop(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	tmp := filepath.Join(f.repo, ".treeman.yaml.tmp")
	f.write(t, tmp, "debounce_ms: 202\n")
	if err := os.Rename(tmp, cfg); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f.cancelled.Load() > 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("atomically replacing the config file did not trigger a reload")
}

func TestReloadAllResizesLifecycleSlots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("TREEMAN_CONFIG", "")
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	st := NewState(ctx, s, config.DefaultLifecycleSlots)
	cr, err := NewConfigReloader(st)
	if err != nil {
		t.Fatal(err)
	}
	globalPath, ok := config.GlobalConfigPath()
	if !ok {
		t.Fatal("no global config path")
	}
	if err := os.MkdirAll(filepath.Dir(globalPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(globalPath, []byte("daemon:\n  lifecycle_slots: 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := cr.ReloadAll(ctx); err != nil {
		t.Fatalf("reload: %v", err)
	}

	if got := st.lifecycleSlots.capacity(); got != 5 {
		t.Errorf("lifecycle slots after reload = %d, want 5", got)
	}
}

// reloadFixture is a repo with one registered worktree, each holding a
// watcher whose cancel the test observes, and a reloader over them.
type reloadFixture struct {
	st        *State
	cr        *ConfigReloader
	repo      string
	wt        string
	cancelled atomic.Int32
}

func newReloadFixture(t *testing.T) *reloadFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("TREEMAN_CONFIG", "")
	ctx := context.Background()
	f := &reloadFixture{st: newTestState(t), repo: t.TempDir()}
	f.wt = filepath.Join(f.repo, ".worktrees", "feat")
	if err := os.MkdirAll(f.wt, 0o755); err != nil {
		t.Fatal(err)
	}
	repoID, err := f.st.Store.EnsureRepo(ctx, f.repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Store.EnsureWorktree(ctx, repoID, f.wt, "feat", "feat"); err != nil {
		t.Fatal(err)
	}
	cancel := func() { f.cancelled.Add(1) }
	f.st.RegisterWatcher(f.repo, &WatcherEntry{RepoPath: f.repo, Cancel: cancel})
	f.st.RegisterWtWatcher(f.wt, &WatcherEntry{RepoPath: f.repo, Cancel: cancel})
	if f.cr, err = NewConfigReloader(f.st); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *reloadFixture) write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *reloadFixture) reloadErrors(t *testing.T) []store.Event {
	t.Helper()
	evs, err := f.st.Store.QueryEvents(context.Background(), store.EventFilter{
		Levels:     []string{store.LevelError},
		EventTypes: []string{store.EvtConfigReload},
	})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// TestReloadKeepsWatchersWhenTheConfigHasAnUnknownKey pins that a
// config the loader rejects neither stops the repo's watchers nor
// passes silently: the reload fails, and an error event carries the
// loader's message.
func TestReloadKeepsWatchersWhenTheConfigHasAnUnknownKey(t *testing.T) {
	f := newReloadFixture(t)
	f.write(t, filepath.Join(f.repo, ".treeman.yaml"), "databses: []\n")

	err := f.cr.ReloadRepo(context.Background(), f.repo)
	if err == nil || !strings.Contains(err.Error(), `unknown key "databses"`) {
		t.Fatalf("reload error = %v, want the unknown key", err)
	}
	if n := f.cancelled.Load(); n != 0 {
		t.Errorf("%d watcher(s) cancelled by a failed reload", n)
	}
	if !f.st.HasWtWatcher(f.wt) || len(f.st.ListWatchers()) != 1 {
		t.Errorf("watchers dropped: wt=%v repo watchers=%v", f.st.HasWtWatcher(f.wt), f.st.ListWatchers())
	}
	evs := f.reloadErrors(t)
	if len(evs) != 1 || !strings.Contains(evs[0].Message, `unknown key "databses" at top level`) {
		t.Fatalf("error events = %+v, want one carrying the loader's message", evs)
	}
}

// TestReloadKeepsTheWatcherOfAWorktreeWithABadConfig pins that a
// worktree whose own config fails to load keeps its watcher while the
// repo's watchers restart.
func TestReloadKeepsTheWatcherOfAWorktreeWithABadConfig(t *testing.T) {
	f := newReloadFixture(t)
	f.write(t, filepath.Join(f.wt, ".treeman.local.yaml"), "hooks:\n  chekout: []\n")

	err := f.cr.ReloadAll(context.Background())
	if err == nil || !strings.Contains(err.Error(), `unknown key "chekout" in hooks`) {
		t.Fatalf("reload error = %v, want the worktree's unknown key", err)
	}
	if !f.st.HasWtWatcher(f.wt) {
		t.Error("the worktree's watcher was dropped")
	}
	if n := f.cancelled.Load(); n != 1 {
		t.Errorf("cancelled %d watchers, want only the repo watcher restarted", n)
	}
	if evs := f.reloadErrors(t); len(evs) != 1 || !strings.Contains(evs[0].Message, f.wt) {
		t.Fatalf("error events = %+v, want one naming the worktree", evs)
	}
}

func TestReloadUpdatesTheMainWorktreePortRows(t *testing.T) {
	f := newReloadFixture(t)
	ctx := context.Background()
	repoID, err := f.st.Store.EnsureRepo(ctx, f.repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, filepath.Join(f.repo, ".treeman.yaml"), `
main_worktree:
  enabled: true
ports:
  web:
    range: [8001, 8050]
    main: 8000
  assets:
    range: [3001, 3100]
    main: 3000
`)
	resolve.InvalidateConfigCache()
	if err := f.cr.ReloadRepo(ctx, f.repo); err != nil {
		t.Fatal(err)
	}
	row, err := f.st.Store.LookupMainWorktree(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ID == 0 {
		t.Fatal("reload did not enroll the main worktree")
	}
	rows, err := f.st.Store.LoadWorktreePorts(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows["web"] != 8000 || rows["assets"] != 3000 {
		t.Fatalf("main ports = %v, want web=8000 assets=3000", rows)
	}
	f.write(t, filepath.Join(f.repo, ".treeman.yaml"), `
main_worktree:
  enabled: true
ports:
  web:
    range: [8001, 8050]
    main: 8060
  assets: [3001, 3100]
`)
	resolve.InvalidateConfigCache()
	if err := f.cr.ReloadRepo(ctx, f.repo); err != nil {
		t.Fatal(err)
	}
	rows, err = f.st.Store.LoadWorktreePorts(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows["web"] != 8060 {
		t.Fatalf("main ports after change = %v, want web=8060 only", rows)
	}
	held, err := f.st.Store.ListHeldPorts(ctx, 8000, 8000)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 0 {
		t.Fatalf("old main port 8000 still held: %v", held)
	}
	f.write(t, filepath.Join(f.repo, ".treeman.yaml"), `
main_worktree:
  enabled: false
ports:
  web:
    range: [8001, 8050]
    main: 8060
`)
	resolve.InvalidateConfigCache()
	if err := f.cr.ReloadRepo(ctx, f.repo); err != nil {
		t.Fatal(err)
	}
	rows, err = f.st.Store.LoadWorktreePorts(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("main ports after disabling = %v, want none", rows)
	}
}

func TestConfigReloaderOverflowReloadsEveryRepo(t *testing.T) {
	f := newReloadFixture(t)
	t.Cleanup(func() { _ = f.cr.fw.Close() })
	f.cr.debounce = 10 * time.Millisecond
	f.cr.AddRepo(f.repo)
	f.cr.onError(errors.New("boom"))
	time.Sleep(100 * time.Millisecond)
	if f.cancelled.Load() != 0 {
		t.Fatal("a non-overflow error reloaded the config")
	}
	f.cr.onError(fsd.ErrOverflow)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f.cancelled.Load() > 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("an overflow did not reload the config")
}
