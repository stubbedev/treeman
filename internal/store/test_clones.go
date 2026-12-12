package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/stubbedev/treeman/internal/engine"
)

type CloneOwner struct {
	Engine     engine.Family
	Connection string
	Source     string
}

func (s *Store) RecordTestClones(ctx context.Context, o CloneOwner, names []string) error {
	if len(names) == 0 {
		return nil
	}
	values := strings.TrimSuffix(strings.Repeat("(?, ?, ?, ?, ?),", len(names)), ",")
	at := nowMillis()
	args := make([]any, 0, 5*len(names))
	for _, n := range names {
		args = append(args, o.Engine, o.Connection, o.Source, n, at)
	}
	//nolint:gosec // only `?` placeholders are concatenated; values are parameterized
	q := `INSERT INTO test_clones(engine, connection, source, name, created_at) VALUES ` + values + `
		ON CONFLICT(engine, connection, source, name) DO NOTHING`
	if _, err := s.DB.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("record the %s test clones of %s: %w", o.Engine, o.Source, err)
	}
	return nil
}

const listTestClonesSQL = `
	SELECT name FROM test_clones
	WHERE engine = ? AND connection = ? AND source = ? AND name > ?
	ORDER BY name
	LIMIT ?`

func (s *Store) ListTestClones(ctx context.Context, o CloneOwner, after string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("list the %s test clones of %s: page size %d is not positive", o.Engine, o.Source, limit)
	}
	rows, err := s.DB.QueryContext(ctx, listTestClonesSQL, o.Engine, o.Connection, o.Source, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list the %s test clones of %s after %q: %w", o.Engine, o.Source, after, err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]string, 0, limit)
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("list the %s test clones of %s after %q: %w", o.Engine, o.Source, after, err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the %s test clones of %s after %q: %w", o.Engine, o.Source, after, err)
	}
	return out, nil
}

func (s *Store) ForgetTestClones(ctx context.Context, o CloneOwner, names []string) error {
	if len(names) == 0 {
		return nil
	}
	args := make([]any, 0, 3+len(names))
	args = append(args, o.Engine, o.Connection, o.Source)
	for _, n := range names {
		args = append(args, n)
	}
	//nolint:gosec // only `?` placeholders are concatenated; values are parameterized
	q := `DELETE FROM test_clones WHERE engine = ? AND connection = ? AND source = ? AND name IN (` +
		strings.TrimSuffix(strings.Repeat("?,", len(names)), ",") + `)`
	if _, err := s.DB.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("forget the dropped %s test clones of %s: %w", o.Engine, o.Source, err)
	}
	return nil
}
