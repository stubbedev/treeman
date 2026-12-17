package cmd

import (
	"testing"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree"
)

func TestStateDetailNamesHowADormantWorktreeIsSetUp(t *testing.T) {
	for _, tc := range []struct {
		name string
		last store.Event
	}{
		{name: "from its event", last: store.Event{ID: 7, EventType: store.EvtWorktreeCreateDormant, Ts: 1}},
		{name: "after its events were pruned", last: store.Event{EventType: store.EvtWorktreeCreateDormant}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := worktree.StateDetail(tc.last); got != worktree.SetupOnFirstUse {
				t.Fatalf("detail = %q, want %q", got, worktree.SetupOnFirstUse)
			}
		})
	}
	if got := worktree.StateDetail(store.Event{}); got != "" {
		t.Fatalf("detail of a worktree without lifecycle events = %q, want none", got)
	}
}

func TestStateDetailNamesTheFailingPhase(t *testing.T) {
	last := store.Event{
		EventType: store.EvtWorktreeCreateError,
		Level:     store.LevelError,
		Phase:     store.PhaseSetup,
		Message:   "hook exited 4",
	}
	if got := worktree.StateDetail(last); got != "setup: hook exited 4" {
		t.Fatalf("detail = %q, want the phase and the error", got)
	}
	last.Phase = ""
	if got := worktree.StateDetail(last); got != "hook exited 4" {
		t.Fatalf("detail = %q, want the error alone without a phase", got)
	}
}
