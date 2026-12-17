package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/store"
)

// RemovableRepo is the registry id of repoPath for `registry remove`. It
// fails with a not-found error when the repo is not enrolled and, unless
// force, with a conflict error while any of its worktrees is active, so
// a routine removal does not silently orphan running services.
func RemovableRepo(ctx context.Context, st *store.Store, repoPath string, force bool) (int64, error) {
	repoID, err := st.LookupRepoID(ctx, repoPath)
	if err != nil {
		return 0, fmt.Errorf("look up the registry id of %s: %w", repoPath, err)
	}
	if repoID == 0 {
		return 0, cli_err.Classify(cli_err.KindNotFound, fmt.Errorf("repo not enrolled: %s", repoPath))
	}
	if force {
		return repoID, nil
	}
	n, err := st.CountActiveWorktreesForRepo(ctx, repoID)
	if err != nil {
		return 0, fmt.Errorf("count the active worktrees of %s: %w", repoPath, err)
	}
	if n > 0 {
		return 0, cli_err.Classify(cli_err.KindConflict, fmt.Errorf(
			"repo has %d active worktree(s); run `treeman worktree delete` first or re-run with --force", n))
	}
	return repoID, nil
}

// removeRepoFromRegistry tears down every live watcher attached to
// `repoPath`, then deletes the repo row and its child rows (worktrees,
// events, snapshots, hook_runs) from SQLite.
//
// External resources (per-worktree databases, on-disk worktree dirs,
// dump caches) are deliberately untouched — `registry remove` is the
// "stop tracking" operation, not the destructive teardown. Callers
// who want everything purged run `treeman worktree delete --all` first.
//
// RemovableRepo decides whether the repo may be removed.
func removeRepoFromRegistry(ctx context.Context, st *State, repoPath string, force bool) error {
	if repoPath == "" {
		return errors.New("repo_remove: empty repo_path")
	}
	repoID, err := RemovableRepo(ctx, st.Store, repoPath, force)
	if err != nil {
		return err
	}

	// Stop watchers BEFORE deleting rows. A live watcher
	// holds a transaction against the source DB; a wt fsnotify
	// watcher could fire a finalize that would EnsureRepo the row
	// straight back into existence and race the DELETE.
	st.UnregisterWatcher(repoPath)
	st.UnregisterLifecycleWatcher(repoPath)

	wts, err := st.Store.ListActiveWorktrees(ctx)
	if err == nil {
		for _, wt := range wts {
			if wt.RepoPath != repoPath {
				continue
			}
			st.UnregisterWtWatcher(wt.WorktreePath)
		}
	}
	if st.ConfigReloader != nil {
		st.ConfigReloader.RemoveRepo(repoPath)
	}

	if err := st.Store.RemoveRepo(ctx, repoID); err != nil {
		return fmt.Errorf("remove repo: %w", err)
	}
	slog.Info("repo removed from registry", "repo", repoPath, "id", repoID, "force", force)
	_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtRegistryRemove,
		"repo removed from registry", 0, 0, "", 0,
		map[string]string{"repo": repoPath, "force": strconv.FormatBool(force)})
	return nil
}
