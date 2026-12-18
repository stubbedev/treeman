package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// EngineCleanupPending is the teardown_error of a deleted worktree whose
// engine cleanup has not run yet: its namespaces may still exist and its
// deleted hooks have not run. A teardown records it before
// the checkout goes, so a cleanup cut off by a crash or a shutdown stays
// in the retry queue.
const EngineCleanupPending = "engine cleanup pending"

// PendingTeardown is a deleted worktree whose engine cleanup is still
// outstanding: it has not run yet, or it failed and has not succeeded
// since.
type PendingTeardown struct {
	WorktreeID int64
	RepoID     int64
	Path       string
	Slug       string
	IsMain     bool
	Error      string
}

// HooksOwed reports whether the worktree's deleted hooks
// have yet to run: no cleanup attempt has finished since its checkout
// was removed.
func (p PendingTeardown) HooksOwed() bool {
	return p.Error == EngineCleanupPending
}

// SetTeardownError records that dropping the worktree's databases
// failed with msg, queueing the worktree for the daemon's retry sweep.
func (s *Store) SetTeardownError(ctx context.Context, worktreeID int64, msg string) error {
	_, err := s.DB.ExecContext(ctx,
		"UPDATE worktrees SET teardown_error = ? WHERE id = ?", msg, worktreeID)
	return err
}

// MarkEngineCleanupPending records that the worktree's engine cleanup
// is owed, before its checkout is removed.
func (s *Store) MarkEngineCleanupPending(ctx context.Context, worktreeID int64) error {
	if err := s.SetTeardownError(ctx, worktreeID, EngineCleanupPending); err != nil {
		return fmt.Errorf("mark the engine cleanup of worktree %d pending: %w", worktreeID, err)
	}
	return nil
}

// ClearTeardownError marks the worktree's database teardown as done.
func (s *Store) ClearTeardownError(ctx context.Context, worktreeID int64) error {
	_, err := s.DB.ExecContext(ctx,
		"UPDATE worktrees SET teardown_error = NULL WHERE id = ? AND teardown_error IS NOT NULL", worktreeID)
	return err
}

// TeardownPending reports whether the worktree's engine cleanup is
// still outstanding.
func (s *Store) TeardownPending(ctx context.Context, worktreeID int64) (bool, error) {
	var pending bool
	err := s.DB.QueryRowContext(ctx,
		"SELECT teardown_error IS NOT NULL FROM worktrees WHERE id = ?", worktreeID).Scan(&pending)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read the pending engine cleanup of worktree %d: no such worktree", worktreeID)
	}
	if err != nil {
		return false, fmt.Errorf("read the pending engine cleanup of worktree %d: %w", worktreeID, err)
	}
	return pending, nil
}

// ListedWorktree is a SQL predicate over worktrees aliased w that holds
// for a live worktree and for a deleted one whose engine cleanup is
// still outstanding, so status lists a teardown until its databases
// are dropped. Its first term matches idx_worktrees_listed_page.
var ListedWorktree = `(w.deleted_at IS NULL OR w.teardown_error IS NOT NULL)
		AND (w.deleted_at IS NULL OR NOT ` + liveSlugHolder("w.repo_id", "w.slug") + `)`

// OutstandingEngineCleanups returns the teardown_error of every listed
// worktree that is deleted with its engine cleanup still outstanding.
func (s *Store) OutstandingEngineCleanups(ctx context.Context, wtIDs []int64) (map[int64]string, error) {
	out := map[int64]string{}
	if len(wtIDs) == 0 {
		return out, nil
	}
	//nolint:gosec // only `?` placeholders are concatenated; values are parameterized
	rows, err := s.DB.QueryContext(ctx,
		"SELECT id, teardown_error FROM worktrees WHERE deleted_at IS NOT NULL AND teardown_error IS NOT NULL AND id IN ("+
			placeholders(len(wtIDs))+")", int64Args(wtIDs)...)
	if err != nil {
		return nil, fmt.Errorf("read the outstanding engine cleanups of worktrees %v: %w", wtIDs, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id  int64
			msg string
		)
		if err := rows.Scan(&id, &msg); err != nil {
			return nil, fmt.Errorf("scan the outstanding engine cleanups of worktrees %v: %w", wtIDs, err)
		}
		out[id] = msg
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the outstanding engine cleanups of worktrees %v: %w", wtIDs, err)
	}
	return out, nil
}

// EngineCleanupEvent is the state-defining event of a deleted worktree
// whose engine cleanup is outstanding with teardownError: still running
// while it is EngineCleanupPending, failed otherwise. teardownOp is the
// worktree's newest lifecycle-op event, whose time it keeps.
func EngineCleanupEvent(teardownOp Event, teardownError string) Event {
	if teardownError == EngineCleanupPending {
		return Event{EventType: EvtDBTeardownProgress, Level: LevelInfo, Ts: teardownOp.Ts, Message: teardownError}
	}
	return Event{EventType: EvtDBTeardownError, Level: LevelError, Ts: teardownOp.Ts, Message: teardownError}
}

// liveSlugHolder is a SQL predicate fragment that holds when a live
// worktree of the repo at repoIDExpr has the slug at slugExpr. Its
// namespaces are that worktree's, so no cleanup may drop them.
func liveSlugHolder(repoIDExpr, slugExpr string) string {
	return `EXISTS (
			SELECT 1 FROM worktrees l
			WHERE l.slug = ` + slugExpr + ` AND l.repo_id = ` + repoIDExpr + ` AND l.deleted_at IS NULL)`
}

// SlugHeldByLiveWorktree reports whether a live worktree of repoID has
// slug.
func (s *Store) SlugHeldByLiveWorktree(ctx context.Context, repoID int64, slug string) (bool, error) {
	var held bool
	if err := s.DB.QueryRowContext(ctx, "SELECT "+liveSlugHolder("?", "?"), slug, repoID).Scan(&held); err != nil {
		return false, fmt.Errorf("check whether a live worktree of repo %d has slug %s: %w", repoID, slug, err)
	}
	return held, nil
}

// ListPendingTeardowns returns repoID's deleted worktrees whose
// engine cleanup is still outstanding, oldest first. A worktree
// whose slug a live worktree has since taken is left out: its
// namespaces belong to the live one now, and dropping them would wipe
// its data.
func (s *Store) ListPendingTeardowns(ctx context.Context, repoID int64) ([]PendingTeardown, error) {
	//nolint:gosec // only compile-time column names are concatenated; values are parameterized
	rows, err := s.DB.QueryContext(ctx, `
		SELECT w.id, w.repo_id, w.path, w.slug, w.is_main, w.teardown_error
		FROM worktrees w
		WHERE w.repo_id = ? AND w.teardown_error IS NOT NULL AND w.deleted_at IS NOT NULL
		  AND NOT `+liveSlugHolder("w.repo_id", "w.slug")+`
		ORDER BY w.id`, repoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PendingTeardown
	for rows.Next() {
		var p PendingTeardown
		if err := rows.Scan(&p.WorktreeID, &p.RepoID, &p.Path, &p.Slug, &p.IsMain, &p.Error); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
