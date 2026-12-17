package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/containerip"
	"github.com/stubbedev/treeman/internal/db/mysql/ephemeral"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/progress"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

// prepareLinked runs prepare.RunFiltered for a worktree under its
// engine-prepare lock, so it never collides with another prepare of the
// same source databases (issue #28). It first waits for the engine
// cleanup of a deleted worktree on the same slug still dropping, so a
// re-created worktree neither builds over namespaces being dropped nor
// resumes a branch_scoped durable before its capture is done. A
// private server still serving a fingerprint the prepare replaced is
// retired once its clients are gone.
func (st *State) prepareLinked(
	ctx context.Context,
	cfg *config.Config,
	wtRoot string,
	sl slug.Slug,
	repoID, wtID int64,
	inheritedEnv map[string]string,
	opts prepare.RunOptions,
) ([]prepare.Outcome, error) {
	if err := st.WaitEngineCleanup(ctx, repoID, sl.Value); err != nil {
		return nil, fmt.Errorf("prepare %s: %w", wtRoot, err)
	}
	progress.Report(ctx)
	var (
		outs []prepare.Outcome
		err  error
	)
	st.withWorktreePrepare(wtRoot, func() {
		outs, err = prepare.RunFiltered(ctx, cfg, wtRoot, sl, st.Store, repoID, wtID, inheritedEnv, opts)
	})
	st.privateServers.retireStale(ctx, wtRoot, outs)
	return outs, err
}

// SweepPrivateServers removes every private server a previous daemon
// left behind, with its datadir and record: none survives a daemon
// restart, and the next connection to a worktree's port starts a fresh
// one. It runs before any private server listens. Template datadirs no
// record owns are removed too.
func SweepPrivateServers(ctx context.Context, st *State) {
	if err := sweepPrivateServers(ctx, st.Store); err != nil {
		slog.Warn("sweep the private servers of the previous daemon", "err", err)
	}
}

// sweepPrivateServers removes every serving container and datadir and
// forgets every server record. Template build containers are left
// alone: a `--local` prepare in another process may be building one
// right now.
func sweepPrivateServers(ctx context.Context, s *store.Store) error {
	rows, err := s.AllEphemeralServers(ctx)
	if err != nil {
		return err
	}
	root, err := ephemeral.Root()
	if err != nil {
		return err
	}
	serversDir := filepath.Join(root, "servers")
	entries, err := os.ReadDir(serversDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("list %s: %w", serversDir, err)
	}
	var errs []error
	if len(rows) > 0 || len(entries) > 0 {
		errs = append(errs, removeServingContainers(ctx, rows, serversDir))
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(serversDir, e.Name())); err != nil {
			errs = append(errs, fmt.Errorf("remove the private server datadir %s: %w", e.Name(), err))
		}
	}
	for _, r := range rows {
		errs = append(errs, s.DeleteEphemeralServer(ctx, r))
	}
	if _, err := snapshot.SweepTemplateDatadirOrphans(ctx, s, time.Now()); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func removeServingContainers(ctx context.Context, rows []store.EphemeralServer, serversDir string) error {
	engines := map[string]bool{containerip.Opts{}.EngineBin(): true}
	for _, r := range rows {
		engines[r.EngineBin] = true
	}
	var errs []error
	for _, engineBin := range slices.Sorted(maps.Keys(engines)) {
		names, err := ephemeral.Containers(ctx, engineBin)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, name := range names {
			if strings.HasPrefix(name, ephemeral.BuildPrefix) {
				continue
			}
			errs = append(errs, ephemeral.Remove(ctx, engineBin, name, filepath.Join(serversDir, name)))
		}
	}
	return errors.Join(errs...)
}
