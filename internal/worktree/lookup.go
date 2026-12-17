package worktree

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/store"
)

func IsMatchingExistingWorktree(ctx context.Context, repoRoot, wtPath, branch string) (bool, error) {
	if !git_env.IsLinkedWorktree(wtPath) {
		return false, nil
	}
	if current := git_env.DetectBranch(ctx, wtPath); current != branch {
		return false, nil
	}
	st, err := openSharedDefaultStore(ctx)
	if err != nil {
		return false, err
	}
	var n int
	err = st.DB.QueryRowContext(ctx,
		`SELECT 1 FROM worktrees w JOIN repos r ON r.id = w.repo_id
		 WHERE r.path = ? COLLATE NOCASE AND w.path = ? COLLATE NOCASE AND w.deleted_at IS NULL`,
		repoRoot, wtPath).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check the registry for worktree %s: %w", wtPath, err)
	}
	return true, nil
}

func openSharedDefaultStore(ctx context.Context) (*store.Store, error) {
	dbPath, err := store.DefaultDBPath()
	if err != nil {
		return nil, fmt.Errorf("resolve the treeman store path: %w", err)
	}
	st, err := store.OpenShared(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("open the treeman store at %s: %w", dbPath, err)
	}
	return st, nil
}
