package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/stubbedev/treeman/internal/atomic_file"
	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/run_id"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tmux"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/internal/worktree_registry"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
	"github.com/stubbedev/treeman/pkg/safe_go"
)

// handleRunPlan executes a submitted plan. The daemon is the sole
// mutator of repo/worktree state; the CLI only builds plans and submits
// them here. Wait=true runs the plan inline and returns per-task results
// (for --json / result-oriented callers); Wait=false queues it in a
// background goroutine and returns immediately, emitting a terminal
// plan:end / plan:error event under the plan's run-id so a foreground
// subscriber knows when it finished.
func handleRunPlan(ctx context.Context, st *State, req rpc.Request) rpc.Response {
	if req.RunPlan == nil {
		return rpc.ErrorResponse(errors.New("run_plan: missing args"))
	}
	args := *req.RunPlan
	id := args.RunID
	if id == "" {
		id = run_id.New()
	}
	requested := trigger{Source: triggerRPC, RequestedBy: args.Requester}

	if args.Wait {
		results := ExecutePlan(withTrigger(run_id.With(ctx, id), requested), st, args.Groups)
		st.Store.FlushEvents(ctx)
		return rpc.Response{Kind: rpc.KindPlanResult, TaskResults: results}
	}

	if err := announceQueuedFinalizes(withTrigger(run_id.With(ctx, id), requested), st, args.Groups); err != nil {
		return rpc.ErrorResponse(fmt.Errorf("run_plan: %w", err))
	}
	safeGo(lblPlanRun, "", func() {
		bg := withTrigger(run_id.With(st.BgCtx, id), requested)
		_ = st.Store.WriteEvent(bg, store.LevelInfo, store.EvtPlanStart, "plan beginning", 0, 0, "", 0, triggerPayload(bg))
		results := ExecutePlan(bg, st, args.Groups)
		if msg := firstFailure(results); msg != "" {
			_ = st.Store.WriteEvent(bg, store.LevelError, store.EvtPlanError, msg, 0, 0, "", 0, nil)
			return
		}
		_ = st.Store.WriteEvent(bg, store.LevelInfo, store.EvtPlanEnd, "plan complete", 0, 0, "", 0, nil)
	})
	return rpc.Response{Kind: rpc.KindPlanQueued}
}

// announceQueuedFinalizes records worktree:create:queued for every
// finalize that heads a lane of a detached plan, before the plan is
// acknowledged: once the caller holds the acknowledgement, `worktree
// wait` anchors on this run rather than on an older finalize whose
// terminal event would answer for it (#224). Only a lane's first task is
// certain to run, so later ones are left to report themselves.
func announceQueuedFinalizes(ctx context.Context, st *State, groups [][]rpc.Task) error {
	for _, lane := range groups {
		if len(lane) == 0 || lane[0].Type != rpc.TaskWorktreeFinalize {
			continue
		}
		if err := announceQueued(ctx, st, lane[0].WorktreePath, "queued: finalize accepted by the daemon"); err != nil {
			return err
		}
	}
	st.Store.FlushEvents(ctx)
	return nil
}

// announceQueued records worktree:create:queued for the worktree at
// wtPath, when it is registered.
func announceQueued(ctx context.Context, st *State, wtPath, message string) error {
	row, err := st.Store.LookupActiveWorktreeByPath(ctx, wtPath)
	if err != nil {
		return fmt.Errorf("look up the worktree at %s to record its finalize as queued: %w", wtPath, err)
	}
	if row.ID == 0 {
		return nil
	}
	if err := st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateQueued,
		message, row.RepoID, row.ID, "", 0, queuedPayload(ctx, wtPath)); err != nil {
		return fmt.Errorf("record the finalize of %s as queued: %w", wtPath, err)
	}
	return nil
}

// RunPlanInProcess runs a plan locally — opening the store, building an
// ephemeral State, and executing — for callers (the CLI, the MCP server)
// that found no daemon reachable. The daemon is the *preferred* mutator,
// but treeman commands must still work daemon-less; this is that path,
// reusing the exact same task runners so behavior is identical. The
// create tail runs synchronously (SyncFinalize) since no daemon outlives
// the call. Always returns a KindPlanResult response.
func RunPlanInProcess(ctx context.Context, args rpc.RunPlanArgs) (rpc.Response, error) {
	dbPath, err := store.DefaultDBPath()
	if err != nil {
		return rpc.Response{}, err
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return rpc.Response{}, err
	}
	defer func() { _ = st.Close() }()
	state := NewState(ctx, st, config.DefaultLifecycleSlots)
	state.SyncFinalize = true
	ctx = withTrigger(ctx, trigger{Source: triggerRPC, RequestedBy: rpc.CurrentRequester()})
	return rpc.Response{Kind: rpc.KindPlanResult, TaskResults: ExecutePlan(ctx, state, args.Groups)}, nil
}

