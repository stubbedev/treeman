package worktree

import (
	"context"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/cli_out"
)

// Objects returns the worktree object of every listed id, in the order
// given. An id with no row is an error.
func Objects(ctx context.Context, st *store.Store, ids []int64) ([]cli_out.Worktree, error) {
	views, err := ViewsOf(ctx, st, ids)
	if err != nil {
		return nil, err
	}
	out := make([]cli_out.Worktree, len(views))
	for i, v := range views {
		out[i] = v.Worktree
	}
	return out, nil
}

// Object returns the worktree object of id.
func Object(ctx context.Context, st *store.Store, id int64) (cli_out.Worktree, error) {
	view, err := ViewOf(ctx, st, id)
	if err != nil {
		return cli_out.Worktree{}, err
	}
	return view.Worktree, nil
}

// StateLabel is the plain state token of a worktree derived from its
// newest lifecycle event, with the warnings suffix when its finalize
// completed with non-fatal hook failures.
func StateLabel(last store.Event) string {
	if ReadyWithWarnings(last) {
		return "ready (warnings)"
	}
	state, _ := store.DeriveWorktreeState(last)
	return state
}

// StateDetail is what a worktree's state, derived from its
// state-defining event last, is waiting on or failed with; "" when the
// state says it all.
func StateDetail(last store.Event) string {
	if ReadyWithWarnings(last) {
		return last.Message
	}
	switch state, _ := store.DeriveWorktreeState(last); state {
	case store.StateQueued, store.StateDeferred:
		return last.Message
	case store.StateError:
		if last.Phase != "" {
			return last.Phase + ": " + last.Message
		}
		return last.Message
	case store.StateDormant:
		return SetupOnFirstUse
	}
	return ""
}

// ReadyWithWarnings reports whether last is a finalize that completed
// with non-fatal hook failures.
func ReadyWithWarnings(last store.Event) bool {
	return last.EventType == store.EvtWorktreeCreateEnd && last.Level == store.LevelWarn
}
