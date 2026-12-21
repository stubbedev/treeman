package worktree

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/engine_cleanup"
	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// DeleteRequest is the input to Delete. WtPath is the absolute path of
// the worktree, as Resolve or ResolveCheckout found it; a path whose
// directory is gone is accepted only with Force (a stale registry
// entry).
type DeleteRequest struct {
	RepoRoot string
	WtPath   string
	Force    bool
	Env      map[string]string
	Panes    PaneLister

	// Detached is the internal mode used by the CLI's
	// `wt delete --detached` subcommand: skip daemon dispatch and
	// run the teardown inline in this process. A manual escape hatch
	// (debugging / daemon-less teardown); nothing sets it automatically.
	Detached bool
}

// DeleteStatus categorizes the terminal state of a Delete call.
type DeleteStatus string

const (
	// DeleteQueued — daemon accepted the teardown dispatch.
	DeleteQueued DeleteStatus = "queued"
	// DeleteInline — caller asked for inline mode (Detached=true);
	// the teardown ran fully in this process and is now complete.
	DeleteInline DeleteStatus = "inline"
)

// DeleteResult is the structured outcome of a Delete call.
//
// JSON tags are snake_case to match the rest of the MCP tool surface.
type DeleteResult struct {
	WtPath  string       `json:"wt_path"`
	Status  DeleteStatus `json:"status"`
	LogPath string       `json:"log_path,omitempty"`
}

// Delete resolves the target worktree and either dispatches the
// teardown to the daemon over the socket (falling back to an
// in-process teardown when it's unreachable) or runs it inline when
// req.Detached is set.
//
// Confirmation is the caller's responsibility — Delete itself is
// non-interactive.
func Delete(ctx context.Context, req DeleteRequest, sink Sink) (DeleteResult, error) {
	if sink == nil {
		sink = NoopSink{}
	}
	if req.WtPath == "" {
		return DeleteResult{}, errors.New("wt_path is required")
	}
	if req.RepoRoot == "" {
		return DeleteResult{}, errors.New("repo_root is required")
	}
	wtPath := req.WtPath
	if _, err := os.Stat(wtPath); err != nil && !req.Force {
		return DeleteResult{}, cli_err.Classify(cli_err.KindConflict, fmt.Errorf(
			"worktree directory %s is unavailable (use --force to remove a stale registry entry): %w", wtPath, err))
	}

	// Refuse to delete the repo's primary checkout. The main worktree IS
	// the repo root; `git worktree remove` can't remove it anyway, and the
	// teardown that runs first would drop its databases — for a
	// branch_scoped config that's the bare, overlay-resolved app DB the
	// repo-root `.env` points at. Linked worktrees live under the
	// worktrees dir, never at the repo root, so this only trips on a
	// main-worktree target.
	if pathsEqual(wtPath, req.RepoRoot) {
		return DeleteResult{}, fmt.Errorf(
			"refusing to delete %q: it is the repo's main worktree (primary checkout), not a linked worktree",
			wtPath,
		)
	}

	// Double-delete guard: a teardown already in flight for this path
	// means the daemon is mid DB-drop/hooks — dispatching a second one
	// would race it. Force stays as the escape hatch for a
	// teardown that hung without landing delete:end / delete:error.
	if !req.Force {
		inFlight, err := teardownInFlight(ctx, req.RepoRoot, wtPath)
		if err != nil {
			return DeleteResult{}, err
		}
		if inFlight {
			return DeleteResult{}, cli_err.Classify(cli_err.KindConflict, fmt.Errorf(
				"teardown already in progress for %s (use --force to run it again)", wtPath))
		}
	}

	if req.Detached {
		if err := StopUsers(ctx, wtPath, req.Panes, sink); err != nil {
			return DeleteResult{WtPath: wtPath}, err
		}
		if err := inlineTeardown(ctx, req.RepoRoot, wtPath, req.Force, req.Env, sink); err != nil {
			return DeleteResult{WtPath: wtPath}, err
		}
		return DeleteResult{WtPath: wtPath, Status: DeleteInline}, nil
	}

	// The daemon stops the processes using the worktree: one that ignores
	// SIGTERM, as an interactive shell does, takes seconds to give up on.
	spared, err := announceUsers(ctx, wtPath, req.Panes, sink)
	if err != nil {
		return DeleteResult{WtPath: wtPath}, err
	}
	args := rpc.WorktreeTeardownArgs{Force: req.Force, StopUsersExcept: spared}
	if queued := DispatchTeardown(ctx, req.RepoRoot, wtPath, args, req.Env, sink); queued {
		return DeleteResult{WtPath: wtPath, Status: DeleteQueued}, nil
	}
	// Daemon unreachable even after an autostart attempt (see
	// CallWithStart/EnsureDaemon). Run the teardown in THIS process —
	// the same daemon-less fallback every other command uses via
	// submitPlan. Blocks until done (rm -rf + DB drops run foreground),
	// but never forks a CLI child and never strands the worktree.
	sink.Warn("daemon unreachable — running teardown in-process (blocks until done; `treeman daemon start` restores detached dispatch)")
	if err := StopUsers(ctx, wtPath, req.Panes, sink); err != nil {
		return DeleteResult{WtPath: wtPath}, err
	}
	if err := inlineTeardown(ctx, req.RepoRoot, wtPath, req.Force, req.Env, sink); err != nil {
		return DeleteResult{WtPath: wtPath}, err
	}
	return DeleteResult{WtPath: wtPath, Status: DeleteInline}, nil
}

