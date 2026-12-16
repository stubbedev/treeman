package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/stubbedev/treeman/internal/engine"
)

// The branch_durables table records every branch_scoped durable copy (the
// per-branch preserved namespace a swap captures). See the
// 0012_branch_durables migration for the full rationale — in short, it makes
// the durable pool enumerable so an orphan sweep can drop durables whose
// branch is gone, which the one-way-hash forward reaper structurally cannot.

// BranchDurableRow is one tracked branch_scoped durable copy.
type BranchDurableRow struct {
	RepoID      int64
	WorktreeID  int64 // 0 when the owning worktree row was deleted (FK SET NULL)
	Engine      string
	DBKey       string // the active namespace this durable was captured from
	Branch      string
	DurableName string
	CreatedAt   int64
	LastUsedAt  int64
	MigratedFP  string
}

// RecordBranchDurable upserts the tracking row for a durable copy captured at
// `DurableName`. Engine is canonicalised on write to match the snapshots-table
// convention so downstream readers see the canonical Family label regardless
// of which alias the config used. Called after every successful Capture.
func (s *Store) RecordBranchDurable(ctx context.Context, r BranchDurableRow, connection string) error {
	if fam, ok := engine.Canonical(r.Engine); ok {
		r.Engine = string(fam)
	}
	now := nowMillis()
	if r.CreatedAt == 0 {
		r.CreatedAt = now
	}
	r.LastUsedAt = now
	var wtID any
	if r.WorktreeID > 0 {
		wtID = r.WorktreeID
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin recording the %s durable %s: %w", r.Engine, r.DurableName, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO branch_durables(repo_id, worktree_id, engine, db_key, branch,
		                            durable_name, created_at, last_used_at, migrated_fp)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo_id, durable_name) DO UPDATE SET
			worktree_id  = excluded.worktree_id,
			engine       = excluded.engine,
			db_key       = excluded.db_key,
			branch       = excluded.branch,
			last_used_at = excluded.last_used_at,
			migrated_fp  = excluded.migrated_fp`,
		r.RepoID, wtID, r.Engine, r.DBKey, r.Branch,
		r.DurableName, r.CreatedAt, r.LastUsedAt,
		sql.NullString{String: r.MigratedFP, Valid: r.MigratedFP != ""}); err != nil {
		return fmt.Errorf("record the %s durable %s: %w", r.Engine, r.DurableName, err)
	}
	if err := clearPending(ctx, tx, PendingCreate{
		Kind: PendingDurable, Engine: engine.Family(r.Engine), Connection: connection, Name: r.DurableName,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit the %s durable %s: %w", r.Engine, r.DurableName, err)
	}
	return nil
}

// DeleteBranchDurable removes the tracking row for one durable, by name.
// Called after the engine-side durable is dropped (reset, reap). Idempotent.
func (s *Store) DeleteBranchDurable(ctx context.Context, repoID int64, durableName string) error {
	_, err := s.DB.ExecContext(ctx,
		`DELETE FROM branch_durables WHERE repo_id = ? AND durable_name = ?`,
		repoID, durableName)
	return err
}

func (s *Store) BranchDurableMigratedFP(ctx context.Context, repoID int64, durableName string) (string, bool, error) {
	var fp sql.NullString
	err := s.DB.QueryRowContext(ctx,
		`SELECT migrated_fp FROM branch_durables WHERE repo_id = ? AND durable_name = ?`,
		repoID, durableName).Scan(&fp)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("read the migrated fingerprint of durable %s in repo %d: %w", durableName, repoID, err)
	default:
		return fp.String, fp.Valid, nil
	}
}

// ListAllDurableNamesByEngine returns the set of durable_name values across
// EVERY repo for the given engine (canonicalised to match the write-side
// convention). The ES orphan reconcile uses it as its keep-set without per-repo
// scoping: a treeman ES cluster can be shared by several repos, and an index
// family is an orphan only if NO repo tracks it — so building the keep-set
// repo-wide is what stops one repo's sweep from dropping another repo's durable.
func (s *Store) ListAllDurableNamesByEngine(ctx context.Context, eng string) (map[string]struct{}, error) {
	if fam, ok := engine.Canonical(eng); ok {
		eng = string(fam)
	}
	out := map[string]struct{}{}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT durable_name FROM branch_durables WHERE engine = ?`, eng)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = struct{}{}
	}
	return out, rows.Err()
}

// ListBranchDurables returns every tracked durable for a repo, ordered by
// branch then durable_name for stable output. Empty (not nil) when none, so
// callers can range without a nil check. repoID 0 returns empty (guards
// against dropping rows that predate repo_id being populated).
func (s *Store) ListBranchDurables(ctx context.Context, repoID int64) ([]BranchDurableRow, error) {
	out := []BranchDurableRow{}
	if repoID == 0 {
		return out, nil
	}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT repo_id, COALESCE(worktree_id, 0), engine, db_key, branch,
		       durable_name, created_at, last_used_at, COALESCE(migrated_fp, '')
		FROM branch_durables WHERE repo_id = ? ORDER BY branch, durable_name`, repoID)
	if err != nil {
		return nil, err
	}
	return scanBranchDurables(rows, out)
}

// TouchBranchDurable marks a durable as used now, so the age sweep
// keeps a base-branch durable that keeps seeding child branches.
// Idempotent; a durable with no tracking row is left alone.
func (s *Store) TouchBranchDurable(ctx context.Context, repoID int64, durableName string) error {
	_, err := s.DB.ExecContext(ctx,
		`UPDATE branch_durables SET last_used_at = ? WHERE repo_id = ? AND durable_name = ?`,
		nowMillis(), repoID, durableName)
	return err
}

// ListBranchDurablesUnusedSince returns repoID's durables last used
// before cutoffMs, oldest first. A durable that a worktree's active
// namespace currently mirrors (an active_branch_db marker for the same
// db_key and branch) is left out: the next branch switch may skip its
// capture because the durable exists, so dropping it would lose that
// branch's data.
func (s *Store) ListBranchDurablesUnusedSince(ctx context.Context, repoID, cutoffMs int64) ([]BranchDurableRow, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT d.repo_id, COALESCE(d.worktree_id, 0), d.engine, d.db_key, d.branch,
		       d.durable_name, d.created_at, d.last_used_at, COALESCE(d.migrated_fp, '')
		FROM branch_durables d
		WHERE d.repo_id = ? AND d.last_used_at < ?
		  AND NOT EXISTS (
			SELECT 1 FROM active_branch_db a
			WHERE a.repo_id = d.repo_id AND a.db_key = d.db_key AND a.branch = d.branch)
		ORDER BY d.last_used_at, d.durable_name`, repoID, cutoffMs)
	if err != nil {
		return nil, err
	}
	return scanBranchDurables(rows, nil)
}

// scanBranchDurables appends every row of a query selecting the
// branch_durables columns in BranchDurableRow order, and closes rows.
func scanBranchDurables(rows *sql.Rows, out []BranchDurableRow) ([]BranchDurableRow, error) {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r BranchDurableRow
		if err := rows.Scan(&r.RepoID, &r.WorktreeID, &r.Engine, &r.DBKey,
			&r.Branch, &r.DurableName, &r.CreatedAt, &r.LastUsedAt, &r.MigratedFP); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
