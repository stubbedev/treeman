package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/stubbedev/treeman/internal/engine"
)

type PendingKind string

const (
	PendingTemplate PendingKind = "template"
	PendingDurable  PendingKind = "durable"
)

type PendingCreate struct {
	Kind       PendingKind
	Engine     engine.Family
	Connection string
	Name       string
	CreatedAt  int64
}

type PendingCreateRow struct {
	PendingCreate
	Recorded bool
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Store) RecordPendingCreate(ctx context.Context, p PendingCreate) error {
	if _, err := s.DB.ExecContext(ctx, `
		INSERT INTO pending_creates(kind, engine, connection, name, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(kind, engine, connection, name) DO UPDATE SET created_at = excluded.created_at`,
		p.Kind, p.Engine, p.Connection, p.Name, nowMillis()); err != nil {
		return fmt.Errorf("record the pending %s %s %s create: %w", p.Engine, p.Kind, p.Name, err)
	}
	return nil
}

func (s *Store) ClearPendingCreate(ctx context.Context, p PendingCreate) error {
	return clearPending(ctx, s.DB, p)
}

func clearPending(ctx context.Context, ex execer, p PendingCreate) error {
	if _, err := ex.ExecContext(ctx,
		`DELETE FROM pending_creates WHERE kind = ? AND engine = ? AND connection = ? AND name = ?`,
		p.Kind, p.Engine, p.Connection, p.Name); err != nil {
		return fmt.Errorf("clear the pending %s %s %s create: %w", p.Engine, p.Kind, p.Name, err)
	}
	return nil
}

var listPendingSQL = map[PendingKind]string{
	PendingTemplate: `
		SELECT p.engine, p.connection, p.name, p.created_at,
		       EXISTS(SELECT 1 FROM snapshots s WHERE s.template_name = p.name)
		FROM pending_creates p
		WHERE p.kind = 'template'
		ORDER BY p.engine, p.connection, p.name`,
	PendingDurable: `
		SELECT p.engine, p.connection, p.name, p.created_at,
		       EXISTS(SELECT 1 FROM branch_durables b WHERE b.engine = p.engine AND b.durable_name = p.name)
		FROM pending_creates p
		WHERE p.kind = 'durable'
		ORDER BY p.engine, p.connection, p.name`,
}

func (s *Store) ListPendingCreates(ctx context.Context, kind PendingKind) ([]PendingCreateRow, error) {
	query, ok := listPendingSQL[kind]
	if !ok {
		return nil, fmt.Errorf("list pending creates: unknown kind %q", kind)
	}
	rows, err := s.DB.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list the pending %s creates: %w", kind, err)
	}
	defer func() { _ = rows.Close() }()
	var out []PendingCreateRow
	for rows.Next() {
		r := PendingCreateRow{PendingCreate: PendingCreate{Kind: kind}}
		if err := rows.Scan(&r.Engine, &r.Connection, &r.Name, &r.CreatedAt, &r.Recorded); err != nil {
			return nil, fmt.Errorf("read a pending %s create: %w", kind, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the pending %s creates: %w", kind, err)
	}
	return out, nil
}