// ExecutePlan runs the plan: groups run in parallel; the tasks within a
// group run sequentially as one ordered lane, stopping that lane at its
// first failure (the remaining tasks in the lane depend on it). Results
// are returned lane-by-lane in submission order.
func ExecutePlan(ctx context.Context, st *State, groups [][]rpc.Task) []rpc.TaskResult {
	laneResults := make([][]rpc.TaskResult, len(groups))
	var wg sync.WaitGroup
	for i := range groups {
		wg.Add(1)
		lane := groups[i]
		safeGo(lblPlanLane, "", func() {
			defer wg.Done()
			for _, task := range lane {
				payload, err := runOneTask(ctx, st, task)
				res := rpc.TaskResult{Type: task.Type, OK: err == nil, PayloadJSON: string(payload)}
				if err != nil {
					res.Message = err.Error()
					res.Code = cli_err.Code(err)
				}
				laneResults[i] = append(laneResults[i], res)
				if err != nil {
					break // stop this lane; later tasks depend on this one
				}
			}
		})
	}
	wg.Wait()
	var results []rpc.TaskResult
	for _, lane := range laneResults {
		results = append(results, lane...)
	}
	return results
}

// firstFailure returns the first failed task's message, or "" if all OK.
func firstFailure(results []rpc.TaskResult) string {
	for _, r := range results {
		if !r.OK {
			return fmt.Sprintf("%s: %s", r.Type, r.Message)
		}
	}
	return ""
}

// taskRunner mutates state via the daemon's warm store and returns a
// task-specific JSON payload (nil when there's nothing structured to
// return).
type taskRunner func(context.Context, *State, rpc.Task) (json.RawMessage, error)

// taskRunners is the full set of mutations the daemon performs — the one
// extension point of the plan model. Adding a task = add a Task* const
// (rpc), a runner, and one entry here.
var taskRunners = map[string]taskRunner{
	rpc.TaskPrepare:            runTaskPrepare,
	rpc.TaskDBReset:            runTaskDBReset,
	rpc.TaskDBSave:             runTaskDBSave,
	rpc.TaskHookRun:            runTaskHookRun,
	rpc.TaskSnapshotsPurge:     runTaskSnapshotsPurge,
	rpc.TaskSnapshotsPrune:     runTaskSnapshotsPrune,
	rpc.TaskMainPurgeDBs:       runTaskMainPurgeDBs,
	rpc.TaskWorktreeRegister:   runTaskWorktreeRegister,
	rpc.TaskWorktreeUnregister: runTaskWorktreeUnregister,
	rpc.TaskLogsPurge:          runTaskLogsPurge,
	rpc.TaskRegistryRepair:     runTaskRegistryRepair,
	rpc.TaskConfigWrite:        runTaskConfigWrite,
	rpc.TaskWorktreeCreate:     runTaskWorktreeCreate,
	rpc.TaskWorktreeFinalize:   runTaskWorktreeFinalize,
	rpc.TaskWorktreeTeardown:   runTaskWorktreeTeardown,
}

// runOneTask dispatches a single task to its registered runner.
//
// The caller's shell PATH (shipped as task.InheritedEnv["PATH"]) is
// pinned onto ctx so every git subprocess the runner spawns resolves
// programs the way the user's shell would — most importantly the
// clean/smudge filter git shells out as the bare `treeman patch-filter`
// during `git worktree add` checkout. Without this the daemon's stock
// systemd PATH can't find `treeman` and the filter fails (exit 127),
// which with filter.required aborts the whole worktree add.
func runOneTask(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	run, ok := taskRunners[task.Type]
	if !ok {
		return nil, fmt.Errorf("run_plan: unknown task %q", task.Type)
	}
	ctx = git_cmd.WithPath(ctx, task.InheritedEnv["PATH"])
	// A panicking task must surface as a failed result: recovered only
	// at the lane goroutine it produced no result at all, and the plan
	// reported success.
	return safe_go.Run(lblPlanTask, task.Type, func() (json.RawMessage, error) {
		return run(ctx, st, task)
	})
}

