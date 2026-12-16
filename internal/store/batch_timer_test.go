package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestBatcherFlushesAnEventWrittenAfterIdleWithinTheInterval(t *testing.T) {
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
	seen := make(chan time.Time, 4)
	st.RegisterEventHook("test", func(Event) { seen <- time.Now() })

	for range 2 {
		time.Sleep(3 * batchFlushInterval)
		before := st.EventsWritten()
		written := time.Now()
		_ = st.WriteEvent(ctx, LevelInfo, EvtWorktreeCreateStart, "start", repoID, wtID, "", 0, nil)
		select {
		case at := <-seen:
			if lag := at.Sub(written); lag > 5*batchFlushInterval {
				t.Fatalf("event committed %s after it was written, want about %s", lag, batchFlushInterval)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("an event written to an idle batcher was never flushed")
		}
		if got := st.EventsWritten(); got != before+1 {
			t.Fatalf("EventsWritten = %d, want %d", got, before+1)
		}
	}
}
