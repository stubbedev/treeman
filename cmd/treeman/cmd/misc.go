package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/daemon"
	"github.com/stubbedev/treeman/internal/daemon_control"
	"github.com/stubbedev/treeman/internal/fs_path"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/init_gen"
	mcpsrv "github.com/stubbedev/treeman/internal/mcp"
	"github.com/stubbedev/treeman/internal/migrations/framework"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/run_id"
	"github.com/stubbedev/treeman/internal/schema"
	"github.com/stubbedev/treeman/internal/shell_env"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/internal/yaml_patch"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// PrepareCmd — `treeman db prepare` runs the full pipeline.
func PrepareCmd() *cli.Command {
	return withSeeAlso(withExamples(withArgs(withResult[cli_out.Preparation](&cli.Command{
		Name:          "prepare",
		Usage:         "Build or refresh the worktree's stores",
		ShellComplete: completeWorktrees,
		Description: `Default is dispatch-and-return; --wait blocks until the
prepare finished. With --json it always runs to completion and prints
the per-database outcomes.`,
		Flags: append([]cli.Flag{
			&cli.BoolFlag{
				Name:  "no-daemon",
				Usage: "run synchronously in this process without connecting to or starting a daemon (for CI)",
			},
			&cli.BoolFlag{
				Name:    "dry-run",
				Aliases: []string{"n"},
				Usage:   "render the per-database pipeline plan (source dbs, dumps, migrate/seed commands, fanout) without executing anything",
			},
			&cli.BoolFlag{
				Name:  "fresh",
				Usage: "restore every templated database and its test clones from the cached template even when they are already at the current fingerprint (discards state left by earlier test runs)",
			},
		}, waitFlags()...),
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			target, err := targetCheckout(ctx, worktreeSelector(c))
			if err != nil {
				return err
			}
			wtPath, repoRoot := target.Path, target.RepoRoot
			// --dry-run (#60): the MCP prepare_dry_run core, in-process.
			if c.Bool("dry-run") {
				return previewPrepare(ctx, wtPath, repoRoot)
			}
			task := rpc.PrepareArgs{Fresh: c.Bool("fresh")}.Task(repoRoot, wtPath, shell_env.Inherited())
			if c.Bool("no-daemon") {
				resp, err := daemon.RunPlanInProcess(ctx, *rpc.Plan(true, rpc.One(task)).RunPlan)
				if err != nil {
					return err
				}
				var prep cli_out.Preparation
				if err := decodeTaskResult(resp, "prepare", &prep); err != nil {
					return err
				}
				return printPreparation(ctx, "prepare", prep)
			}
			return runResultTask[cli_out.Preparation](ctx, task, wait, "prepare")
		},
	}, variant[cli_out.PreparePlan]("dry-run")), worktreeArgSpec),
		`treeman db prepare`,
		`treeman db prepare PROJ-1234 --wait`,
		`treeman db prepare --no-daemon`,
		`treeman db prepare --fresh`,
	), "treeman db reset", "treeman db status", "treeman worktree setup")
}

// runResultTask dispatches task like any other, or with --json runs it
// to completion and prints its result, a T.
func runResultTask[T any](ctx context.Context, task rpc.Task, w waitSpec, label string) error {
	out := ui.OutputFrom(ctx)
	if out.Mode() != ui.ModeJSON {
		return dispatchTask(ctx, task, w, label)
	}
	var v T
	if err := w.await(ctx, label, func(ctx context.Context) error { return taskResult(ctx, task, &v) }); err != nil {
		return err
	}
	return out.JSON(v)
}

