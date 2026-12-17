package store

import (
	"context"
	"fmt"
)

func (s *Store) MarkWorktreeSetUp(ctx context.Context, worktreeID int64) error {
	if _, err := s.DB.ExecContext(ctx,
		"UPDATE worktrees SET setup_at = ? WHERE id = ? AND setup_at IS NULL", nowMillis(), worktreeID); err != nil {
		return fmt.Errorf("mark worktree %d set up: %w", worktreeID, err)
	}
	return nil
}

func (s *Store) WorktreeSetUp(ctx context.Context, worktreeID int64) (bool, error) {
	dormant, err := s.DormantWorktrees(ctx, []int64{worktreeID})
	if err != nil {
		return false, err
	}
	_, isDormant := dormant[worktreeID]
	return !isDormant, nil
}

func (s *Store) WorktreeAtPathSetUp(ctx context.Context, repoRoot, wtRoot string) (bool, error) {
	if wtRoot == repoRoot {
		return true, nil
	}
	row, err := s.LookupActiveWorktreeByPath(ctx, wtRoot)
	if err != nil {
		return false, fmt.Errorf("look up the worktree at %s to read whether it is set up: %w", wtRoot, err)
	}
	if row.ID == 0 {
		return false, nil
	}
	return s.WorktreeSetUp(ctx, row.ID)
}

func (s *Store) DormantWorktrees(ctx context.Context, wtIDs []int64) (map[int64]struct{}, error) {
	dormant := make(map[int64]struct{}, len(wtIDs))
	if len(wtIDs) == 0 {
		return dormant, nil
	}
	args := make([]any, len(wtIDs))
	for i, id := range wtIDs {
		args[i] = id
		dormant[id] = struct{}{}
	}
	//nolint:gosec // only `?` placeholders are concatenated; values are parameterized
	rows, err := s.DB.QueryContext(ctx,
		"SELECT id FROM worktrees WHERE setup_at IS NOT NULL AND id IN ("+placeholders(len(wtIDs))+")", args...)
	if err != nil {
		return nil, fmt.Errorf("read the setup marker of worktrees %v: %w", wtIDs, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan the setup marker of worktrees %v: %w", wtIDs, err)
		}
		delete(dormant, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the setup marker of worktrees %v: %w", wtIDs, err)
	}
	return dormant, nil
}
