package worktree

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

func (f finalizeFixture) engineRun(op store.EngineOp) EngineRun {
	return EngineRun{Op: op, Path: f.wt, RepoID: f.repoID, WtID: f.wtID}
}

func (f finalizeFixture) engineOpEvents(t *testing.T) []store.Event {
	t.Helper()
	evs, err := f.st.QueryEvents(context.Background(), store.EventFilter{
		WorktreeID: f.wtID, EventTypes: store.EngineOpEventTypes,
	})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestEngineRunBracketsTheRunWithItsOpEvents(t *testing.T) {
	errMigrate := errors.New("migrate failed")
	for _, op := range []store.EngineOp{store.EngineOpPrepare, store.EngineOpReset} {
		for _, tc := range []struct {
			name      string
			runErr    error
			wantType  string
			wantState string
		}{
			{name: "success", wantType: op.End, wantState: store.StateReady},
			{name: "failure", runErr: errMigrate, wantType: op.Error, wantState: store.StateError},
		} {
			t.Run(op.Name+" "+tc.name, func(t *testing.T) {
				f := newFinalizeFixture(t)
				var during store.Event
				err := f.engineRun(op).Run(context.Background(), f.st, func() error {
					during = f.latestStateEvent(t)
					return tc.runErr
				})
				if !errors.Is(err, tc.runErr) {
					t.Fatalf("err = %v, want %v", err, tc.runErr)
				}
				if state, _ := store.DeriveWorktreeState(during); during.EventType != op.Start || state != store.StatePreparing {
					t.Fatalf("state during the run = %q (%s), want %q from %s", state, during.EventType, store.StatePreparing, op.Start)
				}
				last := f.latestStateEvent(t)
				if state, _ := store.DeriveWorktreeState(last); last.EventType != tc.wantType || state != tc.wantState {
					t.Fatalf("state after the run = %q (%s), want %q from %s", state, last.EventType, tc.wantState, tc.wantType)
				}
			})
		}
	}
}

func TestEngineRunClosesAPanickingRunAsFailed(t *testing.T) {
	f := newFinalizeFixture(t)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the run's panic was swallowed")
			}
		}()
		_ = f.engineRun(store.EngineOpPrepare).Run(context.Background(), f.st, func() error { panic("boom") })
	}()
	last := f.latestStateEvent(t)
	if state, _ := store.DeriveWorktreeState(last); last.EventType != store.EvtWorktreePrepareError || state != store.StateError {
		t.Fatalf("state after a panicking run = %q (%s), want %q", state, last.EventType, store.StateError)
	}
}

func TestEngineRunClosesACancelledRunAsFailed(t *testing.T) {
	f := newFinalizeFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	err := f.engineRun(store.EngineOpReset).Run(ctx, f.st, func() error {
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancellation", err)
	}
	if last := f.latestStateEvent(t); last.EventType != store.EvtWorktreeResetError {
		t.Fatalf("state event after a cancelled run = %s, want %s", last.EventType, store.EvtWorktreeResetError)
	}
}

func TestEngineRunStartsOnlyOnceTheRunningFinalizeReleasesItsLock(t *testing.T) {
	f := newFinalizeFixture(t)
	release, err := worktree_lock.Acquire(context.Background(), worktree_lock.Finalize, f.wt, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- f.engineRun(store.EngineOpPrepare).Run(context.Background(), f.st, func() error { return nil })
	}()
	select {
	case err := <-done:
		t.Fatalf("the engine op ran while a finalize held the worktree: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if evs := f.engineOpEvents(t); len(evs) != 0 {
		t.Fatalf("engine op events %+v written while a finalize held the worktree", evs)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if evs := f.engineOpEvents(t); len(evs) != 2 {
		t.Fatalf("engine op events = %+v, want its start and end", evs)
	}
}
