package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/fs_path"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/shell_env"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree"
)

// resolveRepo returns the absolute repo root for the current request.
// The source is chosen by precedence (highest first):
//
//   - explicit override (a tool's `repo` param)
//   - the request's workspace root (HTTP header or MCP roots/list),
//     carried on ctx by installContextMiddleware
//   - the process cwd (the stdio transport's single-client default)
//
// The header/roots step is what lets one HTTP server instance serve many
// concurrent clients, each pinned to its own checkout, without a shared
// process cwd. Over stdio no resolver is set, so this falls through to
// os.Getwd() exactly as before.
func resolveRepo(ctx context.Context, override string) (string, error) {
	if override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", err
		}
		return git_env.MainRoot(ctx, abs)
	}
	dir, err := requestCwd(ctx)
	if err != nil {
		return "", err
	}
	return git_env.MainRoot(ctx, dir)
}

// requestCwd is the directory a bare (override-less) worktree/repo lookup
// resolves against for this request: the request's workspace root when one
// was supplied (HTTP header or MCP roots), else the process cwd.
//
// Over HTTP there is no meaningful process cwd — it would be wherever the
// shared daemon was launched (e.g. a systemd WorkingDirectory), which has
// nothing to do with the requesting client. So when no root was supplied
// over HTTP this errors rather than silently resolving against the daemon's
// directory. Over stdio (one client per process) os.Getwd() is the right
// default, as before.
func requestCwd(ctx context.Context) (string, error) {
	if root := rootDirFromCtx(ctx); root != "" {
		return filepath.Abs(root)
	}
	if r := resolverFrom(ctx); r != nil && r.httpMode {
		return "", errors.New(
			"no workspace root for this request: pass a repo/worktree argument, set the X-Repo-Root header, or expose an MCP root",
		)
	}
	return os.Getwd()
}

// requestScope is the worktree-selector scope of a request: the
// explicit repo (a tool's `repo` param) when given, else the request's
// workspace root (requestCwd).
func requestScope(ctx context.Context, st *store.Store, repoOverride string) (worktree.Scope, error) {
	dir := repoOverride
	if dir == "" {
		cwd, err := requestCwd(ctx)
		if err != nil {
			return worktree.Scope{}, err
		}
		dir = cwd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return worktree.Scope{}, fmt.Errorf("resolve %s: %w", dir, err)
	}
	return worktree.ScopeAt(ctx, st, abs)
}

// resolveWorktreeRow resolves a `worktree`/`name` argument, a worktree
// selector as the CLI accepts it, to its registered row.
func resolveWorktreeRow(ctx context.Context, st *store.Store, repoOverride, selector string) (store.WorktreeRow, error) {
	scope, err := requestScope(ctx, st, repoOverride)
	if err != nil {
		return store.WorktreeRow{}, err
	}
	return worktree.Resolve(ctx, st, scope, selector)
}

// resolveWorktree maps a `worktree` argument, a worktree selector as the
// CLI accepts it, to the checkout it names plus its branch. As in the
// CLI, an empty argument is the worktree containing the request's
// workspace root, and a directory or "main" may name a checkout the
// registry does not know yet.
func resolveWorktree(ctx context.Context, selector string) (wt, branch string, err error) {
	st, err := openStore(ctx)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = st.Close() }()
	co, err := resolveCheckout(ctx, st, "", selector)
	if err != nil {
		return "", "", err
	}
	return co.Path, detectBranch(co.Path), nil
}

// resolveCheckout resolves a worktree selector to the checkout it names,
// from the repo when given, else from the request's workspace root.
func resolveCheckout(ctx context.Context, st *store.Store, repoOverride, selector string) (worktree.Checkout, error) {
	scope, err := requestScope(ctx, st, repoOverride)
	if err != nil {
		return worktree.Checkout{}, fmt.Errorf("resolve worktree %q: %w", selector, err)
	}
	return worktree.ResolveCheckout(ctx, st, scope, selector)
}

