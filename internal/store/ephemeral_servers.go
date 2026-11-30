package store

import (
	"context"
	"fmt"
	"time"
)

// EphemeralServer is the private mysqld serving one database of a
// worktree while the shared server catches up.
type EphemeralServer struct {
	WorktreeID  int64
	DBKey       string
	ServedDB    string
	EngineBin   string
	Container   string
	Host        string
	Port        uint16
	Datadir     string
	Fingerprint string
}

// SetEphemeralServer records that srv serves (srv.WorktreeID, srv.DBKey),
// replacing any earlier record for it.
func (s *Store) SetEphemeralServer(ctx context.Context, srv EphemeralServer) error {
	if _, err := s.DB.ExecContext(ctx, `
		INSERT INTO ephemeral_servers(worktree_id, db_key, served_db, engine_bin, container, host, port, datadir, fingerprint, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(worktree_id, db_key) DO UPDATE SET
			served_db   = excluded.served_db,
			engine_bin  = excluded.engine_bin,
			container   = excluded.container,
			host        = excluded.host,
			port        = excluded.port,
			datadir     = excluded.datadir,
			fingerprint = excluded.fingerprint,
			created_at  = excluded.created_at`,
		srv.WorktreeID, srv.DBKey, srv.ServedDB, srv.EngineBin, srv.Container, srv.Host, srv.Port, srv.Datadir, srv.Fingerprint,
		time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("record ephemeral server %s for %s of worktree %d: %w", srv.Container, srv.DBKey, srv.WorktreeID, err)
	}
	return nil
}

// DeleteEphemeralServer forgets srv, unless a newer server has
// replaced it for the same database since.
func (s *Store) DeleteEphemeralServer(ctx context.Context, srv EphemeralServer) error {
	if _, err := s.DB.ExecContext(ctx,
		`DELETE FROM ephemeral_servers WHERE worktree_id = ? AND db_key = ? AND container = ?`,
		srv.WorktreeID, srv.DBKey, srv.Container); err != nil {
		return fmt.Errorf("forget ephemeral server %s for %s of worktree %d: %w", srv.Container, srv.DBKey, srv.WorktreeID, err)
	}
	return nil
}

// EphemeralServersForWorktree returns the servers of one worktree keyed
// by db_key.
func (s *Store) EphemeralServersForWorktree(ctx context.Context, worktreeID int64) (map[string]EphemeralServer, error) {
	list, err := s.queryEphemeralServers(ctx, `
		SELECT worktree_id, db_key, served_db, engine_bin, container, host, port, datadir, fingerprint
		FROM ephemeral_servers WHERE worktree_id = ? ORDER BY db_key`, worktreeID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]EphemeralServer, len(list))
	for _, srv := range list {
		out[srv.DBKey] = srv
	}
	return out, nil
}

// AllEphemeralServers returns every recorded server, ordered by
// worktree and db_key.
func (s *Store) AllEphemeralServers(ctx context.Context) ([]EphemeralServer, error) {
	return s.queryEphemeralServers(ctx, `
		SELECT worktree_id, db_key, served_db, engine_bin, container, host, port, datadir, fingerprint
		FROM ephemeral_servers ORDER BY worktree_id, db_key`)
}

func (s *Store) queryEphemeralServers(ctx context.Context, query string, args ...any) ([]EphemeralServer, error) {
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list ephemeral servers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []EphemeralServer
	for rows.Next() {
		var srv EphemeralServer
		if err := rows.Scan(
			&srv.WorktreeID,
			&srv.DBKey,
			&srv.ServedDB,
			&srv.EngineBin,
			&srv.Container,
			&srv.Host,
			&srv.Port,
			&srv.Datadir,
			&srv.Fingerprint,
		); err != nil {
			return nil, fmt.Errorf("read an ephemeral server: %w", err)
		}
		out = append(out, srv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list ephemeral servers: %w", err)
	}
	return out, nil
}

// EphemeralWorktree is a worktree that has at least one ephemeral
// server recorded.
type EphemeralWorktree struct {
	ID           int64
	RepoPath     string
	WorktreePath string
	Deleted      bool
}

// EphemeralServerWorktrees lists the worktrees with ephemeral servers,
// ordered by id.
func (s *Store) EphemeralServerWorktrees(ctx context.Context) ([]EphemeralWorktree, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT DISTINCT w.id, r.path, w.path, w.deleted_at IS NOT NULL
		FROM ephemeral_servers e
		JOIN worktrees w ON w.id = e.worktree_id
		JOIN repos r ON r.id = w.repo_id
		ORDER BY w.id`)
	if err != nil {
		return nil, fmt.Errorf("list the worktrees with ephemeral servers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []EphemeralWorktree
	for rows.Next() {
		var wt EphemeralWorktree
		if err := rows.Scan(&wt.ID, &wt.RepoPath, &wt.WorktreePath, &wt.Deleted); err != nil {
			return nil, fmt.Errorf("read a worktree with ephemeral servers: %w", err)
		}
		out = append(out, wt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the worktrees with ephemeral servers: %w", err)
	}
	return out, nil
}
