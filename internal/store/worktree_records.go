package store

import (
	"context"
	"fmt"
)

// WorktreeRecord is a worktree row with its repo's path and the times
// the registry keeps for it, in unix ms (0 when never).
type WorktreeRecord struct {
	ID          int64
	RepoPath    string
	Path        string
	Slug        string
	Branch      string
	IsMain      bool
	CreatedAtMs int64
	SetupAtMs   int64
	VisitedAtMs int64
}

// WorktreeRecords returns the record of every listed worktree id that
// exists, keyed by id: one query over the primary key.
func (s *Store) WorktreeRecords(ctx context.Context, ids []int64) (map[int64]WorktreeRecord, error) {
	out := make(map[int64]WorktreeRecord, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	//nolint:gosec // only `?` placeholders are concatenated; values are parameterized
	rows, err := s.DB.QueryContext(ctx, `
		SELECT w.id, r.path, w.path, w.slug, COALESCE(w.branch, ''), w.is_main,
		       w.created_at, COALESCE(w.setup_at, 0), COALESCE(w.last_visited_at, 0)
		FROM worktrees w JOIN repos r ON r.id = w.repo_id
		WHERE w.id IN (`+placeholders(len(ids))+`)`, int64Args(ids)...)
	if err != nil {
		return nil, fmt.Errorf("read the records of worktrees %v: %w", ids, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r WorktreeRecord
		if err := rows.Scan(&r.ID, &r.RepoPath, &r.Path, &r.Slug, &r.Branch, &r.IsMain,
			&r.CreatedAtMs, &r.SetupAtMs, &r.VisitedAtMs); err != nil {
			return nil, fmt.Errorf("scan the records of worktrees %v: %w", ids, err)
		}
		out[r.ID] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the records of worktrees %v: %w", ids, err)
	}
	return out, nil
}

// WorktreePortsOf returns the slot→port map of every listed worktree,
// an empty map for one without ports: one query over
// idx_worktree_ports_one_per_slot.
func (s *Store) WorktreePortsOf(ctx context.Context, ids []int64) (map[int64]map[string]uint16, error) {
	out := make(map[int64]map[string]uint16, len(ids))
	for _, id := range ids {
		out[id] = map[string]uint16{}
	}
	if len(ids) == 0 {
		return out, nil
	}
	//nolint:gosec // only `?` placeholders are concatenated; values are parameterized
	rows, err := s.DB.QueryContext(ctx,
		`SELECT worktree_id, name, port FROM worktree_ports WHERE worktree_id IN (`+placeholders(len(ids))+`)`,
		int64Args(ids)...)
	if err != nil {
		return nil, fmt.Errorf("read the ports of worktrees %v: %w", ids, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id   int64
			name string
			port uint16
		)
		if err := rows.Scan(&id, &name, &port); err != nil {
			return nil, fmt.Errorf("scan the ports of worktrees %v: %w", ids, err)
		}
		out[id][name] = port
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the ports of worktrees %v: %w", ids, err)
	}
	return out, nil
}

func int64Args(ids []int64) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}