// requestPath resolves a filesystem path argument against the request's
// workspace root.
func requestPath(ctx context.Context, path string) (string, error) {
	if filepath.IsAbs(path) {
		return fs_path.Canonical(path), nil
	}
	cwd, err := requestCwd(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve %q against the workspace root: %w", path, err)
	}
	return fs_path.Canonical(filepath.Join(cwd, path)), nil
}

func detectBranch(worktree string) string {
	head := filepath.Join(worktree, ".git", "HEAD")
	if _, err := os.Stat(head); err != nil {
		link, err := os.ReadFile(filepath.Join(worktree, ".git"))
		if err != nil {
			return ""
		}
		gitdir := strings.TrimSpace(strings.TrimPrefix(string(link), "gitdir:"))
		head = filepath.Join(gitdir, "HEAD")
	}
	b, err := os.ReadFile(head)
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(b))
	const pfx = "ref: refs/heads/"
	if after, ok := strings.CutPrefix(s, pfx); ok {
		return after
	}
	return ""
}

// writeMCPEvent records that an MCP tool emitted `eventType` (a
// store.EvtMCP* constant) against `repoID` (optional). Best-effort:
// failures are swallowed so an audit-log glitch doesn't fail the
// underlying operation. All MCP-originated events share the `mcp:`
// prefix and a `mcp=true` payload key so `logs grep mcp:` produces a
// clean audit trail.
func writeMCPEvent(ctx context.Context, eventType, message string, repoID int64, payload map[string]string) {
	st, err := openStore(ctx)
	if err != nil {
		return
	}
	defer func() { _ = st.Close() }()
	if payload == nil {
		payload = map[string]string{}
	}
	payload["mcp"] = "true"
	_ = st.WriteEvent(ctx, store.LevelInfo, eventType, message, repoID, 0, "", 0, payload)
}

// openStore opens the default SQLite event store. Caller closes.
func openStore(ctx context.Context) (*store.Store, error) {
	p, err := store.DefaultDBPath()
	if err != nil {
		return nil, err
	}
	return store.Open(ctx, p)
}

type worktreeScope struct {
	wt, repoRoot string
	cfg          config.Config
	st           *store.Store
	repoID       int64
	id           worktree.Identity
}

// runTrigger runs trigger's actions for the scope's worktree.
func (sc *worktreeScope) runTrigger(ctx context.Context, trigger hooks.Trigger, env map[string]string) (hooks.RunOutcome, error) {
	if trigger == hooks.Setup && len(sc.cfg.Setup) == 0 {
		return hooks.RunOutcome{}, nil
	}
	entries := trigger.Entries(&sc.cfg)
	if trigger != hooks.Setup && len(entries) == 0 {
		return hooks.RunOutcome{}, nil
	}
	hw, err := worktree.HookWorktree(ctx, sc.st, &sc.cfg, sc.repoRoot, sc.wt, sc.id)
	if err != nil {
		return hooks.RunOutcome{}, fmt.Errorf("%s: %w", trigger, err)
	}
	if trigger == hooks.Setup {
		out, _, err := hooks.RunSetupTriggerForced(ctx, sc.st, sc.repoID, sc.id.WtID, sc.cfg.Setup, hw, env)
		return out, err
	}
	out, _, err := hooks.RunTriggerEntries(ctx, sc.st, sc.repoID, sc.id.WtID, trigger, entries, hw, env)
	return out, err
}

func openWorktreeScope(ctx context.Context, selector, repoOverride string) (*worktreeScope, error) {
	wt, branch, err := resolveWorktree(ctx, selector)
	if err != nil {
		return nil, err
	}
	repoRoot, err := worktreeRepoRoot(ctx, wt, repoOverride)
	if err != nil {
		return nil, err
	}
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return nil, err
	}
	st, err := openStore(ctx)
	if err != nil {
		return nil, fmt.Errorf("open the store for worktree %s: %w", wt, err)
	}
	repoID, err := st.EnsureRepo(ctx, repoRoot, filepath.Base(repoRoot))
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("register repo %s: %w", repoRoot, err)
	}
	id, err := worktree.ResolveIdentity(ctx, st, &cfg, repoRoot, wt, branch, repoID)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	return &worktreeScope{wt: wt, repoRoot: repoRoot, cfg: cfg, st: st, repoID: repoID, id: id}, nil
}

