package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/stubbedev/treeman/internal/db/restorestage"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/flock"
	"github.com/stubbedev/treeman/internal/progress"
)

type PendingKind string

const (
	PendingTemplate        PendingKind = "template"
	PendingDurable         PendingKind = "durable"
	PendingRestoreStage    PendingKind = "restore_stage"
	PendingTemplateDatadir PendingKind = "template_datadir"
	PendingMove            PendingKind = "move"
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

// execer is what a write goes through: the pool or a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

const PendingCreateLease = progress.StallTimeout

func (s *Store) LockPendingCreate(ctx context.Context, p PendingCreate) (release func(), err error) {
	release, err = flock.WaitRemovable(ctx, s.pendingLockPath(p))
	if err != nil {
		return nil, fmt.Errorf("lock the pending %s %s %s create: %w", p.Engine, p.Kind, p.Name, err)
	}
	return release, nil
}

func (s *Store) BeginPendingCreate(ctx context.Context, p PendingCreate) (end func(), err error) {
	release, err := s.LockPendingCreate(ctx, p)
	if err != nil {
		return nil, err
	}
	if _, err := s.DB.ExecContext(ctx, `
		INSERT INTO pending_creates(kind, engine, connection, name, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(kind, engine, connection, name) DO UPDATE SET created_at = excluded.created_at`,
		p.Kind, p.Engine, p.Connection, p.Name, nowMillis()); err != nil {
		release()
		return nil, fmt.Errorf("record the pending %s %s %s create: %w", p.Engine, p.Kind, p.Name, err)
	}
	return release, nil
}

func setPendingDetail(ctx context.Context, ex execer, p PendingCreate, detail []byte) error {
	res, err := ex.ExecContext(ctx,
		`UPDATE pending_creates SET detail = ? WHERE kind = ? AND engine = ? AND connection = ? AND name = ?`,
		string(detail), p.Kind, p.Engine, p.Connection, p.Name)
	if err != nil {
		return fmt.Errorf("record the detail of the pending %s %s %s: %w", p.Engine, p.Kind, p.Name, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("record the detail of the pending %s %s %s: count the updated rows: %w", p.Engine, p.Kind, p.Name, err)
	}
	if n != 1 {
		return fmt.Errorf("record the detail of the pending %s %s %s: %d rows updated, want 1", p.Engine, p.Kind, p.Name, n)
	}
	return nil
}

func (s *Store) PendingDetail(ctx context.Context, p PendingCreate) (detail []byte, exists bool, err error) {
	var d sql.NullString
	err = s.DB.QueryRowContext(ctx,
		`SELECT detail FROM pending_creates WHERE kind = ? AND engine = ? AND connection = ? AND name = ?`,
		p.Kind, p.Engine, p.Connection, p.Name).Scan(&d)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("read the detail of the pending %s %s %s: %w", p.Engine, p.Kind, p.Name, err)
	case !d.Valid:
		return nil, true, nil
	default:
		return []byte(d.String), true, nil
	}
}

func (s *Store) ClaimPendingCreate(ctx context.Context, r PendingCreateRow, now time.Time) (release func(), ok bool, err error) {
	if now.Sub(time.UnixMilli(r.CreatedAt)) < PendingCreateLease {
		return nil, false, nil
	}
	busy, cancel := context.WithCancel(ctx)
	cancel()
	release, err = flock.WaitRemovable(busy, s.pendingLockPath(r.PendingCreate))
	switch {
	case err == nil:
		return release, true, nil
	case errors.Is(err, context.Canceled) && ctx.Err() == nil:
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("claim the lock of the pending %s %s %s create: %w", r.Engine, r.Kind, r.Name, err)
	}
}

func (s *Store) PendingCreateInFlight(r PendingCreateRow, now time.Time) (bool, error) {
	if now.Sub(time.UnixMilli(r.CreatedAt)) < PendingCreateLease {
		return true, nil
	}
	held, err := flock.Held(s.pendingLockPath(r.PendingCreate))
	if err != nil {
		return false, fmt.Errorf("probe the lock of the pending %s %s %s create: %w", r.Engine, r.Kind, r.Name, err)
	}
	return held, nil
}

func (s *Store) RestoreStageLedger(fam engine.Family) restorestage.Ledger {
	return func(ctx context.Context, stage restorestage.Stage) (restorestage.Settle, error) {
		p := PendingCreate{Kind: PendingRestoreStage, Engine: fam, Name: stage.Base()}
		end, err := s.BeginPendingCreate(ctx, p)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, dropped bool) {
			defer end()
			if !dropped {
				return
			}
			if err := s.ClearPendingCreate(ctx, p); err != nil {
				slog.Warn("restore stage dropped, its pending record stays for the reaper", "stage", p.Name, "err", err)
			}
		}, nil
	}
}

func (s *Store) pendingLockPath(p PendingCreate) string {
	sum := sha256.Sum256([]byte(string(p.Kind) + "\x00" + string(p.Engine) + "\x00" + p.Connection + "\x00" + p.Name))
	return filepath.Join(filepath.Dir(s.path), "locks", "pending-"+hex.EncodeToString(sum[:8])+".lock")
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
	PendingRestoreStage: `
		SELECT p.engine, p.connection, p.name, p.created_at, 0
		FROM pending_creates p
		WHERE p.kind = 'restore_stage'
		ORDER BY p.engine, p.connection, p.name`,
	PendingTemplateDatadir: `
		SELECT p.engine, p.connection, p.name, p.created_at,
		       EXISTS(SELECT 1 FROM mysql_templates t WHERE t.fingerprint = p.name)
		FROM pending_creates p
		WHERE p.kind = 'template_datadir'
		ORDER BY p.engine, p.connection, p.name`,
	PendingMove: `
		SELECT p.engine, p.connection, p.name, p.created_at, 0
		FROM pending_creates p
		WHERE p.kind = 'move'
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
		r := PendingCreateRow{Kind: kind}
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
