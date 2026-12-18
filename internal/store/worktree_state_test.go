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
		engineOp  Event
		wantType  string
		wantState string
		wantBkt   string
	}{
		{
			name:      "prepare running after a finished finalize reads preparing",
			op:        op(1, EvtWorktreeCreateEnd, LevelInfo),
			engineOp:  op(2, EvtWorktreePrepareStart, LevelInfo),
			wantType:  EvtWorktreePrepareStart,
			wantState: StatePreparing,
			wantBkt:   BucketUp,
		},
		{
			name:      "db reset running after a finished finalize reads preparing",
			op:        op(1, EvtWorktreeCreateEnd, LevelInfo),
			engineOp:  op(2, EvtWorktreeResetStart, LevelInfo),
			wantType:  EvtWorktreeResetStart,
			wantState: StatePreparing,
			wantBkt:   BucketUp,
		},
		{
			name:      "finished prepare clears an earlier finalize failure",
			op:        op(1, EvtWorktreeCreateError, LevelError),
			engineOp:  op(3, EvtWorktreePrepareEnd, LevelInfo),
			wantType:  EvtWorktreePrepareEnd,
			wantState: StateReady,
			wantBkt:   BucketStable,
		},
		{
			name:      "finished db reset reads ready",
			op:        op(1, EvtWorktreeCreateEnd, LevelInfo),
			engineOp:  op(3, EvtWorktreeResetEnd, LevelInfo),
			wantType:  EvtWorktreeResetEnd,
			wantState: StateReady,
			wantBkt:   BucketStable,
		},
		{
			name:      "failed prepare reads failed",
			op:        op(1, EvtWorktreeCreateEnd, LevelInfo),
			engineOp:  op(3, EvtWorktreePrepareError, LevelError),
			wantType:  EvtWorktreePrepareError,
			wantState: StateError,
			wantBkt:   BucketFailed,
		},
		{
			name:      "failed db reset reads failed",
			op:        op(1, EvtWorktreeCreateEnd, LevelInfo),
			engineOp:  op(3, EvtWorktreeResetError, LevelError),
			wantType:  EvtWorktreeResetError,
			wantState: StateError,
			wantBkt:   BucketFailed,
		},
		{
			name:      "finalize terminal wins over an earlier engine op",
			op:        op(3, EvtWorktreeCreateEnd, LevelInfo),
			engineOp:  op(2, EvtWorktreePrepareError, LevelError),
			wantType:  EvtWorktreeCreateEnd,
			wantState: StateReady,
			wantBkt:   BucketStable,
		},
		{
			name:      "engine op without any lifecycle op defines the state",
			engineOp:  op(2, EvtWorktreePrepareStart, LevelInfo),
			wantType:  EvtWorktreePrepareStart,
			wantState: StatePreparing,
			wantBkt:   BucketUp,
		},
		{
			name:      "teardown in flight hides a later engine op",
			op:        op(4, EvtWorktreeDeleteStart, LevelInfo),
			engineOp:  op(5, EvtWorktreePrepareEnd, LevelInfo),
			wantType:  EvtWorktreeDeleteStart,
			wantState: StateTeardown,
			wantBkt:   BucketDown,
		},
		{
			name:      "finalize waiting for a lifecycle slot reads queued and hides a later engine op",
			op:        op(6, EvtWorktreeCreateQueued, LevelInfo),
			engineOp:  op(7, EvtWorktreeResetEnd, LevelInfo),
			wantType:  EvtWorktreeCreateQueued,
			wantState: StateQueued,
			wantBkt:   BucketUp,
		},
		{
			name:      "teardown waiting for a lifecycle slot reads queued",
			op:        op(8, EvtWorktreeDeleteQueued, LevelInfo),
			wantType:  EvtWorktreeDeleteQueued,
			wantState: StateQueued,
			wantBkt:   BucketDown,
		},
		{
			name:      "orphan reap waiting for a lifecycle slot reads queued",
			op:        op(9, EvtWorktreeReapQueued, LevelInfo),
			wantType:  EvtWorktreeReapQueued,
			wantState: StateQueued,
			wantBkt:   BucketDown,
		},
		{
			name:      "a checkout-only finalize reads dormant and hides an earlier engine op",
			op:        op(11, EvtWorktreeCreateDormant, LevelInfo),
			engineOp:  op(10, EvtWorktreePrepareEnd, LevelInfo),
			wantType:  EvtWorktreeCreateDormant,
			wantState: StateDormant,
			wantBkt:   BucketStable,
		},
		{
			name:      "no events at all reads ready",
			wantState: StateReady,
			wantBkt:   BucketStable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := WorktreeStateEvent(tt.op, tt.engineOp)
			if got.EventType != tt.wantType {
				t.Errorf("state event = %q (id %d), want %q", got.EventType, got.ID, tt.wantType)
			}
			if state, bucket := DeriveWorktreeState(got); state != tt.wantState || bucket != tt.wantBkt {
				t.Errorf("state = %q/%q, want %q/%q", state, bucket, tt.wantState, tt.wantBkt)
			}
		})
	}
}