func worktreeRepoRoot(ctx context.Context, wt, repoOverride string) (string, error) {
	if repoOverride != "" {
		return resolveRepo(ctx, repoOverride)
	}
	return git_env.MainRoot(ctx, wt)
}

// engineRun is what an MCP prepare or db_reset did: the per-database
// outcomes, or SetupQueued when the worktree was dormant and its setup
// was handed to the daemon instead.
type engineRun struct {
	Outcomes    []prepare.Outcome
	SetupQueued bool
}

// queueSetupIfDormant hands a dormant worktree's setup to the daemon
// and reports whether it did. A dormant worktree has neither its
// dependencies nor its databases, so a bare prepare would run
// migrations without what the setup hooks install; the
// daemon's finalize runs those hooks first, and keeps the worktree's
// lifecycle state in one place.
func queueSetupIfDormant(ctx context.Context, sc *worktreeScope) (bool, error) {
	setUp, err := sc.st.WorktreeAtPathSetUp(ctx, sc.repoRoot, sc.wt)
	if err != nil || setUp {
		return false, err
	}
	if err := submitMCPPlan(ctx, finalizePlan(sc.repoRoot, sc.wt)).Failure(); err != nil {
		return false, fmt.Errorf("queue the setup of the dormant worktree %s: %w", sc.wt, err)
	}
	return true, nil
}

func runPrepare(ctx context.Context, worktree, repoOverride string) (engineRun, error) {
	sc, err := openWorktreeScope(ctx, worktree, repoOverride)
	if err != nil {
		return engineRun{}, err
	}
	defer func() { _ = sc.st.Close() }()
	if queued, err := queueSetupIfDormant(ctx, sc); err != nil || queued {
		return engineRun{SetupQueued: queued}, err
	}
	var run engineRun
	err = sc.engineRun(store.EngineOpPrepare).Run(ctx, sc.st, func() error {
		var err error
		run.Outcomes, err = prepare.Run(ctx, &sc.cfg, sc.wt, sc.id.Slug, sc.st, sc.repoID, sc.id.WtID, shell_env.Inherited())
		if err != nil {
			return err
		}
		return runPostEngineHooks(ctx, sc, hooks.Ready)
	})
	return run, err
}

// runPostEngineHooks fires the triggers, in order, after an MCP-driven
// prepare/db_reset, mirroring the daemon's post-engine hook steps —
// these paths mutate engine content just like finalize, so hooks that
// react to fresh data (cache flushes) must run here too. The first
// failing trigger stops the rest.
func runPostEngineHooks(ctx context.Context, sc *worktreeScope, triggers ...hooks.Trigger) error {
	env := shell_env.Inherited()
	for _, trigger := range triggers {
		if _, err := sc.runTrigger(ctx, trigger, env); err != nil {
			return err
		}
	}
	return nil
}

// runDbReset is the self-contained equivalent of the daemon's db_reset
// task: drops every branch_scoped database's active
// namespace + current durable copy, then re-runs prepare so each is
// re-seeded from the live base branch — both under the worktree's
// prepare lock (prepare.ResetAndReseed) — then fires ready
// and reset. engineFilter (lowercased) restricts the reset
// to one engine family when non-empty. Returns only the branch_scoped
// outcomes the reset actually re-seeded.
func runDbReset(ctx context.Context, worktree, repoOverride, engineFilter string) (engineRun, error) {
	sc, err := openWorktreeScope(ctx, worktree, repoOverride)
	if err != nil {
		return engineRun{}, err
	}
	defer func() { _ = sc.st.Close() }()
	if queued, err := queueSetupIfDormant(ctx, sc); err != nil || queued {
		return engineRun{SetupQueued: queued}, err
	}
	var run engineRun
	err = sc.engineRun(store.EngineOpReset).Run(ctx, sc.st, func() error {
		var err error
		run.Outcomes, err = prepare.ResetAndReseed(ctx, &sc.cfg, sc.wt, sc.id.Slug, sc.st, sc.repoID, sc.id.WtID,
			shell_env.Inherited(), engineFilter, prepare.RunOptions{})
		if err != nil {
			return err
		}
		return runPostEngineHooks(ctx, sc, hooks.Ready, hooks.Reset)
	})
	return run, err
}

