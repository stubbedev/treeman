package hooks

import (
	"context"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/store"
)

func RunTrigger(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	trigger Trigger,
	actions []config.Action,
	wt Worktree,
	inheritedEnv map[string]string,
) (RunOutcome, []int64, error) {
	return RunTriggerEntries(ctx, st, repoID, wtID, trigger, namedEntries(actions), wt, inheritedEnv)
}

func RunTriggerEntries(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	trigger Trigger,
	entries []Entry,
	wt Worktree,
	inheritedEnv map[string]string,
) (RunOutcome, []int64, error) {
	return runRecorded(ctx, hookRecord{st: st, repoID: repoID, wtID: wtID}, trigger, len(entries),
		func(ctx context.Context) (RunOutcome, error) {
			return RunHooksEntries(ctx, trigger, entries, wt, inheritedEnv, true)
		})
}

func RunOrphanTrigger(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	trigger Trigger,
	actions []config.Action,
	wt Worktree,
	logDir string,
	inheritedEnv map[string]string,
) (RunOutcome, []int64, error) {
	return RunOrphanTriggerEntries(ctx, st, repoID, wtID, trigger, namedEntries(actions), wt, logDir, inheritedEnv)
}

func RunOrphanTriggerEntries(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	trigger Trigger,
	entries []Entry,
	wt Worktree,
	logDir string,
	inheritedEnv map[string]string,
) (RunOutcome, []int64, error) {
	return runRecorded(ctx, hookRecord{st: st, repoID: repoID, wtID: wtID}, trigger, len(entries),
		func(ctx context.Context) (RunOutcome, error) {
			return RunHooksOrphanEntries(ctx, trigger, entries, wt, logDir, inheritedEnv, true)
		})
}

type hookRecord struct {
	st           *store.Store
	repoID, wtID int64
}

func runRecorded(
	ctx context.Context,
	rec hookRecord,
	trigger Trigger,
	actionCount int,
	runGroups func(context.Context) (RunOutcome, error),
) (RunOutcome, []int64, error) {
	if actionCount == 0 {
		return RunOutcome{}, nil, nil
	}
	started := EmitHookStart(ctx, rec.st, rec.repoID, rec.wtID, trigger, actionCount)
	out, err := runGroups(ctx)
	runIDs := PersistOutcome(ctx, rec.st, rec.repoID, rec.wtID, trigger, started, time.Now().UnixMilli(), out)
	if err != nil {
		return out, runIDs, err
	}
	return out, runIDs, FirstFailureError(trigger, out, runIDs)
}
