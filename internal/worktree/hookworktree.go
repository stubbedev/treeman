package worktree

import (
	"context"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/engine_cleanup"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/store"
)

// HookWorktree is the worktree at wtPath as its hooks see it. cfg is
// already Config.ForMain for the main worktree.
func HookWorktree(
	ctx context.Context,
	st *store.Store,
	cfg *config.Config,
	repoRoot, wtPath string,
	id Identity,
) (hooks.Worktree, error) {
	t := engine_cleanup.Target{RepoRoot: repoRoot, WtPath: wtPath, Slug: id.Slug.Value, WtID: id.WtID, IsMain: id.IsMain}
	return t.HookWorktree(ctx, st, cfg)
}