func (sc *worktreeScope) engineRun(op store.EngineOp) worktree.EngineRun {
	return worktree.EngineRun{Op: op, Path: sc.wt, RepoID: sc.repoID, WtID: sc.id.WtID}
}

// runDbSave captures a worktree's branch_scoped active namespaces into
// the current branch's durable copies without switching branches. Same
// identity routing as runDbReset.
func runDbSave(ctx context.Context, worktree, repoOverride, engineFilter string) ([]prepare.BranchScopedSave, error) {
	sc, err := openWorktreeScope(ctx, worktree, repoOverride)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sc.st.Close() }()
	return prepare.SaveBranchScoped(ctx, &sc.cfg, sc.wt, sc.id.Slug, sc.repoID, sc.id.WtID, sc.st, engineFilter)
}

func runBranchScopedStatus(ctx context.Context, worktree, repoOverride string) ([]prepare.BranchScopedDB, error) {
	sc, err := openWorktreeScope(ctx, worktree, repoOverride)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sc.st.Close() }()
	return prepare.BranchScopedStatus(ctx, &sc.cfg, sc.repoRoot, sc.id.Slug, sc.id.WtID, sc.st)
}

// confirmInputID keys the confirmation prompt in a tool call's
// InputRequests / InputResponses.
const confirmInputID = "confirm"

// confirmDestructive gates a destructive tool call. It returns
// (nil, "") when the action may run, (nil, reason) when it must not,
// and (ask, "") when the user has to be asked first: the handler
// returns ask as its result and the SDK gets the prompt answered (by
// the client on protocol 2026-07-28+, by a server-sent elicitation on
// older ones) and calls the handler again with the answer in
// InputResponses.
//
// ack=true means the agent already has the user's approval. A client
// that cannot prompt is refused with a reason naming ack=true, the
// same contract as the CLI refusing a destructive prompt without a
// TTY.
func confirmDestructive(req *mcpsdk.CallToolRequest, ack bool, message string) (*mcpsdk.CallToolResult, string) {
	if ack {
		return nil, ""
	}
	if req != nil && req.Params != nil {
		if res, ok := req.Params.InputResponses[confirmInputID].(*mcpsdk.ElicitResult); ok {
			if res.Action == "accept" {
				return nil, ""
			}
			return nil, "user answered " + res.Action
		}
	}
	if !canElicit(req) {
		return nil, "confirmation required: " + message + " This client cannot prompt; re-run with ack=true once the user has approved."
	}
	return &mcpsdk.CallToolResult{InputRequests: mcpsdk.InputRequestMap{
		confirmInputID: &mcpsdk.ElicitParams{
			Mode:            "form",
			Message:         message,
			RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}}, ""
}

func canElicit(req *mcpsdk.CallToolRequest) bool {
	if req == nil || req.Session == nil {
		return false
	}
	ip := req.Session.InitializeParams()
	return ip != nil && ip.Capabilities != nil && ip.Capabilities.Elicitation != nil
}

// runHookPhase synchronously executes one hook phase. envOverrides
// (when non-nil) are merged on top of the captured os.Environ() so an
// MCP caller can tweak one var (e.g. retry a flaky setup with
// `DEBUG=1`) without editing .treeman.yaml.
func runHookPhase(ctx context.Context, trigger hooks.Trigger, worktree string, envOverrides map[string]string) (hooks.RunOutcome, error) {
	sc, err := openWorktreeScope(ctx, worktree, "")
	if err != nil {
		return hooks.RunOutcome{}, err
	}
	defer func() { _ = sc.st.Close() }()
	env := shell_env.Inherited()
	maps.Copy(env, envOverrides)
	return sc.runTrigger(ctx, trigger, env)
}
