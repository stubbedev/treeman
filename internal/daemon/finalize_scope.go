package daemon

import (
	"context"
	"fmt"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/resolve"
)

type setupIntent int

const (
	setupWhenDue setupIntent = iota
	setupNow
)

type finalizeScope int

const (
	scopeCheckout finalizeScope = iota
	scopeSetup
)

func (s finalizeScope) startMessage() string {
	if s == scopeSetup {
		return "daemon-detached setup + prepare beginning"
	}
	return "daemon-detached checkout finalize beginning"
}

func setupScope(ctx context.Context, st *State, repoRoot, wtRoot string, intent setupIntent) (finalizeScope, error) {
	if intent == setupNow {
		return scopeSetup, nil
	}
	setUp, err := worktreeSetUp(ctx, st, repoRoot, wtRoot)
	if err != nil {
		return scopeCheckout, err
	}
	if setUp {
		return scopeSetup, nil
	}
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return scopeCheckout, fmt.Errorf("load the config of %s to read worktrees.setup: %w", repoRoot, err)
	}
	if cfg.Worktrees.Setup == config.SetupOnCreate {
		return scopeSetup, nil
	}
	return scopeCheckout, nil
}

func worktreeSetUp(ctx context.Context, st *State, repoRoot, wtRoot string) (bool, error) {
	if wtRoot == repoRoot {
		return true, nil
	}
	row, err := st.Store.LookupActiveWorktreeByPath(ctx, wtRoot)
	if err != nil {
		return false, fmt.Errorf("look up the worktree at %s to read whether it is set up: %w", wtRoot, err)
	}
	if row.ID == 0 {
		return false, nil
	}
	setUp, err := st.Store.WorktreeSetUp(ctx, row.ID)
	if err != nil {
		return false, fmt.Errorf("read whether the worktree at %s is set up: %w", wtRoot, err)
	}
	return setUp, nil
}