func runTaskWorktreeFinalize(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	args := rpc.WorktreeFinalizeArgsOf(task)
	if args.ForceSetup {
		return nil, ForceSetUpWorktree(ctx, st, task.RepoPath, task.WorktreePath, task.InheritedEnv,
			rpc.FlagParam(task, rpc.ParamSkipPrepare))
	}
	return nil, SetUpWorktree(ctx, st, task.RepoPath, task.WorktreePath, task.InheritedEnv,
		rpc.FlagParam(task, rpc.ParamSkipPrepare))
}

func runTaskWorktreeTeardown(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	args, err := rpc.WorktreeTeardownArgsOf(task)
	if err != nil {
		return nil, err
	}
	var stopUsers beforeTeardown
	if args.StopUsersExcept != nil {
		stopUsers = func(ctx context.Context) error {
			return worktree.StopUsersFromDaemon(ctx, task.WorktreePath, args.StopUsersExcept, tmux.Server{})
		}
	}
	return nil, teardownWorktree(ctx, st, task.RepoPath, task.WorktreePath, args.Force, task.InheritedEnv, stopUsers)
}

// taskIdentity bundles the resolved config + row identity a worktree-
// scoped task needs. Mirrors the FinalizeWorktree preamble.
type taskIdentity struct {
	cfg    config.Config
	sl     slug.Slug
	repoID int64
	wtID   int64
	isMain bool
}

func resolveTaskIdentity(ctx context.Context, st *State, repoPath, wtPath string) (taskIdentity, error) {
	cfg, err := resolve.LoadResolvedForWorktree(repoPath, wtPath)
	if err != nil {
		return taskIdentity{}, err
	}
	repoID, err := st.Store.EnsureRepo(ctx, repoPath, filepath.Base(repoPath))
	if err != nil {
		return taskIdentity{}, err
	}
	id, err := worktree.ResolveIdentity(ctx, st.Store, &cfg, repoPath, wtPath, detectBranch(wtPath), repoID)
	if err != nil {
		return taskIdentity{}, err
	}
	return taskIdentity{cfg: cfg, sl: id.Slug, repoID: repoID, wtID: id.WtID, isMain: id.IsMain}, nil
}

func (id *taskIdentity) hookTarget(task rpc.Task) hookTarget {
	return hookTarget{
		cfg: &id.cfg, repoRoot: task.RepoPath, wtRoot: task.WorktreePath, repoID: id.repoID,
		id: worktree.Identity{Slug: id.sl, WtID: id.wtID, IsMain: id.isMain},
	}
}

func (id *taskIdentity) engineRun(op store.EngineOp, task rpc.Task) worktree.EngineRun {
	return worktree.EngineRun{Op: op, Path: task.WorktreePath, RepoID: id.repoID, WtID: id.wtID}
}

// setUpDormant sets the task's worktree up when it never was and
// reports whether it did. A dormant worktree has neither its
// dependencies nor its databases, so a prepare or db reset alone would
// run migrations without what the setup hooks install.
func setUpDormant(ctx context.Context, st *State, task rpc.Task) (bool, error) {
	setUp, err := st.Store.WorktreeAtPathSetUp(ctx, task.RepoPath, task.WorktreePath)
	if err != nil || setUp {
		return false, err
	}
	return true, SetUpWorktree(ctx, st, task.RepoPath, task.WorktreePath, task.InheritedEnv, false)
}

func runTaskPrepare(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	id, err := resolveTaskIdentity(ctx, st, task.RepoPath, task.WorktreePath)
	if err != nil {
		return nil, err
	}
	if ranSetup, err := setUpDormant(ctx, st, task); err != nil || ranSetup {
		return setUpResult(err)
	}
	var outs []prepare.Outcome
	err = id.engineRun(store.EngineOpPrepare, task).Run(ctx, st.Store, func() error {
		var err error
		outs, err = lockedPrepare(ctx, st, id, task)
		if err != nil {
			return err
		}
		// Same post-hook contract as finalize: prepare mutated engine
		// content, so hooks that react to fresh data (cache flushes) fire.
		return runTriggerActions(ctx, st, hooks.Ready, &id.cfg, id.hookTarget(task), task.InheritedEnv)
	})
	if err != nil {
		return nil, err
	}
	st.restartServices(task.WorktreePath)
	return json.Marshal(cli_out.Preparation{Outcomes: prepare.OutcomesJSON(outs)})
}