// printPreparation prints the outcomes of a finished prepare or db
// reset: its JSON with --json, otherwise one line per database.
func printPreparation(ctx context.Context, label string, prep cli_out.Preparation) error {
	out := ui.OutputFrom(ctx)
	out.Success("%s complete", label)
	return out.Result(prep, func(w io.Writer) {
		if prep.SetUp {
			_, _ = fmt.Fprintln(w, "the worktree was dormant: its full setup ran instead")
		}
		for _, o := range prep.Outcomes {
			how := "cold build"
			if o.CacheHit {
				how = "cache hit"
			}
			if o.Skipped != nil {
				how = "skipped: " + *o.Skipped
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", o.Engine, o.SourceDB, how)
		}
	})
}

// The daemon is the preferred mutator of repo/worktree state: the CLI
// builds a plan (parallel groups; tasks within a group run sequentially)
// and dispatches it. When no daemon is reachable the same plan runs
// in-process (submitPlan), so every command works daemon-less.

// dispatchTask submits a single-task plan. Without --wait it queues the
// task on the daemon and returns at once; when no daemon is reachable
// it runs the task in-process and reports the outcome. With --wait it
// blocks on the task (waitTask). label is the human noun for messages.
func dispatchTask(ctx context.Context, task rpc.Task, w waitSpec, label string) error {
	if w.block {
		return waitTask(ctx, task, w, label)
	}
	resp := submitPlan(ctx, rpc.Plan(false, rpc.One(task)))
	switch resp.Kind {
	case rpc.KindPlanQueued:
		ui.OutputFrom(ctx).
			Success("queued: %s detached to daemon — follow with `treeman logs tail --follow` (or re-run with --wait)", label)
		return nil
	case rpc.KindPlanResult:
		return reportInlineResult(ctx, resp, label) // ran in-process (no daemon)
	default:
		return fmt.Errorf("%s: %w", label, resp.Failure())
	}
}

// waitTask dispatches the task and streams the daemon's live events to
// completion within w's timeout, or — when no daemon is reachable —
// runs the plan in-process within it and reports the outcome. The
// subscription is acknowledged before dispatch (rpc.SubscribeEvents
// returns only once the daemon's filter is live), so even a plan that
// fails instantly delivers its terminal event. Only an unreachable
// daemon falls back in-process; any other subscribe or dispatch failure
// is surfaced, since the daemon may be running the plan and a second,
// in-process run would race its writer.
func waitTask(ctx context.Context, task rpc.Task, w waitSpec, label string) error {
	runID := run_id.New()
	ch, cancel, err := subscribeRun(ctx, runID)
	if err != nil {
		if !errors.Is(err, rpc.ErrDaemonUnreachable) {
			return fmt.Errorf("%s: %w", label, err)
		}
		return w.await(ctx, label, func(ctx context.Context) error {
			return reportInlineResult(ctx, submitPlan(ctx, rpc.Plan(true, rpc.One(task))), label)
		})
	}
	defer cancel()
	req := rpc.Plan(false, rpc.One(task))
	req.RunPlan.RunID = runID
	resp := submitPlan(ctx, req)
	switch resp.Kind {
	case rpc.KindPlanQueued:
		return w.await(ctx, label, func(ctx context.Context) error { return streamPlanEvents(ctx, ch, label) })
	case rpc.KindPlanResult:
		// The daemon went away between subscribe and dispatch;
		// submitPlan ran the plan in-process to completion.
		return reportInlineResult(ctx, resp, label)
	default:
		return fmt.Errorf("%s: %w", label, resp.Failure())
	}
}

// reportInlineResult reports the outcome of an in-process plan run and
// surfaces the first failed task as an error.
func reportInlineResult(ctx context.Context, resp rpc.Response, label string) error {
	if err := resp.Failure(); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	ui.OutputFrom(ctx).Success("%s complete", label)
	return nil
}

// taskResult runs a single-task plan to completion — on the daemon
// when reachable, otherwise in-process — and decodes the task's
// payload into v. A failed task surfaces as an error.
func taskResult(ctx context.Context, task rpc.Task, v any) error {
	return decodeTaskResult(submitPlan(ctx, rpc.Plan(true, rpc.One(task))), task.Type, v)
}

// decodeTaskResult decodes the payload of the one task of a finished
// plan into v, or fails with the plan's or the task's failure.
func decodeTaskResult(resp rpc.Response, label string, v any) error {
	switch {
	case resp.Kind == rpc.KindError:
		return fmt.Errorf("%s: %w", label, resp.Failure())
	case resp.Kind != rpc.KindPlanResult:
		return fmt.Errorf("%s: unexpected response %q", label, resp.Kind)
	case len(resp.TaskResults) != 1:
		return fmt.Errorf("%s: the plan returned %d task results, want 1", label, len(resp.TaskResults))
	}
	r := resp.TaskResults[0]
	if err := resp.Failure(); err != nil {
		return fmt.Errorf("%s: %w", r.Type, err)
	}
	if err := json.Unmarshal([]byte(r.PayloadJSON), v); err != nil {
		return fmt.Errorf("%s: decode the task result: %w", label, err)
	}
	return nil
}

// finalizeTask is the worktree-finalize tail (setup hooks + prepare) —
// used by `wt finalize` and `main enable`.
func finalizeTask(repoRoot, wtPath string) rpc.Task {
	return finalizeTaskFor(repoRoot, wtPath, false)
}

func finalizeTaskFor(repoRoot, wtPath string, forceSetup bool) rpc.Task {
	return rpc.WorktreeFinalizeArgs{ForceSetup: forceSetup}.Task(repoRoot, wtPath, shell_env.Inherited())
}

// writeConfig persists a CLI-rendered config body through the daemon —
// the sole writer of .treeman.yaml. The daemon snapshots the previous
// content, atomic-writes the new body, and reloads the repo.
func writeConfig(ctx context.Context, repoRoot, path string, body []byte) error {
	var written struct{}
	return taskResult(ctx, rpc.Task{
		Type: rpc.TaskConfigWrite, RepoPath: repoRoot,
		Params: map[string]string{rpc.ParamPath: path, rpc.ParamBody: string(body)},
	}, &written)
}

// strictDaemon records whether this invocation demands a live daemon
// (--require-daemon flag or TREEMAN_REQUIRE_DAEMON=1). In strict mode
// submitPlan refuses the in-process fallback, so scripts fail fast and
// loud when treemand is down instead of silently changing latency and
// single-writer semantics. Package state, set once in the root
// command's Before — same lifecycle as the color mode.
var strictDaemon bool

// SetStrictDaemon pins strict-daemon mode for this invocation.
func SetStrictDaemon(v bool) { strictDaemon = v }

// StrictDaemon reports whether the in-process fallback is disabled.
func StrictDaemon() bool { return strictDaemon }

// submitPlan runs a plan: dispatch to the daemon when reachable, else
// execute it in-process. treeman works daemon-less — the daemon is the
// preferred mutator (fast async return, single writer), not a hard
// requirement. Always yields a response: KindPlanQueued from a live
// daemon, KindPlanResult from in-process, or KindError.
//
// Strict mode (--require-daemon / TREEMAN_REQUIRE_DAEMON=1, #75) opts
// out of the fallback: an unreachable daemon is a hard error naming
// `treeman daemon start`, so scripts get a fast, loud failure instead
// of a silent latency/semantics change (in-process blocks until done
// and bypasses the daemon's single-writer guarantees).
func submitPlan(ctx context.Context, req rpc.Request) rpc.Response {
	resp, err := rpc.Call(ctx, req)
	if err == nil {
		return resp
	}
	// Only fall back in-process when the DIAL failed (daemon genuinely
	// absent). A post-dial failure — encode/decode/timeout — means the
	// daemon is reachable and MAY already be running this plan; re-running
	// it in-process would put a second writer on the same rows and race
	// the daemon (e.g. UNIQUE constraint on worktrees.path). Surface it.
	if !errors.Is(err, rpc.ErrDaemonUnreachable) {
		return rpc.ErrorResponse(err)
	}
	if StrictDaemon() {
		return rpc.ErrorResponse(fmt.Errorf(
			"%w — strict mode (--require-daemon): refusing to run in-process; start it with `treeman daemon start`", err))
	}
	// Say so BEFORE running: without this line a task the user expects
	// to queue detached silently blocks the terminal for the whole
	// prepare instead.
	ui.OutputFrom(ctx).
		Warn("daemon unreachable — running in-process (blocks until done; `treeman daemon start` restores detached dispatch)")
	resp, err = daemon.RunPlanInProcess(ctx, *req.RunPlan)
	if err != nil {
		return rpc.ErrorResponse(err)
	}
	return resp
}

// subscribeRun opens a run-id-scoped event subscription, starting the
// daemon first if it isn't reachable. A daemon that is reachable but
// fails the subscription is reported as-is — restarting it here would
// hide the fault.
func subscribeRun(ctx context.Context, runID string) (<-chan rpc.EventEnvelope, func(), error) {
	args := rpc.EventSubscribeArgs{RunID: runID}
	ch, cancel, err := rpc.SubscribeEvents(ctx, args)
	if err == nil || !errors.Is(err, rpc.ErrDaemonUnreachable) {
		return ch, cancel, err
	}
	if startErr := worktree.EnsureDaemon(ctx); startErr != nil {
		return nil, nil, err
	}
	return rpc.SubscribeEvents(ctx, args)
}

// streamPlanEvents prints the live event tail of a plan run with --wait
// and returns when the daemon emits the terminal event: nil on
// plan:end, an error on a run_plan error event. It stops early when
// ctx ends or the daemon goes away.
func streamPlanEvents(ctx context.Context, ch <-chan rpc.EventEnvelope, label string) error {
	out := ui.OutputFrom(ctx)
	for {
		var ev rpc.EventEnvelope
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for %s: %w", label, ctx.Err())
		case got, open := <-ch:
			if !open {
				return fmt.Errorf("%s: daemon closed the event stream before completion", label)
			}
			ev = got
		}
		switch ev.EventType {
		case store.EvtPlanEnd:
			return nil
		case store.EvtPlanError:
			if ev.Level == store.LevelError {
				return fmt.Errorf("%s failed: %s", label, ev.Message)
			}
		}
		printTaskEvent(out, ev)
	}
}

// printTaskEvent renders one streamed event line of a plan run with --wait.
func printTaskEvent(out *ui.Output, ev rpc.EventEnvelope) {
	switch ev.Level {
	case store.LevelError, store.LevelWarn:
		out.Warn("%s: %s", ev.EventType, ev.Message)
	default:
		out.Info("%s: %s", ev.EventType, ev.Message)
	}
}

// previewPrepare implements `prepare --dry-run` (#60): the MCP
// prepare_dry_run core in-process — per-store names, dumps,
// migrate/seed commands and fanout, nothing executed.
func previewPrepare(ctx context.Context, wtPath, repoRoot string) error {
	plan, err := mcpsrv.PrepareDryRunPlan(ctx, wtPath, repoRoot)
	if err != nil {
		return err
	}
	stores := make([]any, len(plan.Stores))
	for i, db := range plan.Stores {
		stores[i] = db
	}
	doc := cli_out.PreparePlan{Worktree: plan.WorktreePath, Repo: plan.Repo, Slug: plan.Slug, Stores: stores}
	return ui.OutputFrom(ctx).Result(doc, func(w io.Writer) {
		_, _ = fmt.Fprintf(w, "prepare plan for %s (repo %s, slug %s) — nothing was executed:\n", plan.WorktreePath, plan.Repo, plan.Slug)
		for _, db := range plan.Stores {
			detail := db.Name
			if db.PerBranch {
				detail += " (per: branch)"
			}
			if db.FanoutTarget > 0 {
				detail = fmt.Sprintf("%s + %d clone(s)", detail, db.FanoutTarget)
			}
			_, _ = fmt.Fprintf(w, "  %s (%s) → %s\n", ui.Bold(db.Store), db.Engine, detail)
			if db.Migrate != nil {
				_, _ = fmt.Fprintf(w, "    migrate: %s\n", db.Migrate.Run)
			}
			if db.Seed != nil {
				_, _ = fmt.Fprintf(w, "    seed: %s\n", db.Seed.Run)
			}
		}
	})
}

// DbCmd — `treeman db reset` re-syncs a worktree's branch_scoped
// databases from the live base branch. Drops the current branch's
// durable copy + the active namespace, then re-runs prepare so each
// is repopulated from the live parent branch. `treeman db save`
// captures the active namespaces into the current branch's durable
// copies without switching branches.
func DbCmd() *cli.Command {
	return &cli.Command{
		Name:  "db",
		Usage: "Manage a worktree's database stores",
		Commands: []*cli.Command{
			PrepareCmd(),
			dbResetCmd(),
			dbSaveCmd(),
			dbStatusCmd(),
		},
	}
}

