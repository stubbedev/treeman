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
	repoRoot, worktreePath, slug string,
	isMain bool,
	inheritedEnv map[string]string,
) (RunOutcome, []int64, error) {
	return runRecorded(ctx, hookRecord{st: st, repoID: repoID, wtID: wtID}, trigger, len(actions),
		func(ctx context.Context) (RunOutcome, error) {
			return RunHooks(ctx, trigger, actions, repoRoot, worktreePath, slug, isMain, inheritedEnv, true)
		})
}

func RunOrphanTrigger(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	trigger Trigger,
	actions []config.Action,
	repoRoot, worktreePath, slug, logDir string,
	isMain bool,
	inheritedEnv map[string]string,
) (RunOutcome, []int64, error) {
	return runRecorded(ctx, hookRecord{st: st, repoID: repoID, wtID: wtID}, trigger, len(actions),
		func(ctx context.Context) (RunOutcome, error) {
			return RunHooksOrphan(ctx, trigger, actions, repoRoot, worktreePath, slug, logDir, isMain, inheritedEnv, true)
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