func setUpResult(err error) (json.RawMessage, error) {
	if err != nil {
		return nil, err
	}
	return json.Marshal(cli_out.Preparation{Outcomes: []cli_out.PrepareOutcome{}, SetUp: true})
}

// lockedPrepare runs prepare.RunFiltered for a task under the worktree's
// engine-prepare lock, so a queued prepare can't collide with the
// finalize pipeline, a watcher re-prepare, or another prepare task
// building the same source databases (issue #28).
func lockedPrepare(ctx context.Context, st *State, id taskIdentity, task rpc.Task) ([]prepare.Outcome, error) {
	opts := prepare.RunOptions{Fresh: rpc.PrepareArgsOf(task).Fresh, CloneSlots: st.cloneSlots}
	return st.prepareLinked(ctx, &id.cfg, task.WorktreePath, id.sl,
		id.repoID, id.wtID, task.InheritedEnv, opts)
}

func runTaskDBReset(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	id, err := resolveTaskIdentity(ctx, st, task.RepoPath, task.WorktreePath)
	if err != nil {
		return nil, err
	}
	if ranSetup, err := setUpDormant(ctx, st, task); err != nil || ranSetup {
		return setUpResult(err)
	}
	var outs []prepare.Outcome
	err = id.engineRun(store.EngineOpReset, task).Run(ctx, st.Store, func() error {
		var err error
		st.withWorktreePrepare(task.WorktreePath, func() {
			outs, err = prepare.ResetAndReseed(ctx, &id.cfg, task.WorktreePath, id.sl, st.Store, id.repoID, id.wtID,
				task.InheritedEnv, task.Params[rpc.ParamEngineFilter], prepare.RunOptions{CloneSlots: st.cloneSlots})
		})
		if err != nil {
			return err
		}
		// db_reset re-seeded content — post-hooks fire like any prepare.
		return runTriggersActions(ctx, st, []hooks.Trigger{hooks.Ready, hooks.Reset},
			id.hookTarget(task), task.InheritedEnv)
	})
	if err != nil {
		return nil, err
	}
	st.restartServices(task.WorktreePath)
	return json.Marshal(cli_out.Preparation{Outcomes: prepare.OutcomesJSON(outs)})
}

