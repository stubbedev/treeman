package store

import (
	"context"
	"encoding/json"
	"fmt"
)

type ConnectionlessSnapshot struct {
	Fingerprint    string
	Engine         string
	EngineVersion  string
	MigrationsHash string
	DumpHash       string
	LockfileHashes map[string]string
	RepoID         int64
}

const listConnectionBackfillSQL = `
	SELECT s.fingerprint, s.engine, s.engine_version, s.migrations_hash, COALESCE(s.dump_hash, ''),
	       COALESCE(s.lockfile_hashes_json, '{}'), COALESCE(s.repo_id, 0)
	FROM snapshot_connection_backfill q
	JOIN snapshots s ON s.fingerprint = q.fingerprint
	ORDER BY q.fingerprint`

func (s *Store) ListConnectionBackfill(ctx context.Context) ([]ConnectionlessSnapshot, error) {
	rows, err := s.DB.QueryContext(ctx, listConnectionBackfillSQL)
	if err != nil {
		return nil, fmt.Errorf("list the snapshots awaiting their connection: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ConnectionlessSnapshot
	for rows.Next() {
		var r ConnectionlessSnapshot
		var lockfiles string
		if err := rows.Scan(
			&r.Fingerprint,
			&r.Engine,
			&r.EngineVersion,
			&r.MigrationsHash,
			&r.DumpHash,
			&lockfiles,
			&r.RepoID,
		); err != nil {
			return nil, fmt.Errorf("read a snapshot awaiting its connection: %w", err)
		}
		if err := json.Unmarshal([]byte(lockfiles), &r.LockfileHashes); err != nil {
			return nil, fmt.Errorf("decode lockfile_hashes_json for %s: %w", r.Fingerprint, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the snapshots awaiting their connection: %w", err)
	}
	return out, nil
}

func (s *Store) BackfillSnapshotConnection(ctx context.Context, fingerprint, connection string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin setting the connection of snapshot %s: %w", fingerprint, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE snapshots SET connection = ? WHERE fingerprint = ? AND connection = ''`, connection, fingerprint); err != nil {
		return fmt.Errorf("set the connection of snapshot %s to %q: %w", fingerprint, connection, err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM snapshot_connection_backfill WHERE fingerprint = ?`, fingerprint); err != nil {
		return fmt.Errorf("dequeue snapshot %s from the connection backfill: %w", fingerprint, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit the connection of snapshot %s: %w", fingerprint, err)
	}
	return nil
}
