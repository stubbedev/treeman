package hooks

import (
	"context"
	"fmt"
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
	if len(actions) == 0 {
		return RunOutcome{}, nil, nil
	}
	started := EmitHookStart(ctx, st, repoID, wtID, trigger, len(actions))
	out, err := RunHooks(ctx, trigger, actions, repoRoot, worktreePath, slug, isMain, inheritedEnv, true)
	runIDs := PersistOutcome(ctx, st, repoID, wtID, trigger, started, time.Now().UnixMilli(), out)
	if err != nil {
		return out, runIDs, fmt.Errorf("%s: %w", trigger, err)
	}
	return out, runIDs, FirstFailureError(trigger, out, runIDs)
}
