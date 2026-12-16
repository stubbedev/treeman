package daemon

import (
	"testing"
)

func TestWatchdogSleepsWithNothingToWatch(t *testing.T) {
	st := newTestState(t)
	if sweepWatched(t.Context(), st) {
		t.Fatal("a daemon with no finalize and no pending retry must let the watchdog sleep")
	}
}

func TestWatchdogKeepsWatchingAnInFlightFinalize(t *testing.T) {
	st := newTestState(t)
	if !st.MarkFinalizeInFlight("/wt/a", nil) {
		t.Fatal("claim the finalize slot")
	}
	if !sweepWatched(t.Context(), st) {
		t.Fatal("the watchdog must keep ticking while a finalize is in flight")
	}
}

func TestWakeWatchdogNeverBlocks(t *testing.T) {
	st := newTestState(t)
	st.wakeWatchdog()
	st.wakeWatchdog()
	select {
	case <-st.watchdogWake:
	default:
		t.Fatal("a wake must be pending for the sleeping watchdog")
	}
}
