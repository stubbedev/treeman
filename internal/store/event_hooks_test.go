package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestBatchedEventHookSeesCommittedRow(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, err := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, "/tmp/repo/a", "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	st.StartEventBatcher(ctx)

	seen := make(chan Event, 4)
	st.RegisterEventHook("test", func(ev Event) { seen <- ev })

	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateStart, "start", repoID, wtID, "", 0, nil)
	_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateEnd, "end", repoID, wtID, "", 0, nil)

	for _, want := range []string{EvtWorktreeCreateStart, EvtWorktreeCreateEnd} {
		var ev Event
		select {
		case ev = <-seen:
		case <-time.After(5 * time.Second):
			t.Fatalf("hook never fired for %s", want)
		}
		if ev.EventType != want {
			t.Fatalf("hook fired %s, want %s (commit order)", ev.EventType, want)
		}
		if ev.ID == 0 {
			t.Fatalf("hook saw %s without its row id", ev.EventType)
		}
		latest, err := st.LatestEventPerWorktree(ctx, []int64{wtID}, WorktreeOpEventTypes)
		if err != nil {
			t.Fatal(err)
		}
		if got := latest[wtID]; got.ID < ev.ID {
			t.Fatalf("on seeing %s (id %d) the store's latest op is %q (id %d): the hook fired before the row was committed",
				ev.EventType, ev.ID, got.EventType, got.ID)
		}
	}
}
