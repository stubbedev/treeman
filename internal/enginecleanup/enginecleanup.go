// Package enginecleanup runs the engine half of a set-up worktree's
// teardown once its checkout is gone: dropping its namespaces, then its
// delete-after-engines hooks from the repo root.
package enginecleanup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/store"
)

// Target is a worktree whose engines a cleanup clears.
type Target struct {
	RepoRoot, WtPath, Slug string
	RepoID, WtID           int64
	IsMain                 bool
	Env                    map[string]string
	// HooksOwed is set while the worktree's delete-after-engines hooks
	// have not run: no cleanup attempt has finished since its checkout
	// was removed.
	HooksOwed bool
}

// Due reports whether removing a set-up worktree under cfg leaves an
// engine cleanup behind.
func Due(cfg *config.Config) bool {
	return len(cfg.Stores) > 0 || len(hooks.DeleteAfterEngines.Actions(&cfg.Hooks)) > 0
}

// RunOrphanHooks runs trigger's actions for t with the repo root as cwd
// and their logs under XDG_STATE_HOME, as for a worktree whose checkout
// is gone.
func RunOrphanHooks(ctx context.Context, st *store.Store, h *config.HooksConfig, trigger hooks.Trigger, t Target) error {
	_, _, err := hooks.RunOrphanTrigger(ctx, st, t.RepoID, t.WtID, trigger, trigger.Actions(h),
		t.RepoRoot, t.WtPath, t.Slug, hooks.OrphanLogDir(t.RepoRoot, t.Slug), t.IsMain, t.Env)
	return err
}

// Drop drops a worktree's namespaces, leaving the outcome to Run.
type Drop func(ctx context.Context) error

// Run drops t's namespaces with drop, then, when t.HooksOwed, runs its
// delete-after-engines hooks, and only then records the outcome on the
// row: no pending error on success, the drop's failure for the retry
// sweep otherwise. Until then the row reads pending, so a caller that
// waits for the cleanup also waits for the hooks. A failed drop still
// runs the hooks; a failing hook is recorded with its run and logged.
// An interrupted run records nothing, so the row keeps its pending
// error and, when they were owed, the retry runs the hooks.
func Run(ctx context.Context, st *store.Store, cfg *config.Config, t Target, drop Drop) error {
	dropErr := drop(ctx)
	if ctx.Err() == nil && t.HooksOwed {
		if err := RunOrphanHooks(ctx, st, &cfg.Hooks, hooks.DeleteAfterEngines, t); err != nil {
			slog.Warn("engine cleanup: delete-after-engines hooks failed", "wt", t.WtPath, "err", err)
		}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("engine cleanup of %s interrupted: %w", t.WtPath, errors.Join(context.Cause(ctx), dropErr))
	}
	return errors.Join(dropErr, prepare.RecordTeardownOutcome(ctx, st, t.WtID, dropErr))
}
