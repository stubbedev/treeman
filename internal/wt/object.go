package wt

import (
	"context"
	"fmt"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/cliout"
)

// Objects returns the worktree object of every listed id, in the order
// given: three batched queries (records, states, ports) whatever the
// count. An id with no row is an error.
func Objects(ctx context.Context, st *store.Store, ids []int64) ([]cliout.Worktree, error) {
	records, err := st.WorktreeRecords(ctx, ids)
	if err != nil {
		return nil, err
	}
	states, err := st.LatestWorktreeStates(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("read the setup state of worktrees %v: %w", ids, err)
	}
	ports, err := st.WorktreePortsOf(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]cliout.Worktree, len(ids))
	for i, id := range ids {
		r, ok := records[id]
		if !ok {
			return nil, fmt.Errorf("worktree #%d is not in the registry", id)
		}
		last := states[id]
		state, _ := store.DeriveWorktreeState(last)
		out[i] = cliout.Worktree{
			ID:          r.ID,
			Slug:        r.Slug,
			Branch:      cliout.String(r.Branch),
			Path:        r.Path,
			Repo:        r.RepoPath,
			IsMain:      r.IsMain,
			State:       state,
			StateDetail: cliout.String(StateDetail(last)),
			CreatedAt:   cliout.UnixMilli(r.CreatedAtMs),
			SetupAt:     cliout.UnixMilli(r.SetupAtMs),
			VisitedAt:   cliout.UnixMilli(r.VisitedAtMs),
			Ports:       ports[id],
		}
	}
	return out, nil
}

// Object returns the worktree object of id.
func Object(ctx context.Context, st *store.Store, id int64) (cliout.Worktree, error) {
	objs, err := Objects(ctx, st, []int64{id})
	if err != nil {
		return cliout.Worktree{}, fmt.Errorf("worktree #%d: %w", id, err)
	}
	return objs[0], nil
}

// StateDetail is what a worktree's state, derived from its
// state-defining event last, is waiting on or failed with; "" when the
// state says it all.
func StateDetail(last store.Event) string {
	if ReadyWithWarnings(last) {
		return last.Message
	}
	switch state, _ := store.DeriveWorktreeState(last); state {
	case store.StateQueued, store.StateDeferred, store.StateError:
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
