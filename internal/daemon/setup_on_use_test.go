package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/cliout"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func TestWorktreeFinalizeTaskSetsADormantWorktreeUp(t *testing.T) {
	st, repo, wtPath, wtID := newDormantWorktree(t, "on-use")
	if err := FinalizeWorktree(t.Context(), st, repo, wtPath, nil, false); err != nil {
		t.Fatal(err)
	}
	assertWorktreeState(t, st, wtID, store.StateDormant)
	if _, err := runTaskWorktreeFinalize(t.Context(), st, rpc.WorktreeFinalizeTask(repo, wtPath, nil)); err != nil {
		t.Fatal(err)
	}
	assertSetupRan(t, st, wtPath, wtID, true)
	assertWorktreeState(t, st, wtID, store.StateReady)
}

func TestEngineTasksOnADormantWorktreeRunItsSetupFirst(t *testing.T) {
	for _, tc := range []struct {
		name string
		task func(repo, wtPath string) rpc.Task
		run  taskRunner
	}{
		{
			name: "prepare",
			task: func(repo, wtPath string) rpc.Task { return rpc.PrepareArgs{Fresh: true}.Task(repo, wtPath, nil) },
			run:  runTaskPrepare,
		},
		{
			name: "db reset",
			task: func(repo, wtPath string) rpc.Task {
				return rpc.Task{Type: rpc.TaskDBReset, RepoPath: repo, WorktreePath: wtPath}
			},
			run: runTaskDBReset,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, repo, wtPath, wtID := newDormantWorktree(t, "on-use")
			out, err := tc.run(t.Context(), st, tc.task(repo, wtPath))
			if err != nil {
				t.Fatal(err)
			}
			var res cliout.Preparation
			if err := json.Unmarshal(out, &res); err != nil {
				t.Fatal(err)
			}
			if !res.SetUp {
				t.Fatalf("%s of a dormant worktree reported %s, want set_up", tc.name, out)
			}
			assertSetupRan(t, st, wtPath, wtID, true)
			assertWorktreeState(t, st, wtID, store.StateReady)
		})
	}
}

func TestPrepareOfASetUpWorktreeRunsNoSetup(t *testing.T) {
	st, repo, wtPath, _ := newDormantWorktree(t, "on-use")
	if err := SetUpWorktree(t.Context(), st, repo, wtPath, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wtPath, dormantHookWitness)); err != nil {
		t.Fatal(err)
	}
	out, err := runTaskPrepare(t.Context(), st, rpc.PrepareArgs{}.Task(repo, wtPath, nil))
	if err != nil {
		t.Fatal(err)
	}
	var res cliout.Preparation
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	if res.SetUp || len(res.Outcomes) != 1 {
		t.Fatalf("prepare of a set-up worktree returned %s, want one outcome and no setup", out)
	}
	if _, err := os.Stat(filepath.Join(wtPath, dormantHookWitness)); err == nil {
		t.Fatal("prepare of a set-up worktree ran its create-before-engines hooks again")
	}
}

func TestSetUpWorktreeWaitsForTheRunningFinalize(t *testing.T) {
	st, repo, wtPath, wtID := newDormantWorktree(t, "on-use")
	if !st.MarkFinalizeInFlight(wtPath, nil) {
		t.Fatal("could not claim the finalize slot")
	}
	done := make(chan error, 1)
	go func() { done <- SetUpWorktree(t.Context(), st, repo, wtPath, nil, false) }()
	select {
	case err := <-done:
		t.Fatalf("SetUpWorktree returned while another finalize ran: %v", err)
	case <-time.After(3 * finalizeClearedPoll):
	}
	st.UnmarkFinalizeInFlight(wtPath)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertSetupRan(t, st, wtPath, wtID, true)
	assertWorktreeState(t, st, wtID, store.StateReady)
}

func TestSetUpWorktreeTrustsARunThatSetTheWorktreeUpWhileItWaited(t *testing.T) {
	st, repo, wtPath, wtID := newDormantWorktree(t, "on-use")
	if !st.MarkFinalizeInFlight(wtPath, nil) {
		t.Fatal("could not claim the finalize slot")
	}
	done := make(chan error, 1)
	go func() { done <- SetUpWorktree(t.Context(), st, repo, wtPath, nil, false) }()
	time.Sleep(3 * finalizeClearedPoll)
	if err := st.Store.MarkWorktreeSetUp(t.Context(), wtID); err != nil {
		t.Fatal(err)
	}
	row, err := st.Store.LookupActiveWorktreeByPath(t.Context(), wtPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Store.WriteEvent(t.Context(), store.LevelInfo, store.EvtWorktreeCreateEnd, "done",
		row.RepoID, wtID, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	st.Store.FlushEvents(t.Context())
	st.UnmarkFinalizeInFlight(wtPath)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wtPath, dormantHookWitness)); err == nil {
		t.Fatal("SetUpWorktree repeated the setup that the run it waited for had done")
	}
}
