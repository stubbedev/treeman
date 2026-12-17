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
	"sync"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/containerip"
	"github.com/stubbedev/treeman/internal/db/mysql/ephemeral"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/progress"
	"github.com/stubbedev/treeman/internal/runid"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

// prepareLinked runs prepare.RunFiltered for a worktree under its
// engine-prepare lock, so it never collides with another prepare of the
// same source databases (issue #28). It first waits for the engine
// cleanup of a deleted worktree on the same slug still dropping, so a
// re-created worktree neither builds over namespaces being dropped nor
// resumes a branch_scoped durable before its capture is done. On a linked
// worktree a store with `server: private` may be served by a
// private mysqld instead of waiting for the shared server: the patches
// are then re-rendered to point at it, and its catch-up starts in the
// background. The main worktree's files are never patched, so it always
// waits for the shared server.
func (st *State) prepareLinked(
	ctx context.Context,
	cfg *config.Config,
	wtRoot string,
	sl slug.Slug,
	isMain bool,
	repoID, wtID int64,
	inheritedEnv map[string]string,
	opts prepare.RunOptions,
) ([]prepare.Outcome, error) {
	var (
		mu     sync.Mutex
		served = map[string]store.EphemeralServer{}
	)
	if !isMain {
		opts.CatchUp = func(storeID string, srv store.EphemeralServer) {
			mu.Lock()
			defer mu.Unlock()
			served[storeID] = srv
		}
	}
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
	if len(served) == 0 {
		return outs, err
	}
	applyFinalizePatches(ctx, st, cfg, wtRoot, sl, repoID, wtID)
	for _, storeID := range slices.Sorted(maps.Keys(served)) {
		st.startCatchUp(cfg, wtRoot, sl, repoID, wtID, storeID, served[storeID], inheritedEnv)
	}
	return outs, err
}

// startCatchUp brings the shared server up to date for one database an
// ephemeral server serves, unless that server's catch-up already runs.
func (st *State) startCatchUp(
	cfg *config.Config,
	wtRoot string,
	sl slug.Slug,
	repoID, wtID int64,
	storeID string,
	srv store.EphemeralServer,
	inheritedEnv map[string]string,
) {
	ctx, cancel := context.WithCancel(st.BgCtx)
	if !st.trackCatchUp(wtRoot, srv.Container, cancel) {
		cancel()
		return
	}
	safeGo(lblEphemeralCatchUp, wtRoot, func() {
		defer st.untrackCatchUp(wtRoot, srv.Container)
		defer cancel()
		repatch := func(ctx context.Context) { applyFinalizePatches(ctx, st, cfg, wtRoot, sl, repoID, wtID) }
		if err := prepare.CatchUpEphemeral(ctx, cfg, wtRoot, sl, st.Store, repoID, wtID, storeID, srv, inheritedEnv,
			prepare.RunOptions{CloneSlots: st.cloneSlots}, repatch); err != nil {
			slog.Warn("ephemeral server catch-up failed", "wt", wtRoot, "container", srv.Container, "err", err)
		}
	})
}

func (st *State) trackCatchUp(wtRoot, container string, cancel context.CancelFunc) bool {
	st.catchUpMu.Lock()
	defer st.catchUpMu.Unlock()
	if st.catchUps == nil {
		st.catchUps = map[string]map[string]context.CancelFunc{}
	}
	if _, running := st.catchUps[wtRoot][container]; running {
		return false
	}
	if st.catchUps[wtRoot] == nil {
		st.catchUps[wtRoot] = map[string]context.CancelFunc{}
	}
	st.catchUps[wtRoot][container] = cancel
	return true
}

func (st *State) untrackCatchUp(wtRoot, container string) {
	st.catchUpMu.Lock()
	defer st.catchUpMu.Unlock()
	delete(st.catchUps[wtRoot], container)
	if len(st.catchUps[wtRoot]) == 0 {
		delete(st.catchUps, wtRoot)
	}
}

// cancelCatchUps stops every catch-up of wtRoot, so a teardown never
// races one rebuilding the databases it drops.
func (st *State) cancelCatchUps(wtRoot string) {
	st.catchUpMu.Lock()
	defer st.catchUpMu.Unlock()
	for _, cancel := range st.catchUps[wtRoot] {
		cancel()
	}
}

// ResumeEphemeralServers re-enters prepare for every live worktree an
// ephemeral server was serving when the previous daemon stopped: a
// running server at the current fingerprint resumes its catch-up, a dead
// or outdated one is replaced. Containers and datadirs no record owns
// are removed.
func ResumeEphemeralServers(ctx context.Context, st *State) {
	wts, err := st.Store.EphemeralServerWorktrees(ctx)
	if err != nil {
		slog.Error("ephemeral servers are not resumed", "err", err)
		return
	}
	for _, wt := range wts {
		if !wt.Deleted {
			st.resumeEphemeral(wt)
		}
	}
	if err := sweepOrphanEphemerals(ctx, st.Store); err != nil {
		slog.Warn("sweep orphaned ephemeral servers", "err", err)
	}
}

func (st *State) resumeEphemeral(wt store.EphemeralWorktree) {
	safeGo(lblEphemeralCatchUp, wt.WorktreePath, func() {
		ctx := runid.With(st.BgCtx, runid.New())
		id, err := resolveTaskIdentity(ctx, st, wt.RepoPath, wt.WorktreePath)
		if err != nil {
			slog.Warn("resume ephemeral servers: resolve the worktree", "wt", wt.WorktreePath, "err", err)
			return
		}
		env, err := st.Store.LoadInheritedEnv(ctx, wt.ID)
		if err != nil {
			slog.Warn("resume ephemeral servers: load the worktree's env", "wt", wt.WorktreePath, "err", err)
			return
		}
		if _, err := st.prepareLinked(ctx, &id.cfg, wt.WorktreePath, id.sl, id.isMain, id.repoID, id.wtID, env,
			prepare.RunOptions{CloneSlots: st.cloneSlots}); err != nil {
			slog.Warn("resume ephemeral servers: prepare", "wt", wt.WorktreePath, "err", err)
		}
	})
}

// sweepOrphanEphemerals removes the serving containers and datadirs no
// ephemeral_servers row owns. Template build containers are left alone:
// another process may be building one right now.
func sweepOrphanEphemerals(ctx context.Context, s *store.Store) error {
	rows, err := s.AllEphemeralServers(ctx)
	if err != nil {
		return err
	}
	owned := map[string]bool{}
	engines := map[string]bool{containerip.Opts{}.EngineBin(): true}
	for _, r := range rows {
		owned[r.Container] = true
		engines[r.EngineBin] = true
	}
	root, err := ephemeral.Root()
	if err != nil {
		return err
	}
	serversDir := filepath.Join(root, "servers")
	var errs []error
	for _, engineBin := range slices.Sorted(maps.Keys(engines)) {
		names, err := ephemeral.Containers(ctx, engineBin)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, name := range names {
			if owned[name] || strings.HasPrefix(name, ephemeral.BuildPrefix) {
				continue
			}
			errs = append(errs, ephemeral.Remove(ctx, engineBin, name, filepath.Join(serversDir, name)))
		}
	}
	entries, err := os.ReadDir(serversDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, fmt.Errorf("list %s: %w", serversDir, err))
	}
	for _, e := range entries {
		if !owned[e.Name()] {
			errs = append(errs, os.RemoveAll(filepath.Join(serversDir, e.Name())))
		}
	}
	if _, err := snapshot.SweepTemplateDatadirOrphans(ctx, s, time.Now()); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