func runTaskDBSave(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	id, err := resolveTaskIdentity(ctx, st, task.RepoPath, task.WorktreePath)
	if err != nil {
		return nil, err
	}
	var saves []prepare.BranchScopedSave
	st.withWorktreePrepare(task.WorktreePath, func() {
		saves, err = prepare.SaveBranchScoped(ctx, &id.cfg, task.WorktreePath, id.sl, id.repoID, id.wtID,
			st.Store, task.Params[rpc.ParamEngineFilter])
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(cli_out.BranchSaves{Saved: prepare.SavesJSON(saves)})
}

func runTaskHookRun(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	id, err := resolveTaskIdentity(ctx, st, task.RepoPath, task.WorktreePath)
	if err != nil {
		return nil, err
	}
	trigger, err := hooks.ParseManualTrigger(task.Params[rpc.ParamPhase])
	if err != nil {
		return nil, fmt.Errorf("run_plan hook_run: %w", err)
	}
	hw, err := id.hookTarget(task).worktree(ctx, st)
	if err != nil {
		return nil, fmt.Errorf("run_plan hook_run: %w", err)
	}
	var out hooks.RunOutcome
	if trigger == hooks.Setup {
		out, _, err = hooks.RunSetupTriggerForced(ctx, st.Store, id.repoID, id.wtID, id.cfg.Setup, hw, task.InheritedEnv)
	} else {
		out, _, err = hooks.RunTriggerEntries(ctx, st.Store, id.repoID, id.wtID, trigger, trigger.Entries(&id.cfg), hw, task.InheritedEnv)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(out.JSON(trigger))
}

// resolveRepoTask is the preamble for repo-scoped tasks (no worktree):
// load the repo's resolved config + ensure its row. Mirror of
// resolveTaskIdentity for the worktree-scoped tasks.
func resolveRepoTask(ctx context.Context, st *State, repoPath string) (config.Config, int64, error) {
	cfg, err := resolve.LoadResolved(repoPath)
	if err != nil {
		return config.Config{}, 0, err
	}
	repoID, err := st.Store.EnsureRepo(ctx, repoPath, filepath.Base(repoPath))
	return cfg, repoID, err
}

func runTaskSnapshotsPurge(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	cfg, repoID, err := resolveRepoTask(ctx, st, task.RepoPath)
	if err != nil {
		return nil, err
	}
	dropped, errs := snapshot.PurgeRepo(ctx, &cfg, st.Store, repoID)
	_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtSnapshotsPurgeEnd,
		fmt.Sprintf("dropped %d snapshot(s)", dropped), repoID, 0, "", 0, nil)
	msgs := make([]string, 0, len(errs))
	for _, e := range errs {
		slog.Warn("snapshots purge", "repo", task.RepoPath, "err", e)
		msgs = append(msgs, e.Error())
	}
	payload, mErr := json.Marshal(cli_out.SnapshotsPurge{Repo: task.RepoPath, Dropped: dropped, Errors: msgs})
	if mErr != nil {
		return nil, mErr
	}
	if len(errs) > 0 {
		return payload, errs[0]
	}
	return payload, nil
}

func runTaskSnapshotsPrune(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	cfg, repoID, err := resolveRepoTask(ctx, st, task.RepoPath)
	if err != nil {
		return nil, err
	}
	pruned, errs := snapshot.PruneRowOrphans(ctx, &cfg, st.Store, repoID)
	msgs := make([]string, 0, len(errs))
	for _, e := range errs {
		slog.Warn("snapshots prune", "repo", task.RepoPath, "err", e)
		msgs = append(msgs, e.Error())
	}
	templates := make([]string, len(pruned))
	for i, p := range pruned {
		templates[i] = p.Template
	}
	payload, mErr := json.Marshal(cli_out.SnapshotsPrune{Repo: task.RepoPath, Pruned: templates, Errors: msgs})
	if mErr != nil {
		return nil, mErr
	}
	if len(errs) > 0 {
		return payload, errs[0]
	}
	return payload, nil
}

func runTaskMainPurgeDBs(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	cfg, repoID, err := resolveRepoTask(ctx, st, task.RepoPath)
	if err != nil {
		return nil, err
	}
	purged, purgeErr := prepare.PurgeMainDatabases(ctx, cfg, task.RepoPath, repoID, st.Store, st.cloneSlots)
	level := store.LevelInfo
	if purgeErr != nil {
		level = store.LevelWarn
	}
	_ = st.Store.WriteEvent(ctx, level, store.EvtMainPurge,
		fmt.Sprintf("tore down DBs for %d branch(es)", purged), repoID, 0, "", 0, nil)
	payload, err := json.Marshal(map[string]any{"purged": purged})
	if err != nil {
		return nil, err
	}
	return payload, purgeErr
}

func runTaskWorktreeRegister(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	branch := task.Params[rpc.ParamBranch]
	if branch == "" {
		branch = detectBranch(task.WorktreePath)
	}
	var adopt *slug.Slug
	if v := task.Params[rpc.ParamSlug]; v != "" {
		sl, err := slug.Parse(v)
		if err != nil {
			return nil, err
		}
		adopt = &sl
	}
	res, err := worktree_registry.Register(ctx, st.Store, task.RepoPath, task.WorktreePath, branch, adopt)
	if err != nil {
		return nil, err
	}
	return json.Marshal(res)
}

func runTaskWorktreeUnregister(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	row := st.Store.DB.QueryRowContext(ctx,
		"SELECT id FROM worktrees WHERE path = ? COLLATE NOCASE", task.WorktreePath)
	var id int64
	if err := row.Scan(&id); err != nil {
		return nil, fmt.Errorf("worktree not found: %s", task.WorktreePath)
	}
	if err := st.Store.MarkWorktreeDeleted(ctx, id); err != nil {
		return nil, err
	}
	return json.Marshal(cli_out.Unregistration{WorktreeID: id, Path: task.WorktreePath})
}

func runTaskLogsPurge(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	f := store.EventFilter{}
	if v := task.Params[rpc.ParamLevels]; v != "" {
		levels, err := store.ParseLevels(strings.Split(v, ","))
		if err != nil {
			return nil, err
		}
		f.Levels = levels
	}
	if v := task.Params[rpc.ParamEventTypes]; v != "" {
		f.EventTypes = strings.Split(v, ",")
	}
	if v := task.Params[rpc.ParamUntilMs]; v != "" {
		until, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse %s %q: %w", rpc.ParamUntilMs, v, err)
		}
		f.UntilMs = until
	}
	// Scope to a repo by resolving its (CLI-absolutized) path to its row
	// id; the CLI resolved the worktree to its id already.
	if repo := task.Params[rpc.ParamRepo]; repo != "" {
		rid, err := st.Store.LookupRepoID(ctx, repo)
		if err != nil {
			return nil, fmt.Errorf("look up repo %s: %w", repo, err)
		}
		if rid == 0 {
			return nil, fmt.Errorf("repo %s is not enrolled", repo)
		}
		f.RepoID = rid
	}
	if v := task.Params[rpc.ParamWorktreeID]; v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse %s %q: %w", rpc.ParamWorktreeID, v, err)
		}
		f.WorktreeID = id
	}
	n, err := st.Store.PurgeEvents(ctx, f)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cli_out.LogsPurge{RowsRemoved: n})
}