func dbResetCmd() *cli.Command {
	return withSeeAlso(withExamples(withArgs(withResult[cli_out.Preparation](&cli.Command{
		Name:          "reset",
		Usage:         "Re-sync branch-scoped stores from the base",
		Description:   "Operates on the worktree containing the current directory unless named.",
		ShellComplete: completeWorktrees,
		Flags: append([]cli.Flag{
			&cli.StringFlag{
				Name:    "engine",
				Aliases: []string{"e"},
				Usage:   "restrict the reset to one engine family (mysql, postgres, mongodb, redis, elasticsearch; aliases like mariadb/postgresql/valkey/dragonfly accepted)",
			},
			&cli.BoolFlag{
				Name:    "dry-run",
				Aliases: []string{"n"},
				Usage:   "list the branch_scoped namespaces that would be dropped + re-seeded; change nothing, connect nowhere",
			},
		}, waitFlags()...),
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			target, err := targetCheckout(ctx, worktreeSelector(c))
			if err != nil {
				return err
			}
			wtPath, repoRoot := target.Path, target.RepoRoot
			// --dry-run (#60): same preview MCP db_reset's
			// dry_run returns — pure name math, no daemon dispatch,
			// no engine connections.
			if c.Bool("dry-run") {
				return previewBranchReset(ctx, c.String("engine"), repoRoot, wtPath)
			}
			task := rpc.Task{
				Type: rpc.TaskDBReset, RepoPath: repoRoot, WorktreePath: wtPath,
				Params:       map[string]string{rpc.ParamEngineFilter: strings.ToLower(c.String("engine"))},
				InheritedEnv: shell_env.Inherited(),
			}
			return runResultTask[cli_out.Preparation](ctx, task, wait, "db reset")
		},
	}, variant[cli_out.StorePlan]("dry-run")), worktreeArgSpec),
		`treeman db reset`,
		`treeman db reset PROJ-1234`,
		`treeman db reset --engine postgres --wait`,
	), "treeman db prepare", "treeman db save")
}

func dbSaveCmd() *cli.Command {
	return withSeeAlso(withExamples(withArgs(withResult[cli_out.BranchSaves](&cli.Command{
		Name:          "save",
		Usage:         "Save branch-scoped stores into durable copies",
		Description:   "Operates on the worktree containing the current directory unless named.",
		ShellComplete: completeWorktrees,
		Flags: append([]cli.Flag{
			&cli.StringFlag{
				Name:    "engine",
				Aliases: []string{"e"},
				Usage:   "restrict the save to one engine family (mysql, postgres, mongodb, redis, elasticsearch; aliases like mariadb/postgresql/valkey/dragonfly accepted)",
			},
		}, waitFlags()...),
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			target, err := targetCheckout(ctx, worktreeSelector(c))
			if err != nil {
				return err
			}
			wtPath, repoRoot := target.Path, target.RepoRoot
			task := rpc.Task{
				Type: rpc.TaskDBSave, RepoPath: repoRoot, WorktreePath: wtPath,
				Params:       map[string]string{rpc.ParamEngineFilter: strings.ToLower(c.String("engine"))},
				InheritedEnv: shell_env.Inherited(),
			}
			return runResultTask[cli_out.BranchSaves](ctx, task, wait, "db save")
		},
	}), worktreeArgSpec),
		`treeman db save`,
		`treeman db save PROJ-1234 --wait`,
	), "treeman db reset", "treeman db prepare")
}

func dbStatusCmd() *cli.Command {
	return withSeeAlso(withExamples(withArgs(withResult[[]cli_out.StoreStatus](&cli.Command{
		Name:          "status",
		Usage:         "Show each store's name, scope and last build",
		Description:   "Operates on the worktree containing the current directory unless named.",
		ShellComplete: completeWorktrees,
		Action: func(ctx context.Context, c *cli.Command) error {
			st, closer, err := openLogStore(ctx)
			if err != nil {
				return err
			}
			defer closer()
			target, err := targetCheckout(ctx, worktreeSelector(c))
			if err != nil {
				return err
			}
			cfg, err := resolve.LoadResolved(target.RepoRoot)
			if err != nil {
				return err
			}
			repoID, err := st.EnsureRepo(ctx, target.RepoRoot, filepath.Base(target.RepoRoot))
			if err != nil {
				return fmt.Errorf("register repo %s: %w", target.RepoRoot, err)
			}
			branch := detectBranchOfWorktree(target.Path)
			id, err := worktree.ResolveIdentity(ctx, st, &cfg, target.RepoRoot, target.Path, branch, repoID)
			if err != nil {
				return err
			}
			view, err := worktree.ViewOf(ctx, st, id.WtID)
			if err != nil {
				return err
			}
			docs, err := storeStatuses(ctx, st, id.WtID, view)
			if err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			if len(docs) == 0 {
				out.Info("no stores configured")
			}
			tbl := ui.NewTable("STORE", "ENGINE", "NAME", "SCOPE", "BUILT", "HOW", "TOOK")
			for _, d := range docs {
				tbl.Row(
					ui.Bold(d.Store),
					ui.Cyan(d.Engine),
					d.Name,
					storeStatusScopeCell(d, view.StoreDetails[d.Store]),
					storeStatusBuiltCell(d),
					storeStatusHowCell(d),
					storeStatusTookCell(d),
				)
			}
			return out.Result(docs, func(io.Writer) { out.Table(tbl) })
		},
	}), worktreeArgSpec),
		`treeman db status`,
		`treeman db status PROJ-1234`,
	), "treeman worktree show", "treeman db prepare")
}

func storeStatuses(ctx context.Context, st *store.Store, wtID int64, view worktree.View) ([]cli_out.StoreStatus, error) {
	if len(view.Worktree.Stores) == 0 {
		return []cli_out.StoreStatus{}, nil
	}
	events, err := st.QueryEvents(ctx, store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtPrepareEnd},
		Limit:      max(50, len(view.Worktree.Stores)*10),
	})
	if err != nil {
		return nil, fmt.Errorf("read the last prepare runs of worktree #%d: %w", wtID, err)
	}
	latest := make(map[string]store.Event, len(view.Worktree.Stores))
	for _, e := range events {
		p := decodePayload(e.PayloadJSON)
		source := p["source_db"]
		if source == "" {
			continue
		}
		if _, seen := latest[source]; !seen {
			latest[source] = e
		}
	}
	out := make([]cli_out.StoreStatus, len(view.Worktree.Stores))
	for i, s := range view.Worktree.Stores {
		d := cli_out.StoreStatus{
			Store:  s.ID,
			Engine: s.Engine,
			Name:   s.Name,
			Scope:  s.Scope,
			Server: s.Server,
			Host:   s.Host,
			Port:   s.Port,
		}
		if e, ok := latest[s.Name]; ok {
			p := decodePayload(e.PayloadJSON)
			d.Fingerprint = cli_out.String(p["fingerprint"])
			d.How = cli_out.String(prepareHow(p))
			d.BuiltAt = cli_out.UnixMilli(e.Ts)
			dur := e.DurationMs.Int64
			if ms, err := strconv.ParseInt(p["duration_ms"], 10, 64); err == nil {
				dur = ms
			}
			if dur > 0 {
				d.DurationMs = cli_out.Int64(dur)
			}
		}
		out[i] = d
	}
	return out, nil
}

func prepareHow(p map[string]string) string {
	switch {
	case p["incremental"] == "true":
		return "incremental"
	case p["cache_hit"] == "true":
		return "cache_hit"
	case p["cache_hit"] == "false":
		return "cold_build"
	case p["decision"] != "":
		return p["decision"]
	}
	return ""
}

func storeStatusScopeCell(d cli_out.StoreStatus, detail worktree.StoreDetail) string {
	scope := "per worktree"
	if d.Scope == "branch" {
		scope = "per branch"
		if detail.ActiveBranch != "" {
			scope += " (" + detail.ActiveBranch + ")"
		}
	}
	server := d.Server
	if d.Server == "private" && detail.PrivatePortSet {
		server = fmt.Sprintf("private :%d", detail.PrivatePort)
	} else if d.Host != nil && d.Port != nil {
		server = fmt.Sprintf("%s %s:%d", d.Server, *d.Host, *d.Port)
	}
	return scope + " · " + server
}

func storeStatusBuiltCell(d cli_out.StoreStatus) string {
	built := "—"
	if d.Fingerprint != nil {
		built = *d.Fingerprint
	}
	if d.BuiltAt != nil {
		if t, err := time.Parse(time.RFC3339Nano, string(*d.BuiltAt)); err == nil {
			built += "  " + formatAgo(t.UnixMilli(), time.Now())
		}
	}
	return built
}

func storeStatusHowCell(d cli_out.StoreStatus) string {
	switch deref(d.How) {
	case "":
		return "—"
	case "cold_build":
		return "cold build"
	case "cache_hit":
		return "cache hit"
	default:
		return *d.How
	}
}

