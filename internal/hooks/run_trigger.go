package hooks

import (
	"context"
	"errors"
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
	return runRecorded(ctx, hookRecord{st: st, repoID: repoID, wtID: wtID}, trigger, entries, nil,
		func(ctx context.Context) (RunOutcome, error) {
			return RunHooksEntries(ctx, trigger, entries, wt, inheritedEnv, true)
		}, nil)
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
	return runRecorded(ctx, hookRecord{st: st, repoID: repoID, wtID: wtID}, trigger, entries, nil,
		func(ctx context.Context) (RunOutcome, error) {
			return RunHooksOrphanEntries(ctx, trigger, entries, wt, logDir, inheritedEnv, true)
		}, nil)
}

type hookRecord struct {
	st           *store.Store
	repoID, wtID int64
}

func runRecorded(
	ctx context.Context,
	rec hookRecord,
	trigger Trigger,
	entries []Entry,
	skipped []string,
	runGroups func(context.Context) (RunOutcome, error),
	after func(context.Context, RunOutcome) error,
) (RunOutcome, []int64, error) {
	if len(entries) == 0 && len(skipped) == 0 {
		return RunOutcome{}, nil, nil
	}
	started := emitHookStart(ctx, rec.st, rec.repoID, rec.wtID, trigger, len(entries), skipped)
	out, runErr := runGroups(ctx)
	var afterErr error
	if after != nil {
		afterErr = after(ctx, out)
	}
	runIDs := PersistOutcome(ctx, rec.st, rec.repoID, rec.wtID, trigger, started, time.Now().UnixMilli(), out)
	if runErr != nil {
		return out, runIDs, errors.Join(runErr, afterErr)
	}
	return out, runIDs, errors.Join(FirstFailureError(trigger, out, runIDs), afterErr)
}