func runTaskRegistryRepair(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	res, err := worktree_registry.Repair(ctx, st.Store, task.RepoPath, detectBranch)
	if err != nil {
		return nil, err
	}
	return json.Marshal(res)
}

// runTaskConfigWrite persists a CLI-rendered config body: snapshot the
// previous content into config_history, atomic-write the new body, then
// reload the repo. The daemon is the sole writer of .treeman.yaml — this
// keeps the write coherent with the daemon's own config watcher (the
// watcher's later REMOVE/CREATE fire is a harmless idempotent re-reload).
func runTaskConfigWrite(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	path := task.Params[rpc.ParamPath]
	if path == "" {
		return nil, errors.New("config_write: missing path")
	}
	body := []byte(task.Params[rpc.ParamBody])
	prev, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("config_write: read the current %s to snapshot it: %w", path, err)
	default:
		if _, err := st.Store.SnapshotConfig(ctx, task.RepoPath, path, prev); err != nil {
			return nil, fmt.Errorf("config_write: snapshot the current %s into config history (nothing written): %w", path, err)
		}
	}
	if err := atomic_file.Write(path, body, 0o600); err != nil {
		return nil, err
	}
	if st.ConfigReloader != nil && task.RepoPath != "" {
		_ = st.ConfigReloader.ReloadRepo(ctx, task.RepoPath)
	}
	return json.Marshal(map[string]any{"bytes": len(body)})
}

// waitedCreateStatus reports how a create whose tail ran inline ended:
// set up, or dormant until its setup is asked for.
func waitedCreateStatus(ctx context.Context, st *State, wtID int64) (worktree.CreateStatus, error) {
	setUp, err := st.Store.WorktreeSetUp(ctx, wtID)
	if err != nil {
		return "", fmt.Errorf("read whether the created worktree %d is set up: %w", wtID, err)
	}
	if setUp {
		return worktree.CreatedReady, nil
	}
	return worktree.CreatedDormant, nil
}