func storeStatusTookCell(d cli_out.StoreStatus) string {
	if d.DurationMs == nil {
		return "—"
	}
	return (time.Duration(*d.DurationMs) * time.Millisecond).String()
}

// decodePayload unmarshals an event's payload_json into a flat string
// map; malformed or empty payloads yield an empty map.
func decodePayload(raw string) map[string]string {
	out := map[string]string{}
	if raw == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// HookCmd — `treeman hook run <phase> [worktree]` runs the configured
// hooks for that phase against a worktree.
func HookCmd() *cli.Command {
	return &cli.Command{
		Name:  "hook",
		Usage: "Run hook phases for a worktree",
		Commands: []*cli.Command{
			hookRunCmd(),
		},
	}
}

func hookRunCmd() *cli.Command {
	spec := argsSpec{usage: "<" + hooks.JoinTriggers(hooks.ManualTriggers()) + "> " + worktreeArgUsage, min: 1, max: 2}
	cmd := withResult[cli_out.HookTriggerRun](&cli.Command{
		Name:  "run",
		Usage: "Run a hook phase in a worktree",
		Flags: waitFlags(),
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			trigger, err := hooks.ParseManualTrigger(spec.first(c))
			if err != nil {
				return cli_err.Usagef("%v", err)
			}
			phase := trigger.String()
			target, err := targetCheckout(ctx, spec.at(c, 1))
			if err != nil {
				return err
			}
			wtPath, repoRoot := target.Path, target.RepoRoot
			task := rpc.Task{
				Type: rpc.TaskHookRun, RepoPath: repoRoot, WorktreePath: wtPath,
				Params:       map[string]string{rpc.ParamPhase: phase},
				InheritedEnv: shell_env.Inherited(),
			}
			return runResultTask[cli_out.HookTriggerRun](ctx, task, wait, "hook "+phase)
		},
	})
	return withSeeAlso(withExamples(withArgs(cmd, spec),
		`treeman hook run setup`,
		`treeman hook run ready PROJ-1234 --wait`,
	), "treeman worktree setup", "treeman logs hooks")
}

// padRight pads a possibly-ANSI-colored cell with trailing spaces.
// Shared by the logs and hook tables, which both compose colored
// fixed-width columns by hand for compactness.
func padRight(cell string, width int) string {
	pad := width - ui.Width(cell)
	if pad <= 0 {
		return cell
	}
	return cell + strings.Repeat(" ", pad)
}

func formatTs(ms int64) string {
	// 2026-05-20 19:21:53.209
	sec := ms / 1000
	msPart := ms % 1000
	t := timeFromUnix(sec)
	return fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d.%03d",
		t.Y, t.M, t.D, t.H, t.Min, t.S, msPart)
}

// formatTsStyled renders an event timestamp for human log lines:
// today's events print bare time-of-day (15:04:05) — the date is
// noise when tailing the current session — while older events keep
// the full stamp. fullTS always restores the wide format (#81).
func formatTsStyled(fullTS bool, ms int64) string {
	if fullTS {
		return formatTs(ms)
	}
	t := timeFromUnix(ms / 1000)
	now := timeFromUnix(time.Now().Unix())
	if t.Y == now.Y && t.M == now.M && t.D == now.D {
		return fmt.Sprintf("%02d:%02d:%02d", t.H, t.Min, t.S)
	}
	return formatTs(ms)
}

type tparts struct{ Y, M, D, H, Min, S int }

func timeFromUnix(sec int64) tparts {
	// Stdlib time package handles tz; use UTC for stable output.
	t := timeFromUnixUTC(sec)
	return t
}

// ConfigCmd — `treeman config {validate,show}` echoes the merged
// config (and optionally the resolved connections).
func ConfigCmd() *cli.Command {
	return &cli.Command{
		Name:  "config",
		Usage: "Inspect and edit the config",
		Commands: []*cli.Command{
			withSeeAlso(withExamples(withResult[cli_out.ConfigDocument](&cli.Command{
				Name:  "show",
				Usage: "Print the resolved config",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "resolved", Usage: "also print the connection each engine resolves to"},
					pagerFlag(),
				},
				Action: func(ctx context.Context, c *cli.Command) error {
					repoRoot, err := resolveRepo()
					if err != nil {
						return err
					}
					cfg, err := resolve.LoadResolved(repoRoot)
					if err != nil {
						return err
					}
					doc, err := configDocument(repoRoot, &cfg, c.Bool("resolved"))
					if err != nil {
						return err
					}
					text, err := configText(doc)
					if err != nil {
						return err
					}
					return pageIf(ctx, c, func(out *ui.Output) error {
						return out.Result(doc, func(w io.Writer) { _, _ = io.WriteString(w, text) })
					})
				},
			}), `treeman config show`, `treeman config show --resolved`, `treeman config show --pager`), "treeman config validate", "treeman config set"),
			withSeeAlso(withExamples(withResult[cli_out.ConfigValidation](&cli.Command{
				Name:  "validate",
				Usage: "Validate that the config loads",
				Action: func(ctx context.Context, c *cli.Command) error {
					repoRoot, err := resolveRepo()
					if err != nil {
						return err
					}
					cfg, err := resolve.LoadResolved(repoRoot)
					if err != nil {
						return err
					}
					out := ui.OutputFrom(ctx)
					out.Success("config loaded (%d stores configured)", len(cfg.Stores))
					return out.Result(cli_out.ConfigValidation{Repo: repoRoot, Stores: len(cfg.Stores)}, noText)
				},
			}), `treeman config validate`), "treeman config show", "treeman doctor"),
			configSet(),
			configUnset(),
			configHistory(),
			configRestore(),
			configSchema(),
			configMigrate(),
		},
	}
}

// configUnset returns `treeman config unset <path>` — the YAML twin
// of `config set` for removal. Deletes the key or sequence element
// via yaml_patch.Unset (comments + sibling order preserved), then
// persists through the same scope resolution + daemon snapshot +
// reload as set, so an unpatch lands in `config history` like any
// other write.
func configUnset() *cli.Command {
	cmd := withResult[cli_out.ConfigChange](&cli.Command{
		Name:  "unset",
		Usage: "Remove a config key by dotted path",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "global",
				Aliases: []string{"g"},
				Usage:   "edit the user-global ~/.config/treeman/config.yaml instead of .treeman.yaml",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			path := configUnsetSpec.at(c, 0)
			p, histRoot, layer, err := resolveConfigScope(c.Bool("global"))
			if err != nil {
				return err
			}
			body, removed, err := applyConfigUnset(p, layer, path)
			if err != nil {
				return err
			}
			if err := persistConfigBody(ctx, histRoot, p, body, layer == "global"); err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			out.Success("unset %s (prior content in %s history)", path, layer)
			return out.Result(cli_out.ConfigChange{File: p, Scope: layer, Key: path, Previous: removed}, noText)
		},
	})
	return withSeeAlso(withExamples(withArgs(cmd, configUnsetSpec),
		`treeman config unset files.vendor`,
		`treeman config unset files.node_modules`,
		`treeman config unset --global daemon.log_level`,
	), "treeman config set", "treeman config restore")
}

var configUnsetSpec = argsSpec{usage: "<path>", min: 1, max: 1}

// applyConfigUnset deletes the key/element at the dotted path and
// returns the new file body plus the removed value (nil when nothing
// was there). Shares applyConfigSet's read / parse / scope-check /
// validate plumbing; only the patch op differs.
func applyConfigUnset(p, layer, path string) (body []byte, removed any, err error) {
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, "", fmt.Errorf("read %s: %w", p, err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, "", fmt.Errorf("parse %s: %w", p, err)
	}
	segs, err := yaml_patch.ParsePath(path)
	if err != nil {
		return nil, "", err
	}
	if len(segs) > 0 && segs[0].Key != "" {
		if err := config.CheckKeyInLayer(segs[0].Key, layer); err != nil {
			return nil, "", err
		}
	}
	prev, err := yaml_patch.Unset(&doc, segs)
	if err != nil {
		return nil, "", err
	}
	body, err = yaml_patch.Marshal(&doc)
	if err != nil {
		return nil, "", fmt.Errorf("encode yaml: %w", err)
	}
	if _, err := config.Parse(body, p); err != nil {
		return nil, "", fmt.Errorf("validation failed — patched file would not parse as config.Config: %w", err)
	}
	removed, err = nodeValue(prev)
	if err != nil {
		return nil, nil, fmt.Errorf("decode the removed value of %s: %w", path, err)
	}
	return body, removed, nil
}