func teardownInFlight(ctx context.Context, repoRoot, wtPath string) (bool, error) {
	st, err := openSharedDefaultStore(ctx)
	if err != nil {
		return false, err
	}
	var one int
	err = st.DB.QueryRowContext(ctx, `
		SELECT 1 FROM worktrees w JOIN repos r ON r.id = w.repo_id
		WHERE r.path = ? COLLATE NOCASE AND w.path = ? COLLATE NOCASE
		AND w.deleted_at IS NULL AND NOT (`+store.WorktreeNotTearingDown+`)`,
		repoRoot, wtPath).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check whether a teardown of %s is already running: %w", wtPath, err)
	}
	return true, nil
}

// pathsEqual reports whether two paths point at the same directory.
// Case-insensitive to match the store's NOCASE path keys (an
// APFS/Windows case-insensitive FS treats them as one location).
func pathsEqual(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// inlineTeardown runs the full teardown sequence locally without
// dispatching to the daemon. Used by the explicit `--detached` mode
// and as the automatic fallback when the daemon is unreachable. With
// no daemon to hand the engine cleanup to, it runs it synchronously,
// in the daemon's order: delete hooks, checkout removal, engine drops,
// deleted hooks from the repo root. The
// cleanup is recorded as pending with the row's deletion, so one this
// process does not finish is the daemon's to retry.
func inlineTeardown(ctx context.Context, repoRoot, wtPath string, force bool, env map[string]string, sink Sink) (err error) {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return err
	}
	st, err := openSharedDefaultStore(ctx)
	if err != nil {
		return err
	}
	target, found, err := teardownTarget(ctx, st, &cfg, repoRoot, wtPath, env)
	if err != nil || !found {
		return err
	}
	repoID, wtID := target.RepoID, target.WtID
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeDeleteStart,
		"in-process delete hooks + checkout removal + engine cleanup beginning", repoID, wtID, "", 0, nil)
	defer func() {
		if err != nil {
			_ = st.WriteEvent(context.WithoutCancel(ctx), store.LevelError, store.EvtWorktreeDeleteError,
				err.Error(), repoID, wtID, "", 0, map[string]string{"worktree_path": wtPath})
			return
		}
		_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeDeleteEnd,
			"in-process teardown complete", repoID, wtID, "", 0, nil)
	}()
	setUp, err := st.WorktreeSetUp(ctx, wtID)
	if err != nil {
		return fmt.Errorf("teardown of %s: %w", wtPath, err)
	}
	if setUp {
		if err := runDeleteHooks(ctx, st, &cfg, target); err != nil {
			sink.Warn("%s hooks failed for %s (teardown continues): %v", hooks.Delete, wtPath, err)
		}
	}
	if err := removeCheckout(ctx, cfg, repoRoot, wtPath, force); err != nil {
		return err
	}
	if err := st.ReleaseWorktreePorts(ctx, wtID); err != nil {
		sink.Warn("releasing the ports of %s failed; they stay reserved: %v", wtPath, err)
	}
	cleanup := setUp && engine_cleanup.Due(&cfg)
	if cleanup {
		if err := st.MarkEngineCleanupPending(ctx, wtID); err != nil {
			return err
		}
	}
	if err := st.MarkWorktreeDeleted(ctx, wtID); err != nil {
		return fmt.Errorf("mark worktree %s deleted: %w", wtPath, err)
	}
	if !cleanup {
		return nil
	}
	if err := engine_cleanup.Run(ctx, st, &cfg, target, func(ctx context.Context) error {
		return prepare.DropDatabases(ctx, &cfg, target.Slug, repoID, wtID, st, nil)
	}); err != nil {
		sink.Warn("the engine cleanup of %s failed; the daemon retries it on its next sweep: %v", wtPath, err)
	}
	return nil
}

