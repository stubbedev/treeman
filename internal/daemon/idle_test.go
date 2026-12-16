//go:build linux

package daemon

import (
	"bufio"
	"context"
	"os"
	"os/exec"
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
	maxIdleContextSwitch = 5
	idleDaemonOnlyEnv    = "TREEMAN_IDLE_DAEMON_ONLY"
)

func voluntaryContextSwitchesOutsideSysmon(t *testing.T) int {
	t.Helper()
	tasks, err := filepath.Glob("/proc/self/task/*")
	if err != nil {
		t.Fatal(err)
	}
	sysmon := sysmonTask(t, tasks)
	total := 0
	for _, task := range tasks {
		if task == sysmon {
			continue
		}
		total += taskVoluntarySwitches(t, filepath.Join(task, "status"))
	}
	return total
}

func sysmonTask(t *testing.T, tasks []string) string {
	t.Helper()
	main := strconv.Itoa(os.Getpid())
	first, firstStart := "", uint64(0)
	for _, task := range tasks {
		if filepath.Base(task) == main {
			continue
		}
		start, ok := taskStartTime(t, task)
		if !ok {
			continue
		}
		if first == "" || start < firstStart {
			first, firstStart = task, start
		}
	}
	if first == "" {
		t.Fatal("the process has no thread besides the main one, so no sysmon")
	}
	return first
}

func taskStartTime(t *testing.T, task string) (uint64, bool) {
	t.Helper()
	stat, err := os.ReadFile(filepath.Join(task, "stat"))
	if err != nil {
		return 0, false
	}
	_, afterComm, ok := strings.Cut(string(stat), ") ")
	if !ok {
		t.Fatalf("parse %s/stat: no command name", task)
	}
	const startTimeField = 19
	fields := strings.Fields(afterComm)
	if len(fields) <= startTimeField {
		t.Fatalf("parse %s/stat: %d fields after the command name", task, len(fields))
	}
	start, err := strconv.ParseUint(fields[startTimeField], 10, 64)
	if err != nil {
		t.Fatalf("parse %s/stat start time: %v", task, err)
	}
	return start, true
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
	if os.Getenv(idleDaemonOnlyEnv) != "" {
		measureIdleDaemon(t)
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0],
		"-test.run=^TestIdleDaemonDoesNotWakePeriodically$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), idleDaemonOnlyEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("idle daemon in a process of its own: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}

func measureIdleDaemon(t *testing.T) {
	t.Helper()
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
	before := voluntaryContextSwitchesOutsideSysmon(t)
	time.Sleep(idleWindow)
	delta := voluntaryContextSwitchesOutsideSysmon(t) - before
	t.Logf("idle daemon made %d voluntary context switches outside sysmon in %s", delta, idleWindow)
	if delta > maxIdleContextSwitch {
		t.Fatalf("idle daemon made %d voluntary context switches outside sysmon in %s, want at most %d",
			delta, idleWindow, maxIdleContextSwitch)
	}
}