// configHistory returns `treeman config history` — lists the per-repo
// generations of `.treeman.yaml` stashed in SQLite each time the file
// was overwritten by `config set` / `config write` / `main enable`.
func configHistory() *cli.Command {
	return withSeeAlso(withExamples(withResult[cli_out.ConfigHistory](&cli.Command{
		Name:  "history",
		Usage: "List stored config generations",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "global",
				Aliases: []string{"g"},
				Usage:   "list generations of the user-global config instead of .treeman.yaml",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			p, histRoot, layer, err := resolveConfigScope(c.Bool("global"))
			if err != nil {
				return err
			}
			st, err := openDefaultStore(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			gens, err := st.ListConfigGenerations(ctx, histRoot, p)
			if err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			hist := cli_out.ConfigHistory{File: p, Scope: layer, Generations: make([]cli_out.ConfigGeneration, len(gens))}
			tbl := ui.NewTable("GENERATION", "REPLACED", "BYTES")
			for i, g := range gens {
				hist.Generations[i] = cli_out.ConfigGeneration{
					Generation: g.Generation,
					CreatedAt:  cli_out.At(time.UnixMilli(g.CreatedAt)),
					Bytes:      len(g.Content),
				}
				tbl.Row(ui.Bold(strconv.FormatInt(g.Generation, 10)), formatTs(g.CreatedAt), strconv.Itoa(len(g.Content)))
			}
			if len(gens) == 0 {
				out.Info("no stored generations for %s", p)
			} else {
				out.Hint("restore one with `treeman config restore <generation>`")
			}
			return out.Result(hist, func(io.Writer) { out.Table(tbl) })
		},
	}), `treeman config history`, `treeman config history --global`), "treeman config restore", "treeman config set")
}

// configRestore returns `treeman config restore <generation>` — writes
// a stored generation back to `.treeman.yaml`. The current content is
// itself snapshotted first, so a restore is reversible.
func configRestore() *cli.Command {
	cmd := withResult[cli_out.ConfigRestore](&cli.Command{
		Name:  "restore",
		Usage: "Restore a stored config generation",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "global",
				Aliases: []string{"g"},
				Usage:   "restore a generation of the user-global config instead of .treeman.yaml",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			gen, err := strconv.ParseInt(configRestoreSpec.at(c, 0), 10, 64)
			if err != nil {
				return cli_err.Usagef("generation must be an integer: %v", err)
			}
			p, histRoot, layer, err := resolveConfigScope(c.Bool("global"))
			if err != nil {
				return err
			}
			st, err := openDefaultStore(ctx)
			if err != nil {
				return err
			}
			g, err := st.GetConfigGeneration(ctx, histRoot, p, gen)
			_ = st.Close()
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return cli_err.Classify(cli_err.KindNotFound, fmt.Errorf("generation %d not found for %s", gen, p))
			case err != nil:
				return fmt.Errorf("read generation %d of %s: %w", gen, p, err)
			}
			if err := config.CheckBodyScope(g.Content, layer); err != nil {
				return fmt.Errorf("generation %d cannot be restored: %w", gen, err)
			}
			if err := persistConfigBody(ctx, histRoot, p, g.Content, layer == "global"); err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			out.Success("restored generation %d → %s (%d bytes)", gen, p, len(g.Content))
			return out.Result(cli_out.ConfigRestore{File: p, Scope: layer, Generation: gen, Bytes: len(g.Content)}, noText)
		},
	})
	return withSeeAlso(withExamples(withArgs(cmd, configRestoreSpec),
		`treeman config restore 3`,
		`treeman config restore --global 1`,
	), "treeman config history", "treeman config set")
}

var configRestoreSpec = argsSpec{usage: "<generation>", min: 1, max: 1}

// configDocument is the merged config of repoRoot as the result of
// `config show`, with the resolved connections when resolved is set.
func configDocument(repoRoot string, cfg *config.Config, resolved bool) (cli_out.ConfigDocument, error) {
	body, err := yamlValue(cfg)
	if err != nil {
		return cli_out.ConfigDocument{}, fmt.Errorf("render the config of %s: %w", repoRoot, err)
	}
	doc := cli_out.ConfigDocument{Repo: repoRoot, Config: body}
	if !resolved {
		return doc, nil
	}
	for _, conn := range resolve.Resolve(cfg, repoRoot).Connections() {
		rc := cli_out.ResolvedConnection{Engine: conn.Engine}
		if conn.Conn != nil {
			if rc.Connection, err = yamlValue(conn.Conn); err != nil {
				return cli_out.ConfigDocument{}, fmt.Errorf("render the resolved %s connection of %s: %w", conn.Engine, repoRoot, err)
			}
			rc.Source = cli_out.String(conn.Source.String())
		}
		doc.Resolved = append(doc.Resolved, rc)
	}
	return doc, nil
}

// yamlValue is v as the generic value its YAML encoding decodes to, so
// its JSON carries the documented config keys rather than Go field
// names.
func yamlValue(v any) (any, error) {
	b, err := yaml.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	if err := yaml.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// configText renders a config document as the YAML of the config,
// followed by one comment line per resolved connection.
func configText(doc cli_out.ConfigDocument) (string, error) {
	body, err := yaml.Marshal(doc.Config)
	if err != nil {
		return "", fmt.Errorf("render the config of %s: %w", doc.Repo, err)
	}
	var b strings.Builder
	b.Write(body)
	if doc.Resolved == nil {
		return b.String(), nil
	}
	b.WriteString("\n# resolved connections\n")
	for _, rc := range doc.Resolved {
		if rc.Source == nil {
			fmt.Fprintf(&b, "# %s <- (none)\n", rc.Engine)
			continue
		}
		conn, err := json.Marshal(rc.Connection)
		if err != nil {
			return "", fmt.Errorf("render the resolved %s connection: %w", rc.Engine, err)
		}
		fmt.Fprintf(&b, "# %s <- %s %s\n", rc.Engine, *rc.Source, conn)
	}
	return b.String(), nil
}

// configSchema returns `treeman config schema [--install]`. With no
// flags it writes the JSON Schema for the config to stdout (or --out);
// --install writes it to the repo or global schema path and updates the
// config's modeline.
func configSchema() *cli.Command {
	return withSeeAlso(withExamples(withResult[map[string]any](&cli.Command{
		Name:  "schema",
		Usage: "Print or install the config JSON Schema",
		Description: `Without --install the schema is printed on stdout (or written to
--out). With --install it is written to schemas/treeman.schema.json in the
repo (or the user-global path with --global, or the upstream URL with
--url) and the # yaml-language-server modeline is updated to match.`,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "install",
				Aliases: []string{"i"},
				Usage:   "write the schema to the config's schema path and update the modeline instead of printing it",
			},
			&cli.StringFlag{Name: "out", Aliases: []string{"o"}, Usage: "write the printed schema to this file instead of stdout"},
			&cli.StringFlag{
				Name:    "scope",
				Aliases: []string{"s"},
				Value:   "full",
				Usage:   "schema keys to include: full (default, every key) | global | repo",
			},
			&cli.BoolFlag{
				Name:    "global",
				Aliases: []string{"g"},
				Usage:   "with --install: write to the user-global path instead of <repo>/schemas/",
			},
			&cli.BoolFlag{
				Name:    "url",
				Aliases: []string{"u"},
				Usage:   "with --install: skip the file write and point the modeline at the upstream URL",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			if c.Bool("install") {
				if c.IsSet("out") || c.IsSet("scope") {
					return cli_err.Usagef("--install cannot be combined with --out or --scope")
				}
				return schemaInstall(ctx, c)
			}
			if c.Bool("global") || c.Bool("url") {
				return cli_err.Usagef("--global and --url require --install")
			}
			sc, err := parseSchemaScope(c.String("scope"))
			if err != nil {
				return err
			}
			b, err := schema.RenderScoped(sc)
			if err != nil {
				return err
			}
			if out := c.String("out"); out != "" {
				if err := os.WriteFile(out, b, 0o644); err != nil {
					return fmt.Errorf("write schema to %s: %w", out, err)
				}
				return nil
			}
			_, err = ui.OutputFrom(ctx).Stdout().Write(append(b, '\n'))
			return err
		},
	}, variant[cli_out.SchemaInstall]("install")),
		`treeman config schema`,
		`treeman config schema --scope repo --out schemas/treeman.schema.json`,
		`treeman config schema --install`,
		`treeman config schema --install --global`,
		`treeman config schema --install --url`,
	), "treeman init", "treeman config validate")
}

