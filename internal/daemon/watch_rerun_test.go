package daemon

import (
	"slices"
	"testing"
)

func rerunStores(rs []WatchRerun) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Store
	}
	return out
}

func TestWatchRerunQueuesOnlyBehindInFlightFinalize(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()

	if !st.MarkFinalizeInFlightOrQueue("/wt", nil, WatchRerun{Store: "app"}) {
		t.Fatal("free slot: want the watch run to claim it")
	}
	if got := st.UnmarkFinalizeInFlight("/wt"); len(got.Watch) != 0 || got.Head != nil {
		t.Fatalf("claiming run queued itself: %+v", got)
	}
}

func TestWatchRerunCoalescesPerDatabase(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()

	if !st.MarkFinalizeInFlight("/wt", nil) {
		t.Fatal("mark in-flight")
	}
	for _, r := range []WatchRerun{
		{Store: "testing", RunID: "a"},
		{Store: "app", RunID: "b"},
		{Store: "testing", RunID: "c"},
	} {
		if st.MarkFinalizeInFlightOrQueue("/wt", nil, r) {
			t.Fatalf("busy slot claimed by %+v", r)
		}
	}
	got := st.UnmarkFinalizeInFlight("/wt").Watch
	if ids := rerunStores(got); !slices.Equal(ids, []string{"app", "testing"}) {
		t.Fatalf("queued stores = %v, want [app testing]", ids)
	}
	if got[1].RunID != "c" {
		t.Errorf("testing rerun = %+v, want the latest event (c)", got[1])
	}
	if st.IsFinalizeInFlight("/wt") {
		t.Error("unmark left the slot in flight")
	}
}

func TestWatchRerunAllDatabasesAbsorbsPerDatabase(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()

	if !st.MarkFinalizeInFlight("/wt", nil) {
		t.Fatal("mark in-flight")
	}
	for _, id := range []string{"app", "", "testing"} {
		st.MarkFinalizeInFlightOrQueue("/wt", nil, WatchRerun{Store: id})
	}
	if ids := rerunStores(st.UnmarkFinalizeInFlight("/wt").Watch); !slices.Equal(ids, []string{""}) {
		t.Fatalf("queued stores = %q, want [\"\"] (every store)", ids)
	}
}

func TestHeadRerunQueuesLatestAndAbsorbsWatchReruns(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()

	if !st.MarkFinalizeInFlight("/wt", nil) {
		t.Fatal("mark in-flight")
	}
	st.MarkFinalizeInFlightOrQueue("/wt", nil, WatchRerun{Store: "app"})
	for _, id := range []string{"merge-start", "merge-commit"} {
		if st.MarkFinalizeInFlightOrQueueHead("/wt", nil, HeadRerun{RunID: id}) {
			t.Fatalf("busy slot claimed by head rerun %s", id)
		}
	}
	got := st.UnmarkFinalizeInFlight("/wt")
	if got.Head == nil || got.Head.RunID != "merge-commit" {
		t.Fatalf("head rerun = %+v, want the latest (merge-commit)", got.Head)
	}
	if len(got.Watch) != 0 {
		t.Errorf("a queued full finalize must absorb watch reruns, got %+v", got.Watch)
	}
}

func TestHeadRerunClaimsFreeSlot(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()

	if !st.MarkFinalizeInFlightOrQueueHead("/wt", nil, HeadRerun{}) {
		t.Fatal("free slot: want the head run to claim it")
	}
	if got := st.UnmarkFinalizeInFlight("/wt"); got.Head != nil {
		t.Fatalf("claiming run queued itself: %+v", got)
	}
}
