package hooks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/setup"
	"github.com/stubbedev/treeman/internal/store"
)

// RunSetupTrigger runs the setup steps that are due for the worktree:
// a step runs when it declares no inputs, its inputs hash changed, or
// an output is missing. Steps that succeeded record the hash computed
// before they ran.
func RunSetupTrigger(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	steps map[string]config.SetupStep,
	wt Worktree,
	inheritedEnv map[string]string,
) (RunOutcome, []int64, error) {
	due, hashes, err := setup.Due(ctx, st, wt.Path, wtID, steps)
	if err != nil {
		return RunOutcome{}, nil, fmt.Errorf("%s: %w", Setup, err)
	}
	return runDueSetup(ctx, st, repoID, wtID, steps, wt, inheritedEnv, due, hashes, nil)
}

// RunSetupTriggerForced runs every configured setup step, ignoring the
// recorded inputs hashes, and records each success again.
func RunSetupTriggerForced(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	steps map[string]config.SetupStep,
	wt Worktree,
	inheritedEnv map[string]string,
) (RunOutcome, []int64, error) {
	due, hashes, err := setup.AllDue(ctx, st, wt.Path, steps)
	if err != nil {
		return RunOutcome{}, nil, fmt.Errorf("%s: %w", Setup, err)
	}
	return runDueSetup(ctx, st, repoID, wtID, steps, wt, inheritedEnv, due, hashes, nil)
}

// SetupStepSeed runs before the setup steps start, once for each step
// that is about to run and with the inputs hash computed for it.
type SetupStepSeed func(ctx context.Context, step, hash string)

// RunSetupTriggerWithSeed is RunSetupTrigger calling seed for each due
// step before any hook starts.
func RunSetupTriggerWithSeed(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	steps map[string]config.SetupStep,
	wt Worktree,
	inheritedEnv map[string]string,
	seed SetupStepSeed,
) (RunOutcome, []int64, error) {
	due, hashes, err := setup.Due(ctx, st, wt.Path, wtID, steps)
	if err != nil {
		return RunOutcome{}, nil, fmt.Errorf("%s: %w", Setup, err)
	}
	return runDueSetup(ctx, st, repoID, wtID, steps, wt, inheritedEnv, due, hashes, seed)
}

// RunSetupTriggerForcedWithSeed is RunSetupTriggerForced calling seed
// for each step before any hook starts.
func RunSetupTriggerForcedWithSeed(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	steps map[string]config.SetupStep,
	wt Worktree,
	inheritedEnv map[string]string,
	seed SetupStepSeed,
) (RunOutcome, []int64, error) {
	due, hashes, err := setup.AllDue(ctx, st, wt.Path, steps)
	if err != nil {
		return RunOutcome{}, nil, fmt.Errorf("%s: %w", Setup, err)
	}
	return runDueSetup(ctx, st, repoID, wtID, steps, wt, inheritedEnv, due, hashes, seed)
}

func runDueSetup(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	steps map[string]config.SetupStep,
	wt Worktree,
	inheritedEnv map[string]string,
	due []string,
	hashes map[string]string,
	seed SetupStepSeed,
) (RunOutcome, []int64, error) {
	if seed != nil {
		for _, name := range due {
			if err := ctx.Err(); err != nil {
				return RunOutcome{}, nil, fmt.Errorf("%s: seed setup steps: %w", Setup, err)
			}
			seed(ctx, name, hashes[name])
		}
	}
	return runSetupSteps(ctx, st, repoID, wtID, steps, due, hashes, wt, inheritedEnv)
}

func runSetupSteps(
	ctx context.Context,
	st *store.Store,
	repoID, wtID int64,
	steps map[string]config.SetupStep,
	due []string,
	hashes map[string]string,
	wt Worktree,
	inheritedEnv map[string]string,
) (RunOutcome, []int64, error) {
	if len(steps) == 0 {
		return RunOutcome{}, nil, nil
	}
	if st == nil {
		return RunOutcome{}, nil, fmt.Errorf("%s: run setup steps: no store", Setup)
	}
	dueSet := make(map[string]struct{}, len(due))
	for _, name := range due {
		dueSet[name] = struct{}{}
	}
	entries := make([]Entry, 0, len(due))
	skipped := make([]string, 0, len(steps)-len(due))
	for _, name := range slices.Sorted(maps.Keys(steps)) {
		if _, ok := dueSet[name]; ok {
			entries = append(entries, Entry{Name: name, Action: steps[name].Action})
		} else {
			skipped = append(skipped, name)
		}
	}
	rec := hookRecord{st: st, repoID: repoID, wtID: wtID}
	return runRecorded(ctx, rec, Setup, entries, skipped,
		func(ctx context.Context) (RunOutcome, error) {
			return RunHooksEntries(ctx, Setup, entries, wt, inheritedEnv, true)
		},
		func(ctx context.Context, out RunOutcome) error {
			return recordSetupSuccesses(ctx, st, wtID, entries, hashes, out)
		})
}

func recordSetupSuccesses(
	ctx context.Context,
	st *store.Store,
	wtID int64,
	entries []Entry,
	hashes map[string]string,
	out RunOutcome,
) error {
	var errs []error
	for i, entry := range entries {
		if i >= len(out.Groups) || out.Groups[i].ExitCode != 0 {
			continue
		}
		hash, ok := hashes[entry.Name]
		if !ok {
			errs = append(errs, fmt.Errorf("setup step %s: no inputs hash was computed before it ran", entry.Name))
			continue
		}
		if err := st.RecordSetupStep(ctx, wtID, entry.Name, hash); err != nil {
			errs = append(errs, fmt.Errorf("setup step %s: %w", entry.Name, err))
		}
	}
	return errors.Join(errs...)
}