func parseSchemaScope(raw string) (schema.Scope, error) {
	switch raw {
	case "", "full":
		return schema.ScopeFull, nil
	case "global":
		return schema.ScopeGlobal, nil
	case "repo":
		return schema.ScopeRepo, nil
	default:
		return "", cli_err.Usagef("invalid --scope %q (want full|global|repo)", raw)
	}
}

func schemaInstall(ctx context.Context, c *cli.Command) error {
	if c.Bool("global") && c.Bool("url") {
		return cli_err.Usagef("--global and --url are mutually exclusive")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve the current directory to find the repo to install the schema into: %w", err)
	}
	repoRoot, err := DiscoverRepoRoot(cwd)
	if err != nil {
		return err
	}
	var target schema.Target
	switch {
	case c.Bool("url"):
		target = schema.TargetURL
	case c.Bool("global"):
		target = schema.TargetGlobal
	default:
		target = schema.TargetRepo
	}
	resolved, changed, err := schema.Install(repoRoot, target)
	if err != nil {
		return err
	}
	out := ui.OutputFrom(ctx)
	if target == schema.TargetURL {
		out.Success("using upstream URL: %s", resolved)
	} else {
		out.Success("wrote %s", resolved)
	}
	doc := cli_out.SchemaInstall{Schema: resolved}
	if changed {
		// The modeline file depends on the target: --global rewrites the
		// user-global config, every other target rewrites the repo
		// `.treeman.yaml`. Report the file actually edited.
		modelineFile := filepath.Join(repoRoot, ".treeman.yaml")
		if target == schema.TargetGlobal {
			if gp, ok := config.GlobalConfigPath(); ok {
				modelineFile = gp
			}
		}
		out.Success("updated modeline in %s → %s", modelineFile, resolved)
		doc.ModelineFile = &modelineFile
	}
	return out.Result(doc, func(w io.Writer) { printLines(w, []string{resolved}) })
}

// DaemonCmd — `treeman daemon {start,stop,reload,status,install,uninstall}`.
func DaemonCmd() *cli.Command {
	return &cli.Command{
		Name:  "daemon",
		Usage: "Start, stop and inspect treemand",
		Commands: []*cli.Command{
			withSeeAlso(withExamples(withResult[cli_out.DaemonStatus](&cli.Command{
				Name:   "start",
				Usage:  "Start treemand in the background",
				Action: daemonStart,
			}), `treeman daemon start`), "treeman daemon status", "treeman daemon stop"),
			withSeeAlso(withExamples(&cli.Command{
				Name:   "stop",
				Usage:  "Stop treemand gracefully",
				Action: daemonStop,
			}, `treeman daemon stop`), "treeman daemon start", "treeman daemon status"),
			withSeeAlso(withExamples(&cli.Command{
				Name:  "reload",
				Usage: "Reload the daemon's config and watchers",
				Flags: []cli.Flag{
					repoFilterFlag("configs"),
				},
				Action: daemonReload,
			}, `treeman daemon reload`, `treeman -C /abs/path daemon reload`), "treeman daemon start", "treeman daemon status"),
			withSeeAlso(withExamples(withResult[cli_out.DaemonStatus](&cli.Command{
				Name:        "status",
				Usage:       "Show whether treemand is running",
				Description: "Exits 0 whether or not the daemon is up (a stopped daemon is a\nstatus, not an error) — pass --fail-if-down for scripting gates, which\nescalates a missing/mismatched daemon to exit code 3. With --verbose,\nprint the live runtime snapshot instead (watchers, in-flight setups and\nteardowns, auto-fetch backoffs); --json returns that full snapshot.",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:    "verbose",
						Aliases: []string{"v"},
						Usage:   "print the live runtime snapshot instead of the status line (watchers, in-flight work, auto-fetch backoffs)",
					},
					&cli.BoolFlag{
						Name:  "fail-if-down",
						Usage: "exit 3 when the daemon is unreachable (or speaks the wrong protocol) instead of 0",
					},
				},
				Action: daemonStatus,
			}, variant[cli_out.DaemonState]("verbose")),
				`treeman daemon status`,
				`treeman daemon status --verbose`,
				`treeman daemon status --fail-if-down`,
			), "treeman daemon start", "treeman daemon install"),
			withSeeAlso(withExamples(&cli.Command{
				Name:   "install",
				Usage:  "Install the treemand auto-start unit",
				Action: daemonInstall,
			}, `treeman daemon install`), "treeman daemon uninstall", "treeman daemon start"),
			withSeeAlso(withExamples(&cli.Command{
				Name:   "uninstall",
				Usage:  "Remove the treemand auto-start unit",
				Action: daemonUninstall,
			}, `treeman daemon uninstall`), "treeman daemon install"),
		},
	}
}

func daemonReload(ctx context.Context, c *cli.Command) error {
	repoPath := c.String(repoFilterFlagName)
	if repoPath != "" {
		var err error
		repoPath, err = absPath(repoPath)
		if err != nil {
			return err
		}
	}
	resp, err := rpc.Call(ctx, rpc.Request{
		Method:       rpc.MethodConfigReload,
		ConfigReload: &rpc.ConfigReloadArgs{RepoPath: repoPath},
	})
	if err != nil {
		return daemonCallError(err)
	}
	if err := resp.Failure(); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	out := ui.OutputFrom(ctx)
	if repoPath == "" {
		out.Success("config reload requested (all repos)")
	} else {
		out.Success("config reload requested (%s)", repoPath)
	}
	return nil
}

// daemonCallError names how to start treemand when an RPC to it failed
// because it is not running.
func daemonCallError(err error) error {
	if errors.Is(err, rpc.ErrDaemonUnreachable) {
		return fmt.Errorf("%w (start it with `treeman daemon start`)", err)
	}
	return err
}

// daemonState prints the daemon's live runtime snapshot for `daemon
// status --verbose`. Answers "is a setup already running for this
// worktree / why isn't this repo auto-fetching?" without reaching for
// the MCP server.
func daemonState(ctx context.Context) error {
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodDaemonState})
	if err != nil {
		return daemonCallError(err)
	}
	if err := resp.Failure(); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	if resp.State == nil {
		return errors.New("daemon returned no state snapshot")
	}
	out := ui.OutputFrom(ctx)
	st := resp.State.JSON()
	if len(st.Watchers) == 0 && len(st.InFlightFinalizes) == 0 && len(st.InFlightTeardowns) == 0 {
		out.Info("daemon idle — no watchers or in-flight work")
	}
	return out.Result(st, func(w io.Writer) { printDaemonState(w, st) })
}

func printDaemonState(w io.Writer, st cli_out.DaemonState) {
	_, _ = fmt.Fprintf(w, "%s %d repo watcher(s)\n", ui.Bold("watchers:"), len(st.Watchers))
	for _, rw := range st.Watchers {
		_, _ = fmt.Fprintf(w, "  %s (%d worktree(s))\n", rw.Repo, rw.Worktrees)
	}
	if len(st.WorktreeWatchers) > 0 {
		_, _ = fmt.Fprintf(w, "%s %s\n", ui.Bold("worktree watchers:"), strings.Join(st.WorktreeWatchers, ", "))
	}
	if len(st.LifecycleWatchers) > 0 {
		_, _ = fmt.Fprintf(w, "%s %s\n", ui.Bold("lifecycle watchers:"), strings.Join(st.LifecycleWatchers, ", "))
	}
	if len(st.InFlightFinalizes) > 0 {
		_, _ = fmt.Fprintln(w, ui.Bold("in-flight finalizes:"))
		for _, f := range st.InFlightFinalizes {
			started := "unknown"
			if f.StartedAt != nil {
				started = string(*f.StartedAt)
			}
			_, _ = fmt.Fprintf(w, "  %s (started %s)\n", f.Worktree, started)
		}
	}
	if len(st.InFlightTeardowns) > 0 {
		_, _ = fmt.Fprintf(w, "%s %s\n", ui.Bold("in-flight teardowns:"), strings.Join(st.InFlightTeardowns, ", "))
	}
	if len(st.SyncBackoffs) > 0 {
		_, _ = fmt.Fprintln(w, ui.Bold("auto-fetch backoffs:"))
		for _, b := range st.SyncBackoffs {
			next := "eligible now"
			if b.NextRetryAt != nil {
				next = "next retry " + string(*b.NextRetryAt)
			}
			_, _ = fmt.Fprintf(w, "  %s: %d consecutive failure(s), %s\n", b.Repo, b.ConsecFailures, next)
		}
	}
	for _, repo := range slices.Sorted(maps.Keys(st.SyncLastSkips)) {
		_, _ = fmt.Fprintf(w, "%s %s: %s\n", ui.Bold("last fetch skip:"), repo, st.SyncLastSkips[repo])
	}
}

