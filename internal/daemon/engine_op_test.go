package daemon

import (
	"context"
	"testing"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/rpc"
)

type engineOpTask struct {
	op   store.EngineOp
	task func(repo, wt string) rpc.Task
	run  taskRunner
}

var engineOpTasks = []engineOpTask{
	{
		op:   store.EngineOpPrepare,
		task: func(repo, wt string) rpc.Task { return rpc.PrepareArgs{}.Task(repo, wt, nil) },
		run:  runTaskPrepare,
	},
	{
		op: store.EngineOpReset,
		task: func(repo, wt string) rpc.Task {
			return rpc.Task{Type: rpc.TaskDBReset, RepoPath: repo, WorktreePath: wt}
		},
		run: runTaskDBReset,
	},
}

func newEngineOpWorktree(t *testing.T, migrate string) (st *State, repo, wt string, wtID int64) {
	t.Helper()
	st, repo, wt = newWatchWorktree(t, migrate)
	row, err := st.Store.LookupActiveWorktreeByPath(t.Context(), wt)
	if err != nil {
		t.Fatal(err)
	}
	return st, repo, wt, row.ID
}

func TestEngineOpTasksReadPreparingWhileTheyRunAndReadyAfter(t *testing.T) {
	for _, tc := range engineOpTasks {
		t.Run(tc.op.Name, func(t *testing.T) {
			st, repo, wt, wtID := newEngineOpWorktree(t, "'mkdir -p data && touch \"$TREEMAN_TARGET_DB\"'")
			assertWorktreeState(t, st, wtID, store.StateReady)
			release := holdWorktreePrepare(t, st, wt)
			done := make(chan error, 1)
			go func() {
				_, err := tc.run(t.Context(), st, tc.task(repo, wt))
				done <- err
			}()
			waitForWorktreeState(t, st, wtID, store.StatePreparing)
			release()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if last := assertWorktreeState(t, st, wtID, store.StateReady); last.EventType != tc.op.End {
				t.Fatalf("state event after the run = %s, want %s", last.EventType, tc.op.End)
			}
			assertEngineOpBracketsItsStores(t, st, wtID, tc.op)
		})
	}
}

func assertEngineOpBracketsItsStores(t *testing.T, st *State, wtID int64, op store.EngineOp) {
	t.Helper()
	evs, err := st.Store.QueryEvents(t.Context(), store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{op.Start, op.End, store.EvtPrepareStart, store.EvtPrepareEnd},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) < 4 || evs[len(evs)-1].EventType != op.Start || evs[0].EventType != op.End {
		types := make([]string, len(evs))
		for i, e := range evs {
			types[i] = e.EventType
		}
		t.Fatalf("events newest first = %v, want %s before the first store prepare and %s after the last", types, op.Start, op.End)
	}
}

func TestFailedEngineOpTasksReadFailed(t *testing.T) {
	for _, tc := range engineOpTasks {
		t.Run(tc.op.Name, func(t *testing.T) {
			st, repo, wt, wtID := newEngineOpWorktree(t, "'exit 1'")
			if _, err := tc.run(t.Context(), st, tc.task(repo, wt)); err == nil {
				t.Fatal("a failing migrate did not fail the task")
			}
			last := assertWorktreeState(t, st, wtID, store.StateError)
			if _, bucket := store.DeriveWorktreeState(last); last.EventType != tc.op.Error || bucket != store.BucketFailed {
				t.Fatalf("state event = %s in %s, want %s in %s", last.EventType, bucket, tc.op.Error, store.BucketFailed)
			}
		})
	}
}

func openEngineOp(t *testing.T, st *State, op store.EngineOp) int64 {
	t.Helper()
	ctx := context.Background()
	repoID, err := st.Store.EnsureRepo(ctx, "/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, repoID, orphanWt, "slug", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Store.WriteEvent(
		ctx,
		store.LevelInfo,
		store.EvtWorktreeCreateEnd,
		"setup complete",
		repoID,
		wtID,
		"",
		0,
		nil,
	); err != nil {
		t.Fatal(err)
	}
	if err := st.Store.WriteEvent(ctx, store.LevelInfo, op.Start, op.Name+" beginning", repoID, wtID, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	return wtID
}

func TestStaleSweepsCloseAnEngineOpWhoseProcessExited(t *testing.T) {
	sweeps := []struct {
		name  string
		sweep func(context.Context, *State)
	}{
		{"boot", SweepStalePreparing},
		{"live", func(ctx context.Context, st *State) { sweepOrphanedRuns(ctx, st) }},
	}
	for _, op := range []store.EngineOp{store.EngineOpPrepare, store.EngineOpReset} {
		for _, s := range sweeps {
			t.Run(op.Name+" "+s.name, func(t *testing.T) {
				st, cleanup := setup(t)
				defer cleanup()
				wtID := openEngineOp(t, st, op)
				assertWorktreeState(t, st, wtID, store.StatePreparing)

				s.sweep(t.Context(), st)

				last := assertWorktreeState(t, st, wtID, store.StateError)
				if last.EventType != op.Error {
					t.Fatalf("state event = %s, want %s", last.EventType, op.Error)
				}
				if got := len(orphanCreateErrors(t, st, wtID)); got != 0 {
					t.Fatalf("create:error events = %d for a stale engine op, want 0", got)
				}
			})
		}
	}
}

func TestStaleSweepsLeaveARunningEngineOpAlone(t *testing.T) {
	for _, op := range []store.EngineOp{store.EngineOpPrepare, store.EngineOpReset} {
		t.Run(op.Name, func(t *testing.T) {
			st, cleanup := setup(t)
			defer cleanup()
			wtID := openEngineOp(t, st, op)
			holdFinalizeLock(t)

			SweepStalePreparing(t.Context(), st)
			if running := sweepOrphanedRuns(t.Context(), st); !running {
				t.Fatal("the live sweep reported nothing running while an engine op holds its lock")
			}

			if last := assertWorktreeState(t, st, wtID, store.StatePreparing); last.EventType != op.Start {
				t.Fatalf("state event = %s, want the running %s", last.EventType, op.Start)
			}
		})
	}
}
