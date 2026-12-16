package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestWorktreeStateEvent(t *testing.T) {
	op := func(id int64, eventType, level string) Event {
		return Event{ID: id, EventType: eventType, Level: level}
	}
	tests := []struct {
		name      string
		op        Event
		prepare   Event
		wantType  string
		wantState string
	}{
		{
			name:      "per-database prepare:end during a finalize keeps the worktree preparing",
			op:        op(1, EvtWorktreeCreateStart, LevelInfo),
			prepare:   op(2, EvtPrepareEnd, LevelInfo),
			wantType:  EvtWorktreeCreateStart,
			wantState: StatePreparing,
		},
		{
			name:      "per-database prepare:error during a finalize does not surface a failure",
			op:        op(1, EvtWorktreeCreateStart, LevelInfo),
			prepare:   op(2, EvtPrepareError, LevelError),
			wantType:  EvtWorktreeCreateStart,
			wantState: StatePreparing,
		},
		{
			name:      "finalize terminal wins over an earlier prepare:end",
			op:        op(3, EvtWorktreeCreateEnd, LevelInfo),
			prepare:   op(2, EvtPrepareEnd, LevelInfo),
			wantType:  EvtWorktreeCreateEnd,
			wantState: StateReady,
		},
		{
			name:      "standalone prepare:end after the last finalize reads ready",
			op:        op(1, EvtWorktreeCreateError, LevelError),
			prepare:   op(2, EvtPrepareEnd, LevelInfo),
			wantType:  EvtPrepareEnd,
			wantState: StateReady,
		},
		{
			name:      "standalone prepare:error after the last finalize reads failed",
			op:        op(1, EvtWorktreeCreateEnd, LevelInfo),
			prepare:   op(2, EvtPrepareError, LevelError),
			wantType:  EvtPrepareError,
			wantState: StateError,
		},
		{
			name:      "prepare terminal without any lifecycle op defines the state",
			prepare:   op(2, EvtPrepareEnd, LevelInfo),
			wantType:  EvtPrepareEnd,
			wantState: StateReady,
		},
		{
			name:      "teardown in flight hides a later prepare terminal",
			op:        op(4, EvtWorktreeDeleteStart, LevelInfo),
			prepare:   op(5, EvtPrepareEnd, LevelInfo),
			wantType:  EvtWorktreeDeleteStart,
			wantState: StateTeardown,
		},
		{
			name:      "finalize waiting for a lifecycle slot reads queued and hides a later prepare terminal",
			op:        op(6, EvtWorktreeCreateQueued, LevelInfo),
			prepare:   op(7, EvtPrepareEnd, LevelInfo),
			wantType:  EvtWorktreeCreateQueued,
			wantState: StateQueued,
		},
		{
			name:      "teardown waiting for a lifecycle slot reads queued",
			op:        op(8, EvtWorktreeDeleteQueued, LevelInfo),
			wantType:  EvtWorktreeDeleteQueued,
			wantState: StateQueued,
		},
		{
			name:      "orphan reap waiting for a lifecycle slot reads queued",
			op:        op(9, EvtWorktreeReapQueued, LevelInfo),
			wantType:  EvtWorktreeReapQueued,
			wantState: StateQueued,
		},
		{
			name:      "a checkout-only finalize reads dormant and hides an earlier prepare terminal",
			op:        op(11, EvtWorktreeCreateDormant, LevelInfo),
			prepare:   op(10, EvtPrepareEnd, LevelInfo),
			wantType:  EvtWorktreeCreateDormant,
			wantState: StateDormant,
		},
		{
			name:      "no events at all reads ready",
			wantState: StateReady,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := WorktreeStateEvent(tt.op, tt.prepare)
			if got.EventType != tt.wantType {
				t.Errorf("state event = %q (id %d), want %q", got.EventType, got.ID, tt.wantType)
			}
			if state, _ := DeriveWorktreeState(got); state != tt.wantState {
				t.Errorf("state = %q, want %q", state, tt.wantState)
			}
		})
	}
}

func TestLatestWorktreeStates(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	inFlight, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/in-flight", "in-flight", "b")
	settled, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/settled", "settled", "b")
	standalone, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/standalone", "standalone", "b")
	nothing, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/nothing", "nothing", "b")
	dormant, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/dormant", "dormant", "b")
	dormantLogged, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/dormant-logged", "dormant-logged", "b")
	for _, id := range []int64{inFlight, settled, standalone, nothing} {
		if err := st.MarkWorktreeSetUp(ctx, id); err != nil {
			t.Fatal(err)
		}
	}

	// A finalize whose database prepares finished but whose fan-out has not.
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateStart, "finalize beginning", repoID, inFlight, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtPrepareEnd, "engine=mysql cache_hit", repoID, inFlight, "", 0, nil)
	// A finished finalize followed by an unrelated database prepare event.
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateEnd, "finalize complete", repoID, settled, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtPrepareEnd, "engine=redis noop", repoID, settled, "", 0, nil)
	// A standalone prepare run with no lifecycle op around it.
	_ = st.WriteEvent(ctx, LevelError, EvtPrepareError, "migrate failed", repoID, standalone, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtPrepareEnd, "rerun ok", repoID, standalone, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateStart, "finalize beginning", repoID, dormantLogged, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateDormant, "checkout ready", repoID, dormantLogged, "", 0, nil)

	states, err := st.LatestWorktreeStates(ctx, []int64{inFlight, settled, standalone, nothing, dormant, dormantLogged})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := states[inFlight].EventType, EvtWorktreeCreateStart; got != want {
		t.Errorf("in-flight event = %q, want the still-open %q", got, want)
	}
	if state, _ := DeriveWorktreeState(states[inFlight]); state != StatePreparing {
		t.Errorf("in-flight state = %q, want %q", state, StatePreparing)
	}
	if state, _ := DeriveWorktreeState(states[settled]); state != StateReady {
		t.Errorf("settled state = %q, want %q", state, StateReady)
	}
	if got, want := states[standalone].EventType, EvtPrepareEnd; got != want {
		t.Errorf("standalone event = %q, want the newer %q", got, want)
	}
	if state, _ := DeriveWorktreeState(states[standalone]); state != StateReady {
		t.Errorf("standalone state = %q, want %q", state, StateReady)
	}
	if _, ok := states[nothing]; ok {
		t.Error("a set-up worktree without lifecycle events must be absent from the map")
	}
	if state, bucket := DeriveWorktreeState(states[dormant]); state != StateDormant || bucket != BucketStable {
		t.Errorf("never set-up worktree without lifecycle events = %q/%q, want %q/%q", state, bucket, StateDormant, BucketStable)
	}
	if got := states[dormantLogged]; got.EventType != EvtWorktreeCreateDormant || got.Message != "checkout ready" {
		t.Errorf("dormant worktree with events = %q %q, want its own %q event", got.EventType, got.Message, EvtWorktreeCreateDormant)
	}
}

func TestQueuedTeardownHidesWorktreeAndIsResumable(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	queued, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/queued", "queued", "q")
	live, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/live", "live", "l")
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeDeleteQueued, "queued", repoID, queued, "", 0, nil)
	st.FlushEvents(ctx)

	active, err := st.ListActiveWorktreeRows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].ID != live {
		t.Errorf("active rows = %+v, want only the live worktree", active)
	}
	interrupted, err := st.ListInterruptedTeardowns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(interrupted) != 1 || interrupted[0].ID != queued {
		t.Errorf("interrupted teardowns = %+v, want the queued one so a restart resumes it", interrupted)
	}
}