func daemonStart(ctx context.Context, c *cli.Command) error {
	pid, err := daemon_control.Start(ctx)
	if err != nil {
		return err
	}
	out := ui.OutputFrom(ctx)
	if pid > 0 {
		out.Success("treemand started (pid %d)", pid)
	}
	status, err := daemon_control.Status(ctx)
	if err != nil {
		return err
	}
	return out.Result(status, func(w io.Writer) { printDaemonStatus(w, status) })
}

func daemonStop(ctx context.Context, c *cli.Command) error {
	if err := daemon_control.Stop(ctx); err != nil {
		return err
	}
	ui.OutputFrom(ctx).Success("daemon shutdown requested")
	return nil
}

func printDaemonStatus(w io.Writer, st cli_out.DaemonStatus) {
	if st.Status != daemon_control.StatusRunning {
		_, _ = fmt.Fprintln(w, st.Status)
		return
	}
	_, _ = fmt.Fprintf(w, "running\t%s\t%d\t%d\n", *st.Version, *st.PID, *st.Watchers)
}

func daemonStatus(ctx context.Context, c *cli.Command) error {
	if c.Bool("verbose") {
		return daemonState(ctx)
	}
	status, err := daemon_control.Status(ctx)
	if err != nil {
		return err
	}
	out := ui.OutputFrom(ctx)
	switch status.Status {
	case daemon_control.StatusRunning:
		out.Success("treemand %s — pid=%d watchers=%d", ui.Bold(*status.Version), *status.PID, *status.Watchers)
	case daemon_control.StatusProtocolMismatch:
		out.Warn("treemand protocol mismatch")
		out.Hint("%s", *status.Error)
	case daemon_control.StatusError:
		out.Warn("treemand answered with an error")
		out.Hint("%s", *status.Error)
	default:
		out.Warn("daemon not running")
		out.Hint("start it with: treeman daemon start")
		out.Hint("or auto-launch on login: treeman daemon install")
	}
	if err := out.Result(status, func(w io.Writer) { printDaemonStatus(w, status) }); err != nil {
		return err
	}
	// A stopped daemon is a status, not an error — unless the caller is
	// a script gate that needs a distinct signal.
	if status.Status != daemon_control.StatusRunning && c.Bool("fail-if-down") {
		return cli_err.Classify(cli_err.KindDaemonUnavailable, fmt.Errorf("treemand is %s", status.Status))
	}
	return nil
}

// daemonInstall writes the user-mode unit/plist appropriate for
// the host OS and enables it. Linux gets a systemd-user unit; macOS
// gets a LaunchAgent plist + `launchctl bootload`.
func daemonInstall(ctx context.Context, c *cli.Command) error {
	install := daemon_control.InstallSystemd
	if runtime.GOOS == "darwin" {
		install = daemon_control.InstallLaunchd
	}
	return reportDaemonUnit(ctx, install)
}

func daemonUninstall(ctx context.Context, _ *cli.Command) error {
	if err := ui.RequireConfirmation("remove the treemand systemd/launchd auto-start unit?", ui.AnswerNo); err != nil {
		return err
	}
	uninstall := daemon_control.UninstallSystemd
	if runtime.GOOS == "darwin" {
		uninstall = daemon_control.UninstallLaunchd
	}
	return reportDaemonUnit(ctx, uninstall)
}

// reportDaemonUnit runs a daemonctl install or uninstall of the
// auto-start unit (shared with the MCP daemon_control tool) and reports
// its summary on stderr.
func reportDaemonUnit(ctx context.Context, change func(context.Context) (string, error)) error {
	msg, err := change(ctx)
	if err != nil {
		return err
	}
	ui.OutputFrom(ctx).Success("%s", msg)
	return nil
}

// daemonAutoStartInstalled reports whether a systemd-user or launchd
// auto-start unit for treemand is already on disk. Used by `treeman
// init` to suppress the "install the daemon" hint when the user has
// already set it up (or has it managed declaratively, e.g. by
// home-manager). Existence-only — does not check whether the unit is
// currently active.
func daemonAutoStartInstalled() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	candidates := []string{
		filepath.Join(home, ".config", "systemd", "user", "treemand.service"),
		filepath.Join(home, "Library", "LaunchAgents", daemon_control.LaunchdLabel+".plist"),
	}
	for _, p := range candidates {
		if _, err := os.Lstat(p); err == nil {
			return true
		}
	}
	return false
}

// slugForPath returns the slug treeman uses for path. The main checkout
// goes through the identity decision prepare uses (#167): with
// main_worktree enabled, or an active main row, its slug is the main
// one, and slug.For would name a worktree no prepare ever touches. A
// linked worktree's slug is its registered one, kept across a move
// (#238). Any other path (a subdirectory, a path outside a git repo)
// keeps slug.For.
func slugForPath(ctx context.Context, path, branch string) (slug.Slug, slug.RedisDBRange, error) {
	repoRoot, err := git_env.MainRoot(ctx, path)
	if errors.Is(err, git_env.ErrNoMainRoot) {
		return slug.For(path, branch), slug.DefaultRedisDBRange(), nil
	}
	if err != nil {
		return slug.Slug{}, slug.RedisDBRange{}, err
	}
	isMain := fs_path.Canonical(repoRoot) == fs_path.Canonical(path)
	isLinked := !isMain && git_env.IsLinkedWorktree(path)
	wtRoot := repoRoot
	if isLinked {
		wtRoot = path
	}
	cfg, err := resolve.LoadResolvedForWorktree(repoRoot, wtRoot)
	if err != nil {
		return slug.Slug{}, slug.RedisDBRange{}, fmt.Errorf("load resolved config: %w", err)
	}
	window := cfg.RedisDBRange()
	if !isMain && !isLinked {
		return slug.For(path, branch), window, nil
	}
	st, err := openDefaultStore(ctx)
	if err != nil {
		return slug.Slug{}, slug.RedisDBRange{}, err
	}
	defer func() { _ = st.Close() }()
	if isLinked {
		sl, err := worktree.RegisteredSlug(ctx, st, path)
		if err != nil {
			return slug.Slug{}, slug.RedisDBRange{}, err
		}
		return sl, window, nil
	}
	repoID, err := st.LookupRepoID(ctx, repoRoot)
	if err != nil {
		return slug.Slug{}, slug.RedisDBRange{}, fmt.Errorf("look up repo %s: %w", repoRoot, err)
	}
	id, err := worktree.PlanIdentity(ctx, st, &cfg, repoRoot, repoRoot, branch, repoID)
	if err != nil {
		return slug.Slug{}, slug.RedisDBRange{}, err
	}
	return id.Slug, window, nil
}

// InitCmd — `treeman init` scaffolds a `.treeman.yaml` tailored to
// what the cwd looks like:
//
//   - Markers (artisan, package.json, composer.json, go.mod, …)
//     decide which framework block to emit.
//   - Lockfiles (composer.lock, yarn.lock, pnpm-lock.yaml,
//     package-lock.json, bun.lockb, deno.lock, go.sum) decide which
//     package-manager + JS-runtime install lines go in the
//     postcreate hook groups.
//   - The `hooks.postcreate` block uses groups so installs run in
//     parallel (e.g. composer + yarn root + yarn frontend three
//     groups, each sequenced inside) — matches the "sequence-within-
//     group, parallel-across-groups" contract.
//
// Errors only when `.treeman.yaml` already exists without `--force`.
// Detection is best-effort: emit what we can, comment what we can't.
func InitCmd() *cli.Command {
	return withSeeAlso(withExamples(withResult[cli_out.Scaffold](&cli.Command{
		Name:  "init",
		Usage: "Scaffold a tailored .treeman.yaml config",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "force", Usage: "overwrite an existing config file"},
			&cli.BoolFlag{
				Name:    "global",
				Aliases: []string{"g"},
				Usage:   "scaffold the user-global ~/.config/treeman/config.yaml (machine-wide defaults) instead of a per-repo .treeman.yaml",
			},
			&cli.StringFlag{
				Name:    initEngineFlag,
				Aliases: []string{"e"},
				Usage:   "comma-separated engines to activate in stores: (e.g. mysql,postgres,redis) — emits minimal blocks when detection found no framework",
			},
			&cli.BoolFlag{
				Name:    "interactive",
				Aliases: []string{"i"},
				Usage:   "pick engines from a terminal picker instead of --engine (needs a terminal)",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			if c.Bool("global") {
				return initGlobalAction(ui.OutputFrom(ctx), c)
			}
			return initRepoAction(ui.OutputFrom(ctx), c)
		},
	}),
		`treeman init`,
		`treeman init --engine mysql,postgres`,
		`treeman init --global`,
	), "treeman config schema --install", "treeman doctor")
}

