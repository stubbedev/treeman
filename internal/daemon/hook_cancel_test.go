package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/procgroup"
	"github.com/stubbedev/treeman/internal/store"
)

func newSetupHookWorktree(t *testing.T) (st *State, repo, wt, pidFile string, wtID int64) {
	t.Helper()
	pidFile = filepath.Join(t.TempDir(), "hook.pid")
	st, repo, wt = newWatchWorktreeWithConfig(t, "auto_fetch:\n  enabled: false\n"+
		"hooks:\n  create-before-engines:\n    - run: 'echo $$ > "+pidFile+"; sleep 300'\n")
	repoID, err := st.Store.EnsureRepo(t.Context(), repo, filepath.Base(repo))
	if err != nil {
		t.Fatal(err)
	}
	wtID, err = st.Store.EnsureWorktree(t.Context(), repoID, wt, "feat", "feat")
	if err != nil {
		t.Fatal(err)
	}
	return st, repo, wt, pidFile, wtID
}

func readHookPGID(t *testing.T, pidFile string) int {
	t.Helper()
	waitForFile(t, pidFile)
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never held a pid: %q", pidFile, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func awaitGroupGone(t *testing.T, pgid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for procgroup.Alive(pgid) {
		if time.Now().After(deadline) {
			t.Fatalf("hook process group %d still alive after %s", pgid, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTeardownStopsARunningSetupHook(t *testing.T) {
	st, repo, wt, pidFile, wtID := newSetupHookWorktree(t)
	done := make(chan error, 1)
	go func() { done <- FinalizeWorktree(t.Context(), st, repo, wt, nil, false) }()
	pgid := readHookPGID(t, pidFile)

	began := time.Now()
	if err := TeardownWorktree(t.Context(), st, repo, wt, true, nil); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if took := time.Since(began); took > hooks.StopGrace+5*time.Second {
		t.Fatalf("teardown waited %s for the running setup hook", took)
	}
	if err := <-done; err != nil {
		t.Fatalf("a finalize preempted during a hook must stop cleanly, got %v", err)
	}
	awaitGroupGone(t, pgid, hooks.StopGrace)
	st.Store.FlushEvents(t.Context())
	evs, err := st.Store.QueryEvents(t.Context(), store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtWorktreeCreateCancel},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 {
		t.Fatalf("want one %s for the preempted finalize, got %+v", store.EvtWorktreeCreateCancel, evs)
	}
}

func TestStallWatchdogStopsARunningSetupHook(t *testing.T) {
	st, repo, wt, pidFile, _ := newSetupHookWorktree(t)
	done := make(chan error, 1)
	go func() { done <- FinalizeWorktree(t.Context(), st, repo, wt, nil, false) }()
	pgid := readHookPGID(t, pidFile)

	st.updateLease(wt, func(ls *leaseState) { ls.lastProgress = time.Now().Add(-2 * finalizeTimeout) })
	sweepExpiredFinalizes(t.Context(), st)

	select {
	case err := <-done:
		if _, ok := errors.AsType[*finalizeStalledError](err); !ok {
			t.Fatalf("a stalled finalize must fail with the stall, got %v", err)
		}
	case <-time.After(hooks.StopGrace + 5*time.Second):
		t.Fatal("the stalled finalize did not end after the watchdog cancelled it")
	}
	awaitGroupGone(t, pgid, hooks.StopGrace)
}