// teardownTarget resolves what the teardown of wtPath acts on. A
// worktree whose directory is already gone (removed by hand, then
// `registry repair`) has no identity left on disk, and ResolveIdentity
// refuses a path that is not a linked worktree. Like the daemon's
// teardownOrphan, take it from the registry row then; false when no
// live row has it and there is nothing to tear down.
func teardownTarget(
	ctx context.Context,
	st *store.Store,
	cfg *config.Config,
	repoRoot, wtPath string,
	env map[string]string,
) (engine_cleanup.Target, bool, error) {
	if _, err := os.Stat(wtPath); errors.Is(err, fs.ErrNotExist) {
		return registeredTarget(ctx, st, repoRoot, wtPath, env)
	}
	t, err := checkoutTarget(ctx, st, cfg, repoRoot, wtPath, env)
	return t, err == nil, err
}

// removeCheckout removes the checkout at wtPath unless it is already
// gone. With force a failing `git worktree remove` does not stop the
// teardown.
func removeCheckout(ctx context.Context, cfg config.Config, repoRoot, wtPath string, force bool) error {
	if _, err := os.Stat(wtPath); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := git_cmd.RunPiped(ctx, repoRoot, os.Stderr, os.Stderr, "worktree", "remove", "--force", wtPath); err != nil && !force {
		return fmt.Errorf("git worktree remove %s: %w", wtPath, err)
	}
	RemoveWorktreeTree(wtPath, WorktreesRoot(cfg, repoRoot))
	return nil
}

// runDeleteHooks runs t's delete hooks in its checkout, or from the
// repo root when the checkout is already gone.
func runDeleteHooks(ctx context.Context, st *store.Store, cfg *config.Config, t engine_cleanup.Target) error {
	if _, err := os.Stat(t.WtPath); errors.Is(err, fs.ErrNotExist) {
		return engine_cleanup.RunOrphanHooks(ctx, st, cfg, hooks.Delete, t)
	}
	return engine_cleanup.RunHooks(ctx, st, cfg, hooks.Delete, t)
}

// registeredTarget is the teardown target of a worktree whose directory
// is gone, taken from its registry row; false when no live row has it.
func registeredTarget(
	ctx context.Context,
	st *store.Store,
	repoRoot, wtPath string,
	env map[string]string,
) (engine_cleanup.Target, bool, error) {
	row, err := st.LookupWorktreeByPath(ctx, wtPath)
	if err != nil {
		return engine_cleanup.Target{}, false, fmt.Errorf("look up the registry row of %s: %w", wtPath, err)
	}
	if row.ID == 0 || row.Deleted {
		return engine_cleanup.Target{}, false, nil
	}
	return engine_cleanup.Target{
		RepoRoot: repoRoot, WtPath: wtPath, Slug: row.Slug,
		RepoID: row.RepoID, WtID: row.ID, IsMain: row.IsMain, Env: env, HooksOwed: true,
	}, true, nil
}

// checkoutTarget is the teardown target of the checkout at wtPath,
// resolved from the checkout itself.
func checkoutTarget(
	ctx context.Context,
	st *store.Store,
	cfg *config.Config,
	repoRoot, wtPath string,
	env map[string]string,
) (engine_cleanup.Target, error) {
	repoID, err := st.EnsureRepo(ctx, repoRoot, filepath.Base(repoRoot))
	if err != nil {
		return engine_cleanup.Target{}, fmt.Errorf("register repo %s for the teardown of %s: %w", repoRoot, wtPath, err)
	}
	id, err := ResolveIdentity(ctx, st, cfg, repoRoot, wtPath, git_env.DetectBranch(ctx, wtPath), repoID)
	if err != nil {
		return engine_cleanup.Target{}, err
	}
	return engine_cleanup.Target{
		RepoRoot: repoRoot, WtPath: wtPath, Slug: id.Slug.Value,
		RepoID: repoID, WtID: id.WtID, IsMain: id.IsMain, Env: env, HooksOwed: true,
	}, nil
}