// initRepoAction scaffolds .treeman.yaml for the repo rooted at cwd:
// detection-driven template, optional --engine/--interactive databases
// activation, immediate load-validation, and the first-run hints.
// Inside a monorepo subdir (#66) it scaffolds a hierarchical fragment
// instead — but only when the root already has a config; a fragment
// without a root config would be silently inert for repo-wide reads,
// so init refuses and points at the root.
func initRepoAction(out *ui.Output, c *cli.Command) error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve the current directory to scaffold .treeman.yaml in: %w", err)
	}
	if err := guardSubdirInit(out, cwd); err != nil {
		return err
	}
	reg, err := init_gen.ScaffoldRegistry()
	if err != nil {
		return err
	}
	detected := reg.DetectAll(cwd)
	engines := enginesForScaffold(c)
	if c.Bool("interactive") && len(engines) == 0 {
		if engines, err = pickEngines(); err != nil {
			return err
		}
	}
	target, created, body, err := init_gen.WriteYAML(cwd, c.Bool("force"), detected)
	if err != nil {
		return err
	}
	if len(engines) > 0 {
		if err := init_gen.AppendEngines(target, engines); err != nil {
			return err
		}
		if body, err = readFileString(target); err != nil {
			return err
		}
	}
	printInitSummary(out, detected, engines)
	out.Success("wrote %s", target)
	out.Hint("review the generated stores:/hooks: blocks before first create")
	// First-run guard (#71): the scaffold must load. A failure
	// here is a template regression — surface it now instead of
	// at the user's first `worktree create`. A subdir fragment loads
	// through the worktree path so the hierarchical merge sees it.
	var loadErr error
	if root, rerr := DiscoverRepoRoot(cwd); rerr == nil && root != cwd {
		_, loadErr = resolve.LoadResolvedForWorktree(root, cwd)
	} else {
		_, loadErr = resolve.LoadResolved(cwd)
	}
	if loadErr != nil {
		return fmt.Errorf("the scaffolded config does not load (report this): %w", loadErr)
	}
	if !daemonAutoStartInstalled() {
		out.Hint("install the daemon (one-time): treeman daemon install")
	}
	out.Hint("create a worktree:               treeman worktree create <branch>")
	out.Hint("install JSON Schema (editors):   treeman config schema --install")
	out.Hint("shell completions (one-time):    source <(treeman completion zsh)  # or bash/fish/pwsh")
	return printScaffold(out, cli_out.Scaffold{
		Path: target, Scope: "repo", Created: created, Bytes: len(body),
		Detected: cli_out.Strings(framework.Names(detected)), Engines: cli_out.Strings(engines),
	})
}

// printScaffold prints the result of an init: the config file written.
func printScaffold(out *ui.Output, doc cli_out.Scaffold) error {
	return out.Result(doc, func(w io.Writer) { printLines(w, []string{doc.Path}) })
}

// printInitSummary reports what detection + engine activation decided.
func printInitSummary(out *ui.Output, detected []framework.Spec, engines []string) {
	switch {
	case len(detected) > 0:
		out.Info("detected: %s", strings.Join(framework.Names(detected), ", "))
	case len(engines) > 0:
		out.Info("activated stores: for %s (--engine)", strings.Join(engines, ", "))
	default:
		out.Warn("no migration framework detected — no stores: block was written")
		out.Hint("activate one non-interactively:  treeman init --force --engine mysql,postgres")
		out.Hint("or pick from a picker:            treeman init --force --interactive")
	}
}

// guardSubdirInit implements the monorepo-subdir guardrail (#66):
// `init` inside a repo subdir scaffolds a hierarchical fragment, which
// only works when the root config already exists — refuse otherwise,
// pointing at the root.
func guardSubdirInit(out *ui.Output, cwd string) error {
	root, err := DiscoverRepoRoot(cwd)
	if err != nil {
		root = ""
	}
	if root == "" || root == cwd {
		// Not inside a recognizable repo (or already at its root) — the
		// plain scaffold path handles both, errors included.
		return nil
	}
	if _, statErr := os.Stat(filepath.Join(root, ".treeman.yaml")); statErr != nil {
		rel, _ := filepath.Rel(root, cwd)
		return fmt.Errorf(
			"%s is inside the treeman repo rooted at %s, which has no .treeman.yaml yet — run `treeman init` at the repo root first; a %s fragment only extends the root config",
			cwd,
			root,
			filepath.Join(rel, ".treeman.yaml"),
		)
	}
	rel, _ := filepath.Rel(root, cwd)
	out.Info("scaffolding a hierarchical fragment: it applies to worktrees under %s only", rel)
	return nil
}

// initEngineFlag names the `init` flag that activates engines without
// the picker.
const initEngineFlag = "engine"

// enginesForScaffold parses --engine (comma-separated, trimmed).
func enginesForScaffold(c *cli.Command) []string {
	raw := c.String(initEngineFlag)
	if raw == "" {
		return nil
	}
	var engines []string
	for eng := range strings.SplitSeq(raw, ",") {
		eng = strings.TrimSpace(eng)
		if eng != "" {
			engines = append(engines, eng)
		}
	}
	return engines
}

// pickEngines runs the terminal multi-select over the engine families
// treeman can scaffold. Empty selection = "leave databases commented".
func pickEngines() ([]string, error) {
	items := []string{
		"mysql      — MySQL / MariaDB / TiDB",
		"postgres   — PostgreSQL",
		"mongodb    — MongoDB",
		"redis      — Redis / Valkey / Dragonfly",
		"elasticsearch — Elasticsearch / OpenSearch",
	}
	values := []string{"mysql", "postgres", "mongodb", "redis", "elasticsearch"}
	res, err := tui.MultiSelect(items, tui.Options{
		Argument: "--" + initEngineFlag,
		Prompt:   "engines to activate in stores: (tab marks, enter confirms, esc = none)",
		Values:   values,
	})
	switch {
	case errors.Is(err, tui.ErrAborted), errors.Is(err, tui.ErrCanceled):
		return nil, nil
	case err != nil:
		return nil, err
	}
	var engines []string
	for _, idx := range res.Indices {
		if idx >= 0 && idx < len(values) {
			engines = append(engines, values[idx])
		}
	}
	return engines, nil
}

func readFileString(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// initGlobalAction scaffolds the user-global config.yaml and installs
// the matching global-scoped JSON Schema beside it so editors validate
// against the narrower key set (repo-only keys flagged as unknown).
func initGlobalAction(out *ui.Output, c *cli.Command) error {
	target, created, body, err := init_gen.WriteGlobalYAML(c.Bool("force"))
	if err != nil {
		return err
	}
	// Install the global-scoped schema next to the config and point its
	// modeline at it. Install resolves the modeline file from the target,
	// so for TargetGlobal it edits the global config we just wrote.
	schemaPath, _, err := schema.Install("", schema.TargetGlobal)
	if err != nil {
		return fmt.Errorf("install the global config schema next to %s: %w", target, err)
	}
	out.Success("wrote %s", target)
	out.Hint("installed global schema:          %s", schemaPath)
	out.Hint("machine-wide defaults only — repo-specific blocks go in each .treeman.yaml")
	return printScaffold(out, cli_out.Scaffold{
		Path: target, Scope: "global", Created: created, Bytes: len(body),
		Detected: []string{}, Engines: []string{}, Schema: &schemaPath,
	})
}

// detectBranchOfWorktree reads the worktree's HEAD file (fork-free)
// and returns the branch or "".
func detectBranchOfWorktree(worktree string) string {
	return git_env.DetectBranch(context.Background(), worktree)
}
