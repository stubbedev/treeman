package store

import (
	"context"
	"fmt"
)

// CatchUpCleanup is a linked worktree whose private stores may still
// have copies the removed catch-up built on the shared server.
type CatchUpCleanup struct {
	WorktreeID   int64
	RepoID       int64
	RepoPath     string
	WorktreePath string
	Slug         string
	Deleted      bool
}

// CatchUpCleanups lists the queued worktrees, ordered by id.
func (s *Store) CatchUpCleanups(ctx context.Context) ([]CatchUpCleanup, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT w.id, w.repo_id, r.path, w.path, w.slug, w.deleted_at IS NOT NULL
		FROM catch_up_cleanup q
		JOIN worktrees w ON w.id = q.worktree_id
		JOIN repos r ON r.id = w.repo_id
		ORDER BY w.id`)
	if err != nil {
		return nil, fmt.Errorf("list the worktrees awaiting the catch-up cleanup: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []CatchUpCleanup
	for rows.Next() {
		var c CatchUpCleanup
		if err := rows.Scan(&c.WorktreeID, &c.RepoID, &c.RepoPath, &c.WorktreePath, &c.Slug, &c.Deleted); err != nil {
			return nil, fmt.Errorf("read a worktree awaiting the catch-up cleanup: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the worktrees awaiting the catch-up cleanup: %w", err)
	}
	return out, nil
}

// FinishCatchUpCleanup dequeues worktreeID once its cleanup succeeded.
func (s *Store) FinishCatchUpCleanup(ctx context.Context, worktreeID int64) error {
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM catch_up_cleanup WHERE worktree_id = ?`, worktreeID); err != nil {
		return fmt.Errorf("dequeue worktree %d from the catch-up cleanup: %w", worktreeID, err)
	}
	return nil
}
