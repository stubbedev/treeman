package store

import (
	"context"
	"fmt"
)

// Status buckets a worktree's lifecycle state falls into, as shown by
// `treeman status`, the MCP status tool and the notification filter.
const (
	BucketStable = "stable"
	BucketUp     = "up"
	BucketDown   = "down"
	BucketFailed = "failed"
)

// Worktree lifecycle states derived by DeriveWorktreeState.
const (
	StateReady     = "ready"
	StateDormant   = "dormant"
	StateQueued    = "queued"
	StatePreparing = "preparing"
	StateDeferred  = "deferred"
	StateError     = "error"
	StateTeardown  = "teardown"
)

const (
	PhaseSetup               = "setup"
	legacyPhaseBeforeEngines = "before-engines"
)

// WorktreeOpEventTypes are the lifecycle-operation events: a full
// finalize, a watch re-prepare, a teardown or a reap. Its start event
// opens the operation and its terminals (end/error/deferred) close it.
var WorktreeOpEventTypes = []string{
	EvtWorktreeCreateQueued, EvtWorktreeCreateStart, EvtWorktreeCreateEnd, EvtWorktreeCreateError,
	EvtWorktreeCreateDeferred, EvtWorktreeCreateDormant,
	EvtWorktreeDeleteQueued, EvtWorktreeDeleteStart, EvtWorktreeDeleteEnd, EvtWorktreeDeleteError,
	EvtWorktreeReapQueued, EvtWorktreeReapStart, EvtWorktreeReapEnd, EvtWorktreeReapError,
}

type EngineOp struct {
	Name  string
	Start string
	End   string
	Error string
}

var (
	EngineOpPrepare = EngineOp{
		Name: "prepare", Start: EvtWorktreePrepareStart, End: EvtWorktreePrepareEnd, Error: EvtWorktreePrepareError,
	}
	EngineOpReset = EngineOp{
		Name: "db reset", Start: EvtWorktreeResetStart, End: EvtWorktreeResetEnd, Error: EvtWorktreeResetError,
	}
	engineOps = []EngineOp{EngineOpPrepare, EngineOpReset}
)

var EngineOpEventTypes = func() []string {
	out := make([]string, 0, 3*len(engineOps))
	for _, op := range engineOps {
		out = append(out, op.Start, op.End, op.Error)
	}
	return out
}()

func EngineOpStartedBy(e Event) (EngineOp, bool) {
	for _, op := range engineOps {
		if e.EventType == op.Start {
			return op, true
		}
	}
	return EngineOp{}, false
}

// WorktreeStateEventTypes is the union of every event type that can
// define a worktree's state; see WorktreeStateEvent for which one wins.
var WorktreeStateEventTypes = append(
	append(make([]string, 0, len(WorktreeOpEventTypes)+len(EngineOpEventTypes)), WorktreeOpEventTypes...),
	EngineOpEventTypes...,
)

// DeriveWorktreeState maps a worktree's state-defining event (the zero
// Event when it has none) to its state and bucket.
func DeriveWorktreeState(last Event) (state, bucket string) {
	switch last.EventType {
	case EvtWorktreeCreateQueued:
		return StateQueued, BucketUp
	case EvtWorktreeDeleteQueued, EvtWorktreeReapQueued:
		return StateQueued, BucketDown
	case EvtWorktreeCreateStart, EvtWorktreePrepareStart, EvtWorktreeResetStart:
		return StatePreparing, BucketUp
	case EvtWorktreeCreateDeferred:
		return StateDeferred, BucketStable
	case EvtWorktreeCreateDormant:
		return StateDormant, BucketStable
	case EvtWorktreeCreateError, EvtWorktreePrepareError, EvtWorktreeResetError,
		EvtWorktreeDeleteError, EvtWorktreeReapError, EvtDBTeardownError:
		if last.Level == LevelError {
			return StateError, BucketFailed
		}
	case EvtWorktreeDeleteStart, EvtWorktreeReapStart, EvtDBTeardownProgress:
		return StateTeardown, BucketDown
	}
	return StateReady, BucketStable
}

