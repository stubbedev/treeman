package daemon

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/rpc"
)

const inputsDir = "db/migrations"

var inputsSubdirs = []string{"a", "b", "c"}

type lazyRepo struct {
	st   *State
	repo string
}

func newLazyRepo(t *testing.T) lazyRepo {
	t.Helper()
	requireGitAutofetch(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	r := lazyRepo{st: newTestState(t), repo: filepath.Join(t.TempDir(), "repo")}
	gitRun(t, "", "init", "-q", "-b", "main", r.repo)
	for _, sub := range inputsSubdirs {
		dir := filepath.Join(r.repo, inputsDir, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "0001.sql"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeRepoConfig(t, r.repo, dormantTestConfig("on-use")+
		"    inputs:\n      - glob: "+inputsDir+"/**/*.sql\n")
	gitRun(t, r.repo, "add", "-A")
	gitRun(t, r.repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "init")
	t.Cleanup(func() {
		r.st.UnregisterWatcher(r.repo)
		r.st.UnregisterLifecycleWatcher(r.repo)
		r.st.mu.Lock()
		paths := slices.Collect(maps.Keys(r.st.wtWatchers))
		r.st.mu.Unlock()
		for _, w := range paths {
			r.st.UnregisterWtWatcher(w)
		}
	})
	return r
}

func (r lazyRepo) addWorktree(t *testing.T, name string) (string, int64) {
	t.Helper()
	wtPath := filepath.Join(r.repo, ".worktrees", name)
	gitRun(t, r.repo, "worktree", "add", "-q", "-b", name, wtPath)
	return wtPath, registerWorktree(t, r.st, r.repo, wtPath)
}

func (r lazyRepo) startWatchers(t *testing.T) {
	t.Helper()
	wts, err := r.st.Store.ListActiveWorktrees(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := StartWorktreeWatchers(t.Context(), r.st, wts); err != nil {
		t.Fatal(err)
	}
}

func assertWatchers(t *testing.T, st *State, wtPath string, wantInputs bool) {
	t.Helper()
	if !st.HasWtWatcher(wtPath) {
		t.Errorf("%s has no HEAD watcher", wtPath)
	}
	if got := st.HasInputsWatcher(wtPath); got != wantInputs {
		t.Errorf("%s HasInputsWatcher = %v, want %v", wtPath, got, wantInputs)
	}
}

func TestADormantWorktreeWatchesHEADButNotItsInputs(t *testing.T) {
	r := newLazyRepo(t)
	dormant, _ := r.addWorktree(t, "dormant")
	setUp, setUpID := r.addWorktree(t, "setup")
	if err := r.st.Store.MarkWorktreeSetUp(t.Context(), setUpID); err != nil {
		t.Fatal(err)
	}
	r.startWatchers(t)
	assertWatchers(t, r.st, dormant, false)
	assertWatchers(t, r.st, setUp, true)
}

func TestSettingADormantWorktreeUpStartsItsInputsWatcher(t *testing.T) {
	r := newLazyRepo(t)
	wtPath, wtID := r.addWorktree(t, "feat")
	r.startWatchers(t)
	assertWatchers(t, r.st, wtPath, false)

	env := map[string]string{"PATH": os.Getenv("PATH")}
	if err := SetUpWorktree(t.Context(), r.st, r.repo, wtPath, env, false); err != nil {
		t.Fatal(err)
	}
	assertWatchers(t, r.st, wtPath, true)

	time.Sleep(300 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(wtPath, inputsDir, "b", "0002.sql"), []byte("select 1;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r.st.Store.FlushEvents(t.Context())
		evs, err := r.st.Store.QueryEvents(t.Context(), store.EventFilter{
			WorktreeID:  wtID,
			EventTypes:  []string{store.EvtWorktreeCreateStart},
			MessageLike: watchRePrepareStartMessage,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) > 0 && rePrepareEnded(t, r.st, wtID, evs[0].ID) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("an input change in the set-up worktree did not re-prepare it")
}

func rePrepareEnded(t *testing.T, st *State, wtID, startID int64) bool {
	t.Helper()
	last, err := st.Store.LatestWorktreeStateEvent(t.Context(), wtID)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := store.DeriveWorktreeState(last)
	return last.ID > startID && state == store.StateReady
}

func TestWatcherStartRequestStartsTheWatchersOfOneWorktree(t *testing.T) {
	r := newLazyRepo(t)
	dormant, _ := r.addWorktree(t, "dormant")
	setUp, setUpID := r.addWorktree(t, "setup")
	if err := r.st.Store.MarkWorktreeSetUp(t.Context(), setUpID); err != nil {
		t.Fatal(err)
	}
	for _, wtPath := range []string{dormant, setUp} {
		resp := Dispatch(t.Context(), r.st, make(chan struct{}, 1), rpc.WatcherStart(r.repo, wtPath))
		if resp.Kind != rpc.KindOk {
			t.Fatalf("watcher_start of %s = %+v", wtPath, resp)
		}
	}
	assertWatchers(t, r.st, dormant, false)
	assertWatchers(t, r.st, setUp, true)
}

func TestWatcherStartRequestRefusesMissingPaths(t *testing.T) {
	st := newTestState(t)
	for _, req := range []rpc.Request{
		{Method: rpc.MethodWatcherStart},
		rpc.WatcherStart("", "/wt"),
		rpc.WatcherStart("/repo", ""),
	} {
		if resp := Dispatch(t.Context(), st, make(chan struct{}, 1), req); resp.Kind != rpc.KindError {
			t.Errorf("watcher_start %+v = %+v, want an error", req.WatcherStart, resp)
		}
	}
}

func TestConfigReloadKeepsTheDormantWorktreesOffTheirInputs(t *testing.T) {
	r := newLazyRepo(t)
	dormant, _ := r.addWorktree(t, "dormant")
	setUp, setUpID := r.addWorktree(t, "setup")
	if err := r.st.Store.MarkWorktreeSetUp(t.Context(), setUpID); err != nil {
		t.Fatal(err)
	}
	r.startWatchers(t)
	cr, err := NewConfigReloader(r.st)
	if err != nil {
		t.Fatal(err)
	}
	if err := cr.ReloadRepo(t.Context(), r.repo); err != nil {
		t.Fatal(err)
	}
	assertWatchers(t, r.st, dormant, false)
	assertWatchers(t, r.st, setUp, true)
}

func TestDormantWorktreesCostOneInotifyWatchEach(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("counts inotify watches through /proc")
	}
	r := newLazyRepo(t)
	const dormantCount = 4
	for i := range dormantCount {
		r.addWorktree(t, "dormant"+strconv.Itoa(i))
	}
	before := inotifyFDs(t)
	r.startWatchers(t)
	waitForInotifyWatches(t, before, dormantCount)
	time.Sleep(300 * time.Millisecond)
	if got := inotifyWatchesSince(t, before); got != dormantCount {
		t.Fatalf("%d dormant worktrees hold %d inotify watches, want one per HEAD watcher", dormantCount, got)
	}

	setUp, _ := r.addWorktree(t, "setup")
	env := map[string]string{"PATH": os.Getenv("PATH")}
	if err := SetUpWorktree(t.Context(), r.st, r.repo, setUp, env, false); err != nil {
		t.Fatal(err)
	}
	inputDirs := 1 + len(inputsSubdirs)
	waitForInotifyWatches(t, before, dormantCount+1+inputDirs)
}

func waitForInotifyWatches(t *testing.T, before map[string]struct{}, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := inotifyWatchesSince(t, before)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("inotify watches = %d, want %d", got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func inotifyFDs(t *testing.T) map[string]struct{} {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	fds := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && target == "anon_inode:inotify" {
			fds[e.Name()] = struct{}{}
		}
	}
	return fds
}

func inotifyWatchesSince(t *testing.T, before map[string]struct{}) int {
	t.Helper()
	n := 0
	for fd := range inotifyFDs(t) {
		if _, old := before[fd]; old {
			continue
		}
		info, err := os.ReadFile(filepath.Join("/proc/self/fdinfo", fd))
		if err != nil {
			continue
		}
		n += strings.Count(string(info), "inotify wd:")
	}
	return n
}
