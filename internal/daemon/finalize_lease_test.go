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
	drained := make(chan struct{})
	release := make(chan struct{})
	adopt(func(ctx context.Context) {
		select {
		case <-release:
		case <-ctx.Done():
			t.Error("a drop that finished in time was cancelled")
		}
		close(drained)
	})
	go func() {
		time.Sleep(20 * time.Millisecond)
		close(release)
	}()
	if !st.WaitBackgroundDropsDrained(t.Context()) {
		t.Fatal("shutdown reported drops that drained in time as cut off")
	}
	select {
	case <-drained:
	default:
		t.Fatal("shutdown returned before the adopted drain ran")
	}
}

func TestShutdownCancelsAdoptedDropsAtItsDeadlineAndWaitsForThemToReturn(t *testing.T) {
	st := newTestState(t)
	adopt := st.finalizeRunOptions("/wt").OnBackgroundWork
	returned := make(chan struct{})
	adopt(func(ctx context.Context) {
		<-ctx.Done()
		close(returned)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if st.WaitBackgroundDropsDrained(ctx) {
		t.Fatal("shutdown reported a drop it had to cancel as drained")
	}
	select {
	case <-returned:
	default:
		t.Fatal("shutdown returned while a cancelled drop was still running against the store")
	}
}

func TestDropsHandedOverAfterShutdownAreCancelledAtOnce(t *testing.T) {
	st := newTestState(t)
	if !st.WaitBackgroundDropsDrained(t.Context()) {
		t.Fatal("shutdown with no drops reported a cut-off")
	}
	cancelled := false
	st.finalizeRunOptions("/wt").OnBackgroundWork(func(ctx context.Context) { cancelled = ctx.Err() != nil })
	if !cancelled {
		t.Fatal("a drop handed over after shutdown ran with a live context")
	}
}

func TestInProcessFinalizeLeavesBackgroundDropsToThePrepare(t *testing.T) {
	st := newTestState(t)
	st.SyncFinalize = true
	if st.finalizeRunOptions("/wt").OnBackgroundWork != nil {
		t.Fatal("an in-process finalize adopted background drops no daemon outlives the call to drain")
	}
}

func TestShutdownAfterItsDeadlineStillReportsDropsThatFinishedInTime(t *testing.T) {
	st := newTestState(t)
	st.finalizeRunOptions("/wt").OnBackgroundWork(func(context.Context) {})
	for {
		st.backgroundDrops.mu.Lock()
		running := st.backgroundDrops.running
		st.backgroundDrops.mu.Unlock()
		if running == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	expired, cancel := context.WithCancel(t.Context())
	cancel()
	if !st.WaitBackgroundDropsDrained(expired) {
		t.Fatal("shutdown reported drops that had all finished before its deadline as cut off")
	}
}
