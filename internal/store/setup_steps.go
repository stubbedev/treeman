package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// SetupStepHash returns the inputs hash recorded for step in worktreeID,
// or "" when the step has no successful run recorded.
func (s *Store) SetupStepHash(ctx context.Context, worktreeID int64, step string) (string, error) {
	var hash string
	err := s.DB.QueryRowContext(ctx,
		`SELECT inputs_hash FROM setup_steps WHERE worktree_id = ? AND step = ?`,
		worktreeID, step).Scan(&hash)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read the recorded setup step %s of worktree %d: %w", step, worktreeID, err)
	default:
		return hash, nil
	}
}

// SetupStepHashes returns the recorded inputs hash of every setup step
// of worktreeID, keyed by step name.
func (s *Store) SetupStepHashes(ctx context.Context, worktreeID int64) (map[string]string, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT step, inputs_hash FROM setup_steps WHERE worktree_id = ?`, worktreeID)
	if err != nil {
		return nil, fmt.Errorf("read the recorded setup steps of worktree %d: %w", worktreeID, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var step, hash string
		if err := rows.Scan(&step, &hash); err != nil {
			return nil, fmt.Errorf("scan a recorded setup step of worktree %d: %w", worktreeID, err)
		}
		out[step] = hash
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the recorded setup steps of worktree %d: %w", worktreeID, err)
	}
	return out, nil
}

// RecordSetupStep records that step last succeeded in worktreeID with
// the inputs hash computed before it ran.
func (s *Store) RecordSetupStep(ctx context.Context, worktreeID int64, step, hash string) error {
	_, err := s.DB.ExecContext(ctx, `
		INSERT INTO setup_steps(worktree_id, step, inputs_hash, ran_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(worktree_id, step) DO UPDATE SET
			inputs_hash = excluded.inputs_hash,
			ran_at      = excluded.ran_at`,
		worktreeID, step, hash, nowMillis())
	if err != nil {
		return fmt.Errorf("record the setup step %s of worktree %d: %w", step, worktreeID, err)
	}
	return nil
}

// ClearSetupSteps drops every recorded setup step of worktreeID.
func (s *Store) ClearSetupSteps(ctx context.Context, worktreeID int64) error {
	if _, err := s.DB.ExecContext(ctx,
		`DELETE FROM setup_steps WHERE worktree_id = ?`, worktreeID); err != nil {
		return fmt.Errorf("clear the setup steps of worktree %d: %w", worktreeID, err)
	}
	return nil
}

// SetupStepDonors returns the active, set-up worktrees of repoID that
// have a recorded row for step, exact matches of hash first and then by
// last_visited_at descending. Served by the setup_steps primary key and
// idx_worktrees_repo_visited.
const setupStepDonorsQuery = `
		SELECT w.id, w.repo_id, w.path, w.slug, COALESCE(w.branch, ''),
		       COALESCE(w.admin_dir, ''), w.is_main, COALESCE(w.last_visited_at, 0),
		       s.inputs_hash
		FROM worktrees w INDEXED BY idx_worktrees_repo_visited
		JOIN setup_steps s ON s.worktree_id = w.id AND s.step = ?
		WHERE w.repo_id = ? AND w.deleted_at IS NULL AND w.setup_at IS NOT NULL
		ORDER BY CASE WHEN s.inputs_hash = ? THEN 0 ELSE 1 END,
		         w.last_visited_at DESC, w.id DESC`

func (s *Store) SetupStepDonors(ctx context.Context, repoID int64, step, hash string) ([]WorktreeRow, error) {
	rows, err := s.DB.QueryContext(ctx, setupStepDonorsQuery, step, repoID, hash)
	if err != nil {
		return nil, fmt.Errorf("list donor worktrees for setup step %s of repo %d: %w", step, repoID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []WorktreeRow
	for rows.Next() {
		var w WorktreeRow
		if err := rows.Scan(
			&w.ID,
			&w.RepoID,
			&w.Path,
			&w.Slug,
			&w.Branch,
			&w.AdminDir,
			&w.IsMain,
			&w.LastVisitedMs,
			&w.InputsHash,
		); err != nil {
			return nil, fmt.Errorf("scan a donor worktree for setup step %s of repo %d: %w", step, repoID, err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list donor worktrees for setup step %s of repo %d: %w", step, repoID, err)
	}
	return out, nil
}
