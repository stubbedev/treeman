package daemon

import (
	"context"
	"fmt"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/store"
)

type setupIntent int

const (
	setupWhenDue setupIntent = iota
	setupNow
	setupForce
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
	if intent != setupWhenDue {
		return scopeSetup, nil
	}
	setUp, err := st.Store.WorktreeAtPathSetUp(ctx, repoRoot, wtRoot)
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

func setUpAndReady(ctx context.Context, st *State, repoRoot, wtRoot string) (bool, error) {
	setUp, err := st.Store.WorktreeAtPathSetUp(ctx, repoRoot, wtRoot)
	if err != nil || !setUp {
		return false, err
	}
	row, err := st.Store.LookupActiveWorktreeByPath(ctx, wtRoot)
	if err != nil {
		return false, fmt.Errorf("look up the worktree at %s to read its state: %w", wtRoot, err)
	}
	last, err := st.Store.LatestWorktreeStateEvent(ctx, row.ID)
	if err != nil {
		return false, fmt.Errorf("read the state of the worktree at %s: %w", wtRoot, err)
	}
	state, _ := store.DeriveWorktreeState(last)
	return state == store.StateReady, nil
}
