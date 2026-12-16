package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/stubbedev/treeman/internal/engine"
)

type MysqlTemplate struct {
	Fingerprint string `json:"fingerprint"`
	RepoID      int64  `json:"repo_id,omitempty"`
	CreatedAt   int64  `json:"created_at"`
	LastUsedAt  int64  `json:"last_used_at"`
}

func TemplateDatadirPending(fingerprint string) PendingCreate {
	return PendingCreate{Kind: PendingTemplateDatadir, Engine: engine.FamilyMySQL, Name: fingerprint}
}

func (s *Store) TouchMysqlTemplate(ctx context.Context, fingerprint string, repoID int64) error {
	return touchMysqlTemplate(ctx, s.DB, fingerprint, repoID)
}

func (s *Store) RecordMysqlTemplate(ctx context.Context, fingerprint string, repoID int64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin recording the mysql template datadir %s: %w", fingerprint, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := touchMysqlTemplate(ctx, tx, fingerprint, repoID); err != nil {
		return err
	}
	if err := clearPending(ctx, tx, TemplateDatadirPending(fingerprint)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit the mysql template datadir %s: %w", fingerprint, err)
	}
	return nil
}

func touchMysqlTemplate(ctx context.Context, ex execer, fingerprint string, repoID int64) error {
	if repoID <= 0 {
		return fmt.Errorf("record use of the mysql template datadir %s: invalid repo id %d", fingerprint, repoID)
	}
	now := nowMillis()
	if _, err := ex.ExecContext(ctx, `
		INSERT INTO mysql_templates(fingerprint, repo_id, created_at, last_used_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(fingerprint) DO UPDATE SET
		    repo_id      = excluded.repo_id,
		    last_used_at = excluded.last_used_at`,
		fingerprint, repoID, now, now); err != nil {
		return fmt.Errorf("record use of the mysql template datadir %s by repo %d: %w", fingerprint, repoID, err)
	}
	return nil
}

func (s *Store) AdoptMysqlTemplate(ctx context.Context, fingerprint string) error {
	now := nowMillis()
	if _, err := s.DB.ExecContext(ctx, `
		INSERT INTO mysql_templates(fingerprint, repo_id, created_at, last_used_at)
		VALUES (?, (SELECT repo_id FROM snapshots WHERE fingerprint = ?), ?, ?)
		ON CONFLICT(fingerprint) DO NOTHING`,
		fingerprint, fingerprint, now, now); err != nil {
		return fmt.Errorf("adopt the unrecorded mysql template datadir %s: %w", fingerprint, err)
	}
	return nil
}

const (
	mysqlTemplatesBeyondSQL = `
		SELECT fingerprint, repo_id, created_at, last_used_at
		FROM mysql_templates
		WHERE repo_id = ?
		ORDER BY last_used_at DESC, fingerprint DESC
		LIMIT -1 OFFSET ?`
	unownedMysqlTemplatesSQL = `
		SELECT fingerprint, repo_id, created_at, last_used_at
		FROM mysql_templates
		WHERE repo_id IS NULL
		ORDER BY last_used_at DESC, fingerprint DESC`
	mysqlTemplatesOlderThanSQL = `
		SELECT fingerprint, repo_id, created_at, last_used_at
		FROM mysql_templates
		WHERE last_used_at < ?
		ORDER BY last_used_at ASC, fingerprint ASC`
)

func (s *Store) DeleteMysqlTemplate(ctx context.Context, fingerprint string) error {
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM mysql_templates WHERE fingerprint = ?`, fingerprint); err != nil {
		return fmt.Errorf("forget the mysql template datadir %s: %w", fingerprint, err)
	}
	return nil
}

func (s *Store) ListMysqlTemplatesOfRepo(ctx context.Context, repoID int64) ([]MysqlTemplate, error) {
	return s.ListMysqlTemplatesBeyond(ctx, repoID, 0)
}

func (s *Store) ListMysqlTemplatesBeyond(ctx context.Context, repoID int64, keep uint32) ([]MysqlTemplate, error) {
	return s.queryMysqlTemplates(
		ctx,
		fmt.Sprintf("the mysql template datadirs of repo %d beyond the %d most recently used", repoID, keep),
		mysqlTemplatesBeyondSQL,
		repoID,
		keep,
	)
}

func (s *Store) ListUnownedMysqlTemplates(ctx context.Context) ([]MysqlTemplate, error) {
	return s.queryMysqlTemplates(ctx, "the mysql template datadirs no repo owns", unownedMysqlTemplatesSQL)
}

func (s *Store) ListMysqlTemplatesOlderThan(ctx context.Context, cutoffMillis int64) ([]MysqlTemplate, error) {
	return s.queryMysqlTemplates(
		ctx,
		fmt.Sprintf("the mysql template datadirs unused since %d", cutoffMillis),
		mysqlTemplatesOlderThanSQL,
		cutoffMillis,
	)
}

func (s *Store) MysqlTemplateFingerprints(ctx context.Context) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT fingerprint FROM mysql_templates`)
	if err != nil {
		return nil, fmt.Errorf("list the mysql template datadir fingerprints: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			return nil, fmt.Errorf("read a mysql template datadir fingerprint: %w", err)
		}
		out[fp] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the mysql template datadir fingerprints: %w", err)
	}
	return out, nil
}

func (s *Store) queryMysqlTemplates(ctx context.Context, what, query string, args ...any) ([]MysqlTemplate, error) {
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	var out []MysqlTemplate
	for rows.Next() {
		var (
			t    MysqlTemplate
			repo sql.NullInt64
		)
		if err := rows.Scan(&t.Fingerprint, &repo, &t.CreatedAt, &t.LastUsedAt); err != nil {
			return nil, fmt.Errorf("read %s: %w", what, err)
		}
		t.RepoID = repo.Int64
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list %s: %w", what, err)
	}
	return out, nil
}
