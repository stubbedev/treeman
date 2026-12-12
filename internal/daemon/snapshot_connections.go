package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

func BackfillSnapshotConnections(ctx context.Context, st *State) {
	for _, err := range backfillSnapshotConnections(ctx, st.Store) {
		slog.Error(
			"snapshot connection backfill: left the row on the default connection; GC and eviction dial the default server for it until its repo config names its connection",
			"err",
			err,
		)
	}
}

func backfillSnapshotConnections(ctx context.Context, st *store.Store) []error {
	rows, err := st.ListConnectionBackfill(ctx)
	if err != nil {
		return []error{err}
	}
	var errs []error
	configs := map[int64]repoConfig{}
	for _, row := range rows {
		rc, seen := configs[row.RepoID]
		if !seen {
			rc = loadRepoConfig(ctx, st, row.RepoID)
			configs[row.RepoID] = rc
		}
		if rc.err != nil {
			errs = append(errs, fmt.Errorf("snapshot %s: %w", row.Fingerprint, rc.err))
			continue
		}
		connection, err := snapshot.OwningConnection(row, &rc.cfg)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := st.BackfillSnapshotConnection(ctx, row.Fingerprint, connection); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

type repoConfig struct {
	cfg config.Config
	err error
}

func loadRepoConfig(ctx context.Context, st *store.Store, repoID int64) repoConfig {
	if repoID == 0 {
		return repoConfig{err: errors.New("no repo owns it, so no config names its connection")}
	}
	path, err := st.RepoPath(ctx, repoID)
	if err != nil {
		return repoConfig{err: fmt.Errorf("look up the owning repo, whose config names its connection: %w", err)}
	}
	cfg, err := resolve.LoadResolved(path)
	if err != nil {
		return repoConfig{err: fmt.Errorf("load the config of %s: %w", path, err)}
	}
	return repoConfig{cfg: cfg}
}
