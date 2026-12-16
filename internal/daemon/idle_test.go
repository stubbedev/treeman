//go:build linux

package daemon

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	idleWindow           = 10 * time.Second
	idleSettle           = 2 * time.Second
	maxIdleContextSwitch = 50
)

func voluntaryContextSwitches(t *testing.T) int {
	t.Helper()
	tasks, err := filepath.Glob("/proc/self/task/*/status")
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, path := range tasks {
		total += taskVoluntarySwitches(t, path)
	}
	return total
}

func taskVoluntarySwitches(t *testing.T, path string) int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		value, ok := strings.CutPrefix(sc.Text(), "voluntary_ctxt_switches:")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		return n
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	t.Fatalf("%s has no voluntary_ctxt_switches line", path)
	return 0
}

func TestIdleDaemonDoesNotWakePeriodically(t *testing.T) {
	st, repo, wt := newWatchWorktree(t, "'true'")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	st.Store.StartEventBatcher(ctx)
	defer st.Store.StopEventBatcher()
	go FinalizeWatchdogLoop(ctx, st)
	repoID, err := st.Store.EnsureRepo(ctx, repo, filepath.Base(repo))
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, repoID, wt, "feat", "feat")
	if err != nil {
		t.Fatal(err)
	}
	ensureWorktreeWatcher(ctx, st, repo, wt, repoID, wtID)
	if !st.HasWtWatcher(wt) {
		t.Fatal("the worktree watcher did not start")
	}
	defer st.UnregisterWtWatcher(wt)

	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	time.Sleep(idleSettle)
	before := voluntaryContextSwitches(t)
	time.Sleep(idleWindow)
	if delta := voluntaryContextSwitches(t) - before; delta > maxIdleContextSwitch {
		t.Fatalf("idle daemon made %d voluntary context switches in %s, want at most %d",
			delta, idleWindow, maxIdleContextSwitch)
	}
}
