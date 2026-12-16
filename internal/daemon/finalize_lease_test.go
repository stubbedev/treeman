package daemon

import (
	"context"
	"testing"
	"time"
)

func TestFinalizeHandsBackgroundDropsToTheDaemonAndShutdownWaitsForThem(t *testing.T) {
	st := newTestState(t)
	adopt := st.finalizeRunOptions("/wt").OnBackgroundWork
	if adopt == nil {
		t.Fatal("a daemon finalize does not adopt the background drops of its prepare")
	}
	release := make(chan struct{})
	drained := make(chan struct{})
	adopt(func(time.Duration) {
		<-release
		close(drained)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if st.WaitBackgroundDropsDrained(ctx) {
		t.Fatal("shutdown reported the drops drained while one was still running")
	}

	close(release)
	if !st.WaitBackgroundDropsDrained(context.Background()) {
		t.Fatal("shutdown gave up on drops that drained")
	}
	select {
	case <-drained:
	default:
		t.Fatal("shutdown returned before the adopted drain ran")
	}
}

func TestInProcessFinalizeLeavesBackgroundDropsToThePrepare(t *testing.T) {
	st := newTestState(t)
	st.SyncFinalize = true
	if st.finalizeRunOptions("/wt").OnBackgroundWork != nil {
		t.Fatal("an in-process finalize adopted background drops no daemon outlives the call to drain")
	}
}