func TestEngineOpStartedByNamesTheOpOfAStartEventOnly(t *testing.T) {
	for _, op := range []EngineOp{EngineOpPrepare, EngineOpReset} {
		if got, ok := EngineOpStartedBy(Event{EventType: op.Start}); !ok || got != op {
			t.Errorf("EngineOpStartedBy(%s) = %+v/%v, want %+v", op.Start, got, ok, op)
		}
		for _, terminal := range []string{op.End, op.Error} {
			if _, ok := EngineOpStartedBy(Event{EventType: terminal}); ok {
				t.Errorf("EngineOpStartedBy(%s) reported a start", terminal)
			}
		}
	}
	if _, ok := EngineOpStartedBy(Event{EventType: EvtWorktreeCreateStart}); ok {
		t.Error("a finalize start is not an engine op start")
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
	resetting, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/resetting", "resetting", "b")
	nothing, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/nothing", "nothing", "b")
	dormant, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/dormant", "dormant", "b")
	dormantLogged, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/dormant-logged", "dormant-logged", "b")
	for _, id := range []int64{inFlight, settled, standalone, resetting, nothing} {
		if err := st.MarkWorktreeSetUp(ctx, id); err != nil {
			t.Fatal(err)
		}
	}

	// A finalize whose database prepares finished but whose fan-out has not.
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateStart, "finalize beginning", repoID, inFlight, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtPrepareEnd, "engine=mysql cache_hit", repoID, inFlight, "", 0, nil)
	// A finished finalize followed by an unrelated database prepare event.
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateEnd, "finalize complete", repoID, settled, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelError, EvtPrepareError, "engine=redis failed", repoID, settled, "", 0, nil)
	// A failed standalone prepare rerun successfully.
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreePrepareStart, "prepare beginning", repoID, standalone, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelError, EvtWorktreePrepareError, "migrate failed", repoID, standalone, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreePrepareStart, "prepare beginning", repoID, standalone, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreePrepareEnd, "prepare complete", repoID, standalone, "", 0, nil)
	// A db reset still running after a finished finalize, one database done.
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateEnd, "finalize complete", repoID, resetting, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeResetStart, "db reset beginning", repoID, resetting, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtPrepareEnd, "engine=mysql", repoID, resetting, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateStart, "finalize beginning", repoID, dormantLogged, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateDormant, "checkout ready", repoID, dormantLogged, "", 0, nil)

	states, err := st.LatestWorktreeStates(ctx, []int64{inFlight, settled, standalone, resetting, nothing, dormant, dormantLogged})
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
	if got, want := states[standalone].EventType, EvtWorktreePrepareEnd; got != want {
		t.Errorf("standalone event = %q, want the newer %q", got, want)
	}
	if state, _ := DeriveWorktreeState(states[standalone]); state != StateReady {
		t.Errorf("standalone state = %q, want %q", state, StateReady)
	}
	if state, bucket := DeriveWorktreeState(states[resetting]); state != StatePreparing || bucket != BucketUp {
		t.Errorf("resetting state = %q/%q, want %q/%q", state, bucket, StatePreparing, BucketUp)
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

func TestADeletedWorktreeStaysListedUntilItsEngineCleanupFinishes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		teardownError string
		clearCleanup  bool
		reuseSlug     bool
		wantListed    bool
		wantState     string
		wantBucket    string
	}{
		{name: "cleanup running", teardownError: EngineCleanupPending, wantListed: true, wantState: StateTeardown, wantBucket: BucketDown},
		{name: "cleanup failed", teardownError: "mysql: too many connections", wantListed: true, wantState: StateError, wantBucket: BucketFailed},
		{name: "cleanup finished", teardownError: EngineCleanupPending, clearCleanup: true},
		{name: "slug taken by a live worktree", teardownError: EngineCleanupPending, reuseSlug: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
			gone := deleteWithCleanupOutstanding(t, st, repoID, tc.teardownError)
			if tc.clearCleanup {
				if err := st.ClearTeardownError(ctx, gone); err != nil {
					t.Fatal(err)
				}
			}
			if tc.reuseSlug {
				if _, err := st.EnsureWorktree(ctx, repoID, "/tmp/repo/again", "gone", "b"); err != nil {
					t.Fatal(err)
				}
			}

			page, err := st.ListedWorktreePage(ctx, 0, 10)
			if err != nil {
				t.Fatal(err)
			}
			listed := false
			for _, w := range page {
				listed = listed || w.ID == gone
			}
			if listed != tc.wantListed {
				t.Fatalf("listed = %v, want %v", listed, tc.wantListed)
			}
			if !tc.wantListed {
				return
			}
			states, err := st.LatestWorktreeStates(ctx, []int64{gone})
			if err != nil {
				t.Fatal(err)
			}
			if state, bucket := DeriveWorktreeState(states[gone]); state != tc.wantState || bucket != tc.wantBucket {
				t.Errorf("state = %q/%q, want %q/%q", state, bucket, tc.wantState, tc.wantBucket)
			}
		})
	}
}

func deleteWithCleanupOutstanding(t *testing.T, st *Store, repoID int64, teardownError string) int64 {
	t.Helper()
	ctx := context.Background()
	gone, err := st.EnsureWorktree(ctx, repoID, "/tmp/repo/gone", "gone", "b")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeSetUp(ctx, gone); err != nil {
		t.Fatal(err)
	}
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeDeleteStart, "teardown beginning", repoID, gone, "", 0, nil)
	if err := st.SetTeardownError(ctx, gone, teardownError); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeDeleted(ctx, gone); err != nil {
		t.Fatal(err)
	}
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeDeleteEnd, "teardown complete", repoID, gone, "", 0, nil)
	return gone
}