// WorktreeStateEvent picks the event that defines a worktree's state from
// its newest lifecycle-op event and its newest engine-op event.
//
// An engine op only speaks for the worktree once no lifecycle op owns
// it: a finalize queued for a lifecycle slot keeps reading `queued`
// while an engine op that took the worktree's finalize lock before it
// runs and finishes.
func WorktreeStateEvent(latestOp, latestEngineOp Event) Event {
	if opInFlight(latestOp) || latestEngineOp.ID <= latestOp.ID {
		return latestOp
	}
	return latestEngineOp
}

// opInFlight reports whether e opened a lifecycle op that no terminal
// event has closed yet.
func opInFlight(e Event) bool {
	switch e.EventType {
	case EvtWorktreeCreateQueued, EvtWorktreeCreateStart,
		EvtWorktreeDeleteQueued, EvtWorktreeDeleteStart,
		EvtWorktreeReapQueued, EvtWorktreeReapStart:
		return true
	}
	return false
}

// FinalizePhase is the part of a finalize a worktree:create:error
// reports as failed or interrupted.
type FinalizePhase int

const (
	// FinalizeSetup is everything before engine prepare: the copy/link
	// passes, ports, patches and the setup steps. A failure here leaves
	// the worktree's setup incomplete (SetupFailure).
	FinalizeSetup FinalizePhase = iota + 1
	// FinalizeEngines is engine prepare and the hooks after it.
	FinalizeEngines
)

// FinalizePhaseOf is the phase a finalize was in: engines once its
// setup (through the setup steps) finished, setup before.
func FinalizePhaseOf(setupFinished bool) FinalizePhase {
	if setupFinished {
		return FinalizeEngines
	}
	return FinalizeSetup
}

// EventPhase is the phase column a worktree:create:error carries for p.
func (p FinalizePhase) EventPhase() string {
	if p == FinalizeSetup {
		return PhaseSetup
	}
	return ""
}

// FinalizeProgressEventTypes are the events that show how far a
// finalize got: a hook run starting (phase = its trigger) and a
// database's prepare starting.
var FinalizeProgressEventTypes = []string{EvtHooksStart, EvtPrepareStart}

func FailedBeforeEngines(last Event) bool {
	return last.EventType == EvtWorktreeCreateError && last.Level == LevelError &&
		(last.Phase == PhaseSetup || last.Phase == legacyPhaseBeforeEngines)
}

// LatestWorktreeStates returns the state-defining event of every listed
// worktree (absent when it has no lifecycle event at all). Two batched
// queries — the newest lifecycle-op event and the newest engine-op
// event — reconcile per worktree through WorktreeStateEvent.
func (s *Store) LatestWorktreeStates(ctx context.Context, wtIDs []int64) (map[int64]Event, error) {
	ops, err := s.LatestEventPerWorktree(ctx, wtIDs, WorktreeOpEventTypes)
	if err != nil {
		return nil, fmt.Errorf("latest lifecycle op of worktrees %v: %w", wtIDs, err)
	}
	engineOps, err := s.LatestEventPerWorktree(ctx, wtIDs, EngineOpEventTypes)
	if err != nil {
		return nil, fmt.Errorf("latest engine op of worktrees %v: %w", wtIDs, err)
	}
	out := make(map[int64]Event, len(wtIDs))
	for id, op := range ops {
		out[id] = WorktreeStateEvent(op, engineOps[id])
	}
	for id, engineOp := range engineOps {
		if _, ok := ops[id]; !ok {
			out[id] = engineOp
		}
	}
	cleanups, err := s.OutstandingEngineCleanups(ctx, wtIDs)
	if err != nil {
		return nil, err
	}
	for id, teardownError := range cleanups {
		out[id] = EngineCleanupEvent(out[id], teardownError)
	}
	dormant, err := s.DormantWorktrees(ctx, wtIDs)
	if err != nil {
		return nil, err
	}
	for id := range dormant {
		if _, ok := out[id]; !ok {
			out[id] = Event{EventType: EvtWorktreeCreateDormant, Level: LevelInfo}
		}
	}
	return out, nil
}

func (s *Store) LatestWorktreeStateEvent(ctx context.Context, wtID int64) (Event, error) {
	latest, err := s.LatestWorktreeStates(ctx, []int64{wtID})
	if err != nil {
		return Event{}, fmt.Errorf("latest lifecycle event of worktree %d: %w", wtID, err)
	}
	return latest[wtID], nil
}
