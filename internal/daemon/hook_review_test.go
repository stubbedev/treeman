package daemon

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func TestTeardownStopsARunningCheckoutHookWithoutEndingTheFinalize(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "hook.pid")
	st, repo, wt := newWatchWorktreeWithConfig(t, "auto_fetch:\n  enabled: false\n"+
		"hooks:\n  checkout:\n    - run: 'echo $$ > "+pidFile+"; sleep 300'\n")
	repoID, err := st.Store.EnsureRepo(t.Context(), repo, filepath.Base(repo))
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(t.Context(), repoID, wt, "feat", "feat")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- FinalizeWorktreeForHead(t.Context(), st, repo, wt, nil) }()
	pgid := readHookPGID(t, pidFile)

	if err := TeardownWorktree(t.Context(), st, repo, wt, true, nil); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("a finalize preempted during its checkout hook must stop cleanly, got %v", err)
	}
	awaitGroupGone(t, pgid, hooks.StopGrace)
	st.Store.FlushEvents(t.Context())
	evs, err := st.Store.QueryEvents(t.Context(), store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtWorktreeCreateCancel, store.EvtWorktreeCreateEnd},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].EventType != store.EvtWorktreeCreateCancel {
		t.Fatalf("want only a %s for the preempted finalize, got %+v", store.EvtWorktreeCreateCancel, evs)
	}
}

func TestHookRunTaskFailsOnAFailingHook(t *testing.T) {
	st, repo, wt := newWatchWorktreeWithConfig(t, "auto_fetch:\n  enabled: false\n"+
		"hooks:\n  create-after-engines:\n    - run: 'exit 6'\n")
	_, err := runTaskHookRun(t.Context(), st, rpc.Task{
		RepoPath:     repo,
		WorktreePath: wt,
		Params:       map[string]string{rpc.ParamPhase: hooks.CreateAfterEngines.String()},
	})
	if err == nil || !strings.Contains(err.Error(), "hook exited 6") {
		t.Fatalf("err = %v, want the failing hook", err)
	}
}

func TestLeaseFinalizeWakesTheWatchdog(t *testing.T) {
	st := newTestState(t)
	if !st.MarkFinalizeInFlight("/wt/a", nil) {
		t.Fatal("claim the finalize slot")
	}
	lease := st.leaseFinalize(t.Context(), "/wt/a")
	defer lease.end()
	select {
	case <-st.watchdogWake:
	default:
		t.Fatal("arming a finalize lease must wake the sleeping watchdog")
	}
}

func TestExpiredProbeWindowIsNotALiveRetry(t *testing.T) {
	failedAt := time.Now()
	p := store.PendingCreateRetry{
		Failure: store.Event{Ts: failedAt.UnixMilli()},
		Retry:   store.CreateRetry{Cause: store.RetryEngineUnreachable},
	}
	closes := failedAt.Add(createRetryDelay(0) + createRetryProbeWindow)
	if !retryLive(p, closes.Add(-time.Second)) {
		t.Fatal("an engine-unreachable retry inside its probe window can still fire")
	}
	if retryLive(p, closes) || retryDue(p, closes) {
		t.Fatal("an engine-unreachable retry past its probe window can never fire and must not keep the watchdog awake")
	}
	p.Retry.Cause = store.RetryDaemonRestart
	if !retryLive(p, closes.Add(time.Hour)) {
		t.Fatal("a back-off retry stays live until it runs")
	}
}