// runTaskWorktreeCreate performs the git-front of worktree creation
// (git worktree add + register + port alloc) on the daemon's warm store,
// then runs the create's tail. By default the tail is kicked
// asynchronously (under BgCtx, so it outlives the result RPC) and the
// task returns the new path + ids at once. With args.Wait, or with no
// daemon to outlive the call (SyncFinalize), the tail runs inline on the
// plan's run id — a foreground caller streams its events — and a
// finalize failure fails the task (#129). FinalizeWorktree records the
// failure event itself either way.
func runTaskWorktreeCreate(ctx context.Context, st *State, task rpc.Task) (json.RawMessage, error) {
	args := rpc.WorktreeCreateArgsOf(task)
	req := worktree.CreateRequest{
		RepoRoot:      task.RepoPath,
		Branch:        args.Branch,
		From:          args.From,
		Path:          args.Path,
		NoFetch:       args.NoFetch,
		SkipHooks:     args.SkipHooks,
		SkipPrepare:   args.SkipPrepare,
		DeferCheckout: args.DeferCheckout,
		Env:           task.InheritedEnv,
	}
	unmark := st.MarkCreateInFlight(req.RepoRoot)
	res, tail, err := worktree.CreateInStore(ctx, req, st.Store, nil)
	unmark()
	if err != nil {
		return nil, err
	}
	if !tail.Finalize && tail.Refresh == nil {
		return json.Marshal(res)
	}
	run := createTailRun{st: st, tail: tail, req: req, wtPath: res.WtPath, setup: args.Setup}
	if args.Wait || st.SyncFinalize {
		if err := run.claimed(ctx)(); err != nil {
			return nil, fmt.Errorf("worktree %s was created but its setup failed: %w", res.WtPath, err)
		}
		if tail.Finalize {
			if res.Status, err = waitedCreateStatus(ctx, st, res.WorktreeID); err != nil {
				return nil, err
			}
		}
		return json.Marshal(res)
	}
	bg := git_cmd.WithPath(inheritTrigger(run_id.With(st.BgCtx, run_id.New()), ctx), req.Env["PATH"])
	if tail.Checkout != nil {
		if err := announceQueued(bg, st, res.WtPath, "queued: checking out the files"); err != nil {
			slog.Warn("create: the worktree does not read as queued while its files are checked out", "wt", res.WtPath, "err", err)
		}
		st.Store.FlushEvents(ctx)
	}
	runTail := run.claimed(bg)
	safeGo(lblWorktreeFinalize, "", func() {
		if err := runTail(); err != nil {
			slog.Warn("create finalize", "wt", res.WtPath, "err", err)
		}
	})
	if tail.Finalize {
		res.Status = worktree.CreatedQueued
	}
	return json.Marshal(res)
}

// createTailRun runs what a create left off its latency path: the
// deferred checkout, the base refresh (fetch + fast-forward), then the
// hooks+prepare finalize.
type createTailRun struct {
	st     *State
	tail   worktree.CreateTail
	req    worktree.CreateRequest
	wtPath string
	setup  bool
}

// claimed takes the worktree's finalize claim for a deferred checkout
// and returns the tail to run. The claim is taken before the create
// answers, so no finalize sees the worktree before its files are there
// and a teardown can cancel the checkout. A claim someone else got
// first leaves the checkout to them: every finalize finishes a pending
// one.
func (r createTailRun) claimed(ctx context.Context) func() error {
	if r.tail.Checkout == nil {
		return func() error {
			r.refresh(ctx)
			return r.finalize(ctx)
		}
	}
	checkoutCtx, cancel := context.WithCancelCause(ctx)
	claimed := r.st.MarkFinalizeInFlight(r.wtPath, cancel)
	return func() error {
		defer cancel(nil)
		checkedOut := claimed && r.checkOut(checkoutCtx)
		if preempted(checkoutCtx) {
			return nil
		}
		if checkedOut {
			r.refresh(ctx)
		}
		return r.finalize(ctx)
	}
}

// checkOut writes the files, gives the claim up and reports whether the
// files are there. A failure is only logged: the finalize that follows
// retries the checkout and records what still fails. The base refresh
// must not run before then, since its merge would leave an index that
// makes the checkout read as finished.
func (r createTailRun) checkOut(ctx context.Context) bool {
	defer releaseClaim(r.st, r.wtPath)
	err := r.tail.Checkout.Apply(ctx, worktree.NoopSink{})
	if err != nil && !preempted(ctx) {
		slog.Warn("create checkout", "wt", r.wtPath, "err", err)
	}
	return err == nil
}

func (r createTailRun) refresh(ctx context.Context) {
	if r.tail.Refresh == nil {
		return
	}
	if err := r.tail.Refresh.Apply(git_cmd.WithPath(ctx, r.req.Env["PATH"]), r.req.RepoRoot, r.wtPath); err != nil {
		slog.Warn("create base refresh", "wt", r.wtPath, "err", err)
	}
}

func (r createTailRun) finalize(ctx context.Context) error {
	if !r.tail.Finalize {
		return nil
	}
	if r.setup {
		return SetUpWorktree(ctx, r.st, r.req.RepoRoot, r.wtPath, r.req.Env, r.req.SkipPrepare)
	}
	return FinalizeWorktree(ctx, r.st, r.req.RepoRoot, r.wtPath, r.req.Env, r.req.SkipPrepare)
}
