package cmd

import (
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/store"
)

func TestFinalizeStateDetailNamesHowADormantWorktreeIsSetUp(t *testing.T) {
	for _, tc := range []struct {
		name string
		last store.Event
	}{
		{name: "from its event", last: store.Event{ID: 7, EventType: store.EvtWorktreeCreateDormant, Ts: 1}},
		{name: "after its events were pruned", last: store.Event{EventType: store.EvtWorktreeCreateDormant}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := finalizeStateDetail(tc.last); !strings.Contains(got, "treeman worktree finalize") {
				t.Fatalf("detail = %q, want it to name `treeman worktree finalize`", got)
			}
		})
	}
	if got := finalizeStateDetail(store.Event{}); got != "" {
		t.Fatalf("detail of a worktree without lifecycle events = %q, want none", got)
	}
}
