package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/migrations/framework"
	"github.com/stubbedev/treeman/internal/migrations/testfw"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/schema"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
	wtpkg "github.com/stubbedev/treeman/internal/wt"
	"github.com/stubbedev/treeman/internal/wtreg"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// registerReadTools binds every read-only tool to the server.
// Reads never mutate state (no shell commands, no SQLite writes,
// no file modifications) so they're always available.
func registerReadTools(srv *mcpsdk.Server) {
	registerCoreReadTools(srv)
	registerWorktreeReadTools(srv)
	registerLogsReadTools(srv)
	registerDaemonReadTools(srv)
	registerPlanningReadTools(srv)
	registerEngineReadTools(srv)
	registerSyncReadTools(srv)
}

// registerCoreReadTools binds the four "always-on" tools agents reach for
// first: doctor + the three .treeman.yaml inspectors.
func registerCoreReadTools(srv *mcpsdk.Server) {
	addTool(srv, &mcpsdk.Tool{
		Name:        "doctor",
		Description: "Run treeman health checks — daemon, .treeman.yaml load, JSON schema install, framework detection, registry/git drift. Call this first whenever something is wrong. Returns ok|warn|fail|skip per check + a remediation hint. Pass fix=true to auto-remediate the fixable checks (schema reinstall, registry repair) and re-probe.",
		Annotations: writeAnno("Run treeman doctor", false, true, true),
	}, doctorTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "config_locate",
		Description: "List where every config treeman reads lives — the user-global config (~/.config/treeman/config.yaml), the repo .treeman.yaml, and the repo-local .treeman.local.yaml — with exists + bytes per file. Call this first when you need to know WHICH file to edit (global vs repo). The loader merges them global → repo → repo-local.",
		Annotations: readOnlyAnno("Locate config files", false),
	}, configLocateTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "config_get",
		Description: "Read a config. scope=repo (default — the layered/resolved .treeman.yaml view) | global (~/.config/treeman/config.yaml alone). Always call before config_set/config_write/config_unset/config_diff. Pass resolved=true (repo scope only) for the post-substitution view (env vars + connection strings rendered) — credentials are redacted.",
		Annotations: readOnlyAnno("Get config", false),
	}, configGetTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "config_validate",
		Description: "Confirm a config still parses + validates. scope=repo (default — layered .treeman.yaml) | global (~/.config/treeman/config.yaml standalone). Use after any manual edit (outside MCP) — config_write/config_set/config_unset already validate inline.",
		Annotations: readOnlyAnno("Validate config", false),
	}, configValidateTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "config_schema",
		Description: "Get the JSON Schema for treeman config (reflected from config.Config). scope=repo (default, .treeman.yaml keys) | global (~/.config/treeman/config.yaml keys) | full. Repo and global accept different key subsets — daemon/snapshots/logs/status/notifications are global-only; databases/patches/hooks/main_worktree/env_sources are repo-only.",
		Annotations: readOnlyAnno("Get config schema", false),
	}, configSchemaTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "config_diff",
		Description: "Preview the effect of a proposed config body — returns added/removed/changed dotted paths. scope=repo (default — diff against .treeman.yaml) | global (diff against ~/.config/treeman/config.yaml). Call before config_write. Parse errors short-circuit the diff.",
		Annotations: readOnlyAnno("Diff config", false),
	}, configDiffTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "config_history",
		Description: "List stored generations of a config — every config_set/config_write/config_unset/config_delete/main-enable snapshots the prior content into SQLite (newest-first). scope=repo (default — .treeman.yaml) | global (~/.config/treeman/config.yaml). Returns {generation, created_at, bytes}. Pair with config_restore to roll back a bad edit.",
		Annotations: readOnlyAnno("List config history", false),
	}, configHistoryTool)
}

// registerWorktreeReadTools binds the worktree-introspection tools.
func registerWorktreeReadTools(srv *mcpsdk.Server) {
	addTool(srv, &mcpsdk.Tool{
		Name:        "worktree_list",
		Description: "List active worktrees (slug, branch, path) from the registry. Use to discover slugs before worktree_show / worktree_delete / scoping logs_query. Capped at limit (default 200).",
		Annotations: readOnlyAnno("List worktrees", false),
	}, worktreeListTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "worktree_show",
		Description: "Show the full dossier for one worktree: slug, branch, path, ports, branch_scoped active-namespace, recent events. Call before prepare_run/hook_run to confirm the worktree exists + reached finalize.",
		Annotations: readOnlyAnno("Show worktree", false),
	}, worktreeShowTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "branch_scoped_status",
		Description: "Inspect every branch_scoped DB — active namespace, occupying branch, resumable durable copies. Use to answer \"which branches can I resume?\" and \"why did the swap re-seed?\". No-op when no DBs are branch_scoped.",
		Annotations: readOnlyAnno("Inspect branch-scoped status", true),
	}, branchScopedStatusTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "branches_list",
		Description: "List local + origin-only branches, annotated with which already occupy a worktree. Call before worktree_create to pick an unoccupied branch. For the full create flow use the worktree-setup prompt. Capped at limit (default 200).",
		Annotations: readOnlyAnno("List branches", true),
	}, branchesListTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "slug_compute",
		Description: "Preview the slug treeman will derive for a worktree path — which DB / redis prefix / index suffix the new worktree gets. Call before worktree_create.",
		Annotations: readOnlyAnno("Compute slug", false),
	}, slugComputeTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "fw_detect",
		Description: "Detect migration + test frameworks in the repo. Call before init_repo to know which scaffold template will be used.",
		Annotations: readOnlyAnno("Detect frameworks", true),
	}, fwDetectTool)
}

// registerLogsReadTools binds the event-log tools.
func registerLogsReadTools(srv *mcpsdk.Server) {
	addTool(srv, &mcpsdk.Tool{
		Name:        "logs_query",
		Description: "Query the SQLite event log — the PRIMARY diagnostic surface. Every prepare/finalize/teardown/hook/watcher emits events. Filters AND-combine: levels, event_types, phases, since (10m|2h|RFC3339), payload_like, run_id (8-char correlation id). To wait on a live flow use logs_wait; to debug an end-to-end prepare use the diagnose-prepare-failure prompt.",
		Annotations: readOnlyAnno("Query event log", false),
	}, logsQueryTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "logs_hooks",
		Description: "List recent hook_run rows for one worktree — command, exit code, stdout/stderr tails. Pair with hook_log_read for full bodies.",
		Annotations: readOnlyAnno("List hook runs", false),
	}, logsHooksTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "logs_wait",
		Description: "Block until min_count new events match the filter (or timeout). Use instead of polling logs_query when watching a long prepare/finalize — scope with run_id. Returns matched events; on timeout, whatever arrived + timed_out=true. For live streaming via MCP progress notifications, prefer logs_subscribe.",
		Annotations: readOnlyAnno("Wait for events", false),
	}, logsWaitTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "logs_subscribe",
		Description: "Live-stream events as they arrive via MCP progress notifications. Prefers push mode (streaming RPC subscription to the daemon, zero polling); falls back to 500ms SQLite polling when the daemon is unreachable. Each matching event becomes a notifications/progress + notifications/message; the final return carries the collected batch + a mode field (push|poll). Same filter shape as logs_wait.",
		Annotations: readOnlyAnno("Stream events live", false),
	}, logsSubscribeTool)
}

// registerDaemonReadTools binds the daemon-probe tools.
func registerDaemonReadTools(srv *mcpsdk.Server) {
	addTool(srv, &mcpsdk.Tool{
		Name:        "daemon_status",
		Description: "Check treemand: version, PID, watcher count. Returns status=running|not-running. Call before any daemon-backed action (prepare_run, worktree_create). If not-running, follow with daemon_control(action=\"start\"). For the rich runtime view (in-flight prepares, queued teardowns, backoff timers), use daemon_state.",
		Annotations: readOnlyAnno("Check daemon status", true),
	}, daemonStatusTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "daemon_state",
		Description: "Inspect treemand's runtime state — currently-running finalize/teardown goroutines (with age), watcher set (repo + per-worktree + lifecycle), per-repo sync backoff timers, last-skip reasons. Use to answer \"is the daemon already busy with this worktree?\" without scanning logs.",
		Annotations: readOnlyAnno("Inspect daemon state", true),
	}, daemonStateTool)
}

// registerPlanningReadTools binds the snapshot + fingerprint + prepare-plan
// tools — the agent's view of "what would prepare do, what's cached".
func registerPlanningReadTools(srv *mcpsdk.Server) {
	addTool(srv, &mcpsdk.Tool{
		Name:        "snapshots_list",
		Description: "List cached snapshots (template DBs) for the repo. Call before snapshots_purge to preview what will be wiped, or before snapshots_inspect for drilldown. For orphan-only sweeps use the cache-cleanup prompt. Capped at limit (default 100).",
		Annotations: readOnlyAnno("List snapshots", false),
	}, snapshotsListTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "inputs_fingerprint",
		Description: "Compute the per-database input-hash breakdown + check whether a matching snapshot exists. Use to answer \"why did prepare cold-build instead of cache-hit?\". Pair with snapshots_inspect on the expected fingerprint. Set probe_engine=true for a cache-comparable engine_version (slower).",
		Annotations: readOnlyAnno("Inspect input hashes", true),
	}, inputsFingerprintTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "prepare_dry_run",
		Description: "Render the prepare pipeline plan for a worktree WITHOUT executing — per-database: rendered source-db name, dump files that would be loaded, migrate + seed commands (with env), fanout count, expected fingerprint. No engine I/O. Use to reason about the pipeline before invoking prepare_run, or to debug why a step ran what it did.",
		Annotations: readOnlyAnno("Plan prepare pipeline", false),
	}, prepareDryRunTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "prompts_list",
		Description: "List every MCP prompt treeman registers — name, title, description, arguments, and a when-to-use trigger phrase. Use when the client doesn't surface MCP prompts prominently and you want to discover the canned multi-step workflows (diagnose-prepare-failure, worktree-setup, bootstrap-new-repo, …) without invoking each one.",
		Annotations: readOnlyAnno("List prompts", false),
	}, promptsListTool)
}

// ─── doctor ───────────────────────────────────────────────────────

type (
	doctorIn struct {
		Fix bool `json:"fix,omitempty" jsonschema:"auto-apply remediations for the fixable checks (schema → schema_install, registry → registry_repair), then re-probe so the returned status reflects the post-fix state"`
	}
	doctorOut struct {
		Results []doctorResult `json:"results"`
		Fixed   bool           `json:"fixed,omitempty"`
	}
)

type doctorResult struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok|warn|fail|skip
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
}

func doctorTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in doctorIn) (*mcpsdk.CallToolResult, doctorOut, error) {
	results := runDoctorChecks(ctx)
	if in.Fix {
		results = applyDoctorFixes(ctx, results)
		return nil, doctorOut{Results: results, Fixed: true}, nil
	}
	return nil, doctorOut{Results: results}, nil
}

// applyDoctorFixes remediates the auto-fixable warn/fail checks (schema
// → reinstall, registry → repair) and re-probes each so the returned
// status reflects the post-fix state. Mirrors the CLI's `doctor --fix`.
func applyDoctorFixes(ctx context.Context, results []doctorResult) []doctorResult {
	repoRoot, _ := resolveRepo(ctx, "")
	if repoRoot == "" {
		return results
	}
	for i, r := range results {
		if r.Status == "ok" || r.Status == "skip" {
			continue
		}
		switch r.Name {
		case "schema":
			if _, _, err := schema.Install(repoRoot, schema.TargetRepo); err != nil {
				results[i].Hint = fmt.Sprintf("fix failed: %v", err)
				continue
			}
			results[i] = checkSchema(repoRoot)
		case "registry":
			st, err := openStore(ctx)
			if err != nil {
				results[i].Hint = fmt.Sprintf("fix failed: %v", err)
				continue
			}
			_, err = wtreg.Repair(ctx, st, repoRoot, detectBranch)
			_ = st.Close()
			if err != nil {
				results[i].Hint = fmt.Sprintf("fix failed: %v", err)
				continue
			}
			results[i] = checkRegistry(ctx, repoRoot)
		case "snapshots":
			cfg, err := resolve.LoadResolved(repoRoot)
			if err != nil {
				results[i].Hint = fmt.Sprintf("fix failed: %v", err)
				continue
			}
			st, err := openStore(ctx)
			if err != nil {
				results[i].Hint = fmt.Sprintf("fix failed: %v", err)
				continue
			}
			orphans, ferr := snapshot.FindOrphans(ctx, &cfg, st)
			_ = st.Close()
			if ferr != nil {
				results[i].Hint = fmt.Sprintf("fix failed: %v", ferr)
				continue
			}
			if _, errs := snapshot.DropOrphans(ctx, &cfg, orphans); len(errs) > 0 {
				results[i].Hint = fmt.Sprintf("fix failed: %v", errors.Join(errs...))
				continue
			}
			results[i] = checkSnapshots(ctx, repoRoot)
		}
	}
	return results
}

func runDoctorChecks(ctx context.Context) []doctorResult {
	repoRoot, _ := resolveRepo(ctx, "")
	out := []doctorResult{checkDaemon(ctx)}
	if repoRoot == "" {
		return append(out, doctorResult{Name: "repo", Status: "skip", Detail: "not inside a git repo — repo-scoped checks skipped"})
	}
	out = append(out,
		checkConfig(repoRoot),
		checkSchema(repoRoot),
		checkFrameworks(repoRoot),
		checkRegistry(ctx, repoRoot),
		checkSnapshots(ctx, repoRoot),
	)
	return out
}

// checkSnapshots mirrors the CLI doctor's snapshots probe: cache row
// count vs cap, recorded size, spare-pool count, and ORPHAN templates
// (engine-side `_tm_*` namespaces with no snapshots row — stranded by
// a crash between SnapshotCreate and RecordSnapshot; doctor --fix /
// fix=true reclaims them).
func checkSnapshots(ctx context.Context, repoRoot string) doctorResult {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return doctorResult{Name: "snapshots", Status: "skip", Detail: "config not loadable: " + err.Error()}
	}
	if len(cfg.Databases) == 0 {
		return doctorResult{Name: "snapshots", Status: "skip", Detail: "no databases configured"}
	}
	st, err := openStore(ctx)
	if err != nil {
		return doctorResult{Name: "snapshots", Status: "fail", Detail: err.Error()}
	}
	defer func() { _ = st.Close() }()

	fail := func(what string, err error) doctorResult {
		return doctorResult{Name: "snapshots", Status: "fail", Detail: fmt.Sprintf("%s for %s: %v", what, repoRoot, err)}
	}
	repoID, err := st.LookupRepoID(ctx, repoRoot)
	if err != nil {
		return fail("look up repo", err)
	}
	snaps, err := st.ListSnapshotsForRepo(ctx, repoID)
	if err != nil {
		return fail("list cached templates", err)
	}
	totalBytes, err := st.SumSnapshotBytes(ctx)
	if err != nil {
		return fail("sum recorded template sizes", err)
	}
	detail := fmt.Sprintf("%d cached template(s) (cap %d), %.1f MiB recorded across repos",
		len(snaps), cfg.Snapshots.CapPerRepo, float64(totalBytes)/(1<<20))
	footprint, err := snapshot.FootprintSummary(ctx, &cfg)
	if footprint != "" {
		detail += "; " + footprint
	}
	if err != nil {
		return doctorResult{Name: "snapshots", Status: "warn", Detail: detail + "; measure the engine-side footprint: " + err.Error()}
	}
	counts, err := snapshot.SpareCounts(ctx, &cfg)
	if err != nil {
		return fail("count pre-warmed spares", err)
	}
	if len(counts) > 0 {
		total := 0
		for _, n := range counts {
			total += n
		}
		detail += fmt.Sprintf(", %d pre-warmed spare(s) across %d template(s)", total, len(counts))
	}

	orphans, oerr := snapshot.FindOrphans(ctx, &cfg, st)
	if oerr != nil {
		return doctorResult{
			Name:   "snapshots",
			Status: "warn",
			Detail: detail + " — orphan probe incomplete: " + oerr.Error(),
			Hint:   "an engine was unreachable; start it and re-run doctor",
		}
	}
	if len(orphans) > 0 {
		names := make([]string, 0, len(orphans))
		for _, o := range orphans {
			names = append(names, fmt.Sprintf("%s:%s", o.Family, o.Name))
		}
		return doctorResult{
			Name:   "snapshots",
			Status: "warn",
			Detail: fmt.Sprintf("%s; %d ORPHAN template(s) holding disk: %s", detail, len(orphans), strings.Join(names, ", ")),
			Hint:   "reclaim with doctor fix=true",
		}
	}
	return doctorResult{Name: "snapshots", Status: "ok", Detail: detail}
}

func checkDaemon(ctx context.Context) doctorResult {
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodStatus})
	if errors.Is(err, rpc.ErrDaemonUnreachable) {
		return doctorResult{Name: "daemon", Status: "warn", Detail: "not reachable", Hint: "treeman daemon start"}
	}
	if err != nil {
		return doctorResult{Name: "daemon", Status: "fail", Detail: "status request failed: " + err.Error()}
	}
	if resp.Kind == rpc.KindError {
		return doctorResult{Name: "daemon", Status: "fail", Detail: resp.Message}
	}
	return doctorResult{
		Name:   "daemon",
		Status: "ok",
		Detail: fmt.Sprintf("treemand %s pid=%d watchers=%d", resp.DaemonVersion, resp.Pid, resp.WatcherCount),
	}
}

func checkConfig(repoRoot string) doctorResult {
	p := filepath.Join(repoRoot, ".treeman.yaml")
	if _, err := os.Stat(p); err != nil {
		return doctorResult{Name: "config", Status: "warn", Detail: ".treeman.yaml not found in " + repoRoot, Hint: "treeman init"}
	}
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return doctorResult{Name: "config", Status: "fail", Detail: err.Error()}
	}
	return doctorResult{Name: "config", Status: "ok", Detail: fmt.Sprintf("loaded %s (%d databases)", p, len(cfg.Databases))}
}

func checkSchema(repoRoot string) doctorResult {
	ref := schema.ReadModeline(repoRoot)
	modelineDetail := ""
	if ref != "" {
		ok, detail := schema.ProbeRef(repoRoot, ref)
		if ok {
			return doctorResult{Name: "schema", Status: "ok", Detail: "modeline → " + detail}
		}
		modelineDetail = detail
	}

	if gp, err := schema.GlobalPath(); err == nil {
		if _, err := os.Stat(gp); err == nil {
			return doctorResult{Name: "schema", Status: "ok", Detail: "global install → " + gp}
		}
	}
	repoPath := filepath.Join(repoRoot, "schemas", "treeman.schema.json")
	if _, err := os.Stat(repoPath); err == nil {
		return doctorResult{Name: "schema", Status: "ok", Detail: "repo file → " + repoPath}
	}
	if modelineDetail != "" {
		return doctorResult{Name: "schema", Status: "warn", Detail: "modeline unresolved: " + modelineDetail, Hint: "schema_install"}
	}
	return doctorResult{Name: "schema", Status: "warn", Detail: "no schema installed", Hint: "schema_install"}
}

func checkFrameworks(repoRoot string) doctorResult {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return doctorResult{Name: "framework", Status: "fail", Detail: "load config of " + repoRoot + ": " + err.Error()}
	}
	detected := framework.RegistryFor(&cfg).DetectAll(repoRoot)
	if len(detected) == 0 {
		return doctorResult{Name: "framework", Status: "warn", Detail: "no migration framework detected"}
	}
	names := make([]string, 0, len(detected))
	for _, s := range detected {
		names = append(names, s.Name)
	}
	return doctorResult{Name: "framework", Status: "ok", Detail: strings.Join(names, ", ")}
}

func checkRegistry(ctx context.Context, repoRoot string) doctorResult {
	st, err := openStore(ctx)
	if err != nil {
		return doctorResult{Name: "registry", Status: "fail", Detail: err.Error()}
	}
	defer func() { _ = st.Close() }()
	drift, registered, err := wtreg.DetectDrift(ctx, st, repoRoot, detectBranch)
	if err != nil {
		return doctorResult{Name: "registry", Status: "fail", Detail: err.Error()}
	}
	if drift.InSync() {
		return doctorResult{Name: "registry", Status: "ok", Detail: fmt.Sprintf("%d worktree(s) synced with git", registered)}
	}
	return doctorResult{Name: "registry", Status: "warn", Detail: drift.Summary(), Hint: wtreg.DriftHint}
}

// ─── config_get / validate / schema ───────────────────────────────

type configGetIn struct {
	Repo     string `json:"repo,omitempty"     jsonschema:"repo root override (defaults to cwd)"`
	Resolved bool   `json:"resolved,omitempty" jsonschema:"include resolved connection strings (repo scope only)"`
	Scope    string `json:"scope,omitempty"    jsonschema:"repo (default — .treeman.yaml) | global (~/.config/treeman/config.yaml)"`
}

// configGetTool returns the loaded config as a map so the SDK's
// schema inference doesn't walk into config.Config (which uses
// invopop-style jsonschema tags incompatible with jsonschema-go).
//
// Resolved connection strings carry embedded passwords. Before
// returning, the payload is round-tripped through redactSecrets so
// `mysql://user:pw@host` style userinfo and `password: "..."` key/
// value pairs are scrubbed. LLM clients see structure + which
// secrets exist, never the literal values.
func configGetTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in configGetIn) (*mcpsdk.CallToolResult, map[string]any, error) {
	// Global scope reads the user-global config alone (no repo/env-file
	// overlay) — `resolved` and connection-string substitution are
	// repo-only and silently ignored here.
	if strings.EqualFold(in.Scope, "global") {
		path, ok := config.GlobalConfigPath()
		if !ok {
			return nil, nil, errors.New("cannot resolve global config path (no home dir)")
		}
		cfg, err := config.LoadGlobal()
		if err != nil {
			return nil, nil, err
		}
		out, err := redactMap(map[string]any{"scope": "global", "path": path, "config": cfg})
		return nil, out, err
	}
	if in.Scope != "" && !strings.EqualFold(in.Scope, "repo") {
		return nil, nil, fmt.Errorf("invalid scope %q (want repo|global)", in.Scope)
	}
	repoRoot, err := resolveRepo(ctx, in.Repo)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]any{"scope": "repo", "repo": repoRoot, "config": cfg}
	if in.Resolved {
		out["resolved"] = resolve.Resolve(&cfg, repoRoot)
	}
	redactedOut, err := redactMap(out)
	return nil, redactedOut, err
}

// redactMap round-trips `m` through JSON and redacts it structurally:
// values under secret-named keys go, and credentials are scrubbed from
// every other string however deeply nested. Cheap: configs are small
// and this only runs on tool invocation.
func redactMap(m map[string]any) (map[string]any, error) {
	b, err := redactedJSON(m, false)
	if err != nil {
		return nil, fmt.Errorf("redact config: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("redact config: %w", err)
	}
	return out, nil
}

type configHistoryIn struct {
	Repo  string `json:"repo,omitempty"  jsonschema:"repo root override (defaults to cwd)"`
	Scope string `json:"scope,omitempty" jsonschema:"repo (default — .treeman.yaml) | global (~/.config/treeman/config.yaml)"`
}
type configGenerationOut struct {
	Generation int64  `json:"generation"`
	CreatedAt  string `json:"created_at"`
	Bytes      int    `json:"bytes"`
}
type configHistoryOut struct {
	Repo        string                `json:"repo"`
	Path        string                `json:"path"`
	Generations []configGenerationOut `json:"generations"`
}

func configHistoryTool(
	ctx context.Context,
	_ *mcpsdk.CallToolRequest,
	in configHistoryIn,
) (*mcpsdk.CallToolResult, configHistoryOut, error) {
	p, histRoot, _, err := resolveConfigTarget(ctx, in.Scope, in.Repo)
	if err != nil {
		return nil, configHistoryOut{}, err
	}
	st, err := openStore(ctx)
	if err != nil {
		return nil, configHistoryOut{}, err
	}
	defer func() { _ = st.Close() }()
	gens, err := st.ListConfigGenerations(ctx, histRoot, p)
	if err != nil {
		return nil, configHistoryOut{}, err
	}
	out := configHistoryOut{Repo: histRoot, Path: p, Generations: make([]configGenerationOut, 0, len(gens))}
	for _, g := range gens {
		out.Generations = append(out.Generations, configGenerationOut{
			Generation: g.Generation,
			CreatedAt:  time.UnixMilli(g.CreatedAt).UTC().Format(time.RFC3339),
			Bytes:      len(g.Content),
		})
	}
	return nil, out, nil
}

type configValidateIn struct {
	Repo  string `json:"repo,omitempty"`
	Scope string `json:"scope,omitempty" jsonschema:"repo (default — .treeman.yaml, layered) | global (~/.config/treeman/config.yaml alone)"`
}
type configValidateOut struct {
	OK        bool   `json:"ok"`
	Scope     string `json:"scope,omitempty"`
	Repo      string `json:"repo,omitempty"`
	Path      string `json:"path,omitempty"`
	Databases int    `json:"databases,omitempty"`
	Error     string `json:"error,omitempty"`
}

func configValidateTool(
	ctx context.Context,
	_ *mcpsdk.CallToolRequest,
	in configValidateIn,
) (*mcpsdk.CallToolResult, configValidateOut, error) {
	// Global scope validates the user-global file standalone: load it
	// (scope-checks repo-only keys), then run cross-field Validate.
	if strings.EqualFold(in.Scope, "global") {
		path, _ := config.GlobalConfigPath()
		cfg, err := config.LoadGlobal()
		if err == nil {
			err = cfg.Validate()
		}
		if err != nil {
			//nolint:nilerr // validation failure is tool output, not a transport error
			return nil, configValidateOut{
				OK:    false,
				Scope: "global",
				Path:  path,
				Error: err.Error(),
			}, nil
		}
		return nil, configValidateOut{OK: true, Scope: "global", Path: path}, nil
	}
	if in.Scope != "" && !strings.EqualFold(in.Scope, "repo") {
		return nil, configValidateOut{OK: false, Error: fmt.Sprintf("invalid scope %q (want repo|global)", in.Scope)}, nil
	}
	repoRoot, err := resolveRepo(ctx, in.Repo)
	if err != nil {
		out := configValidateOut{OK: false, Error: err.Error()}
		return nil, out, nil //nolint:nilerr // validation failure is tool output, not a transport error
	}
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		out := configValidateOut{OK: false, Scope: "repo", Repo: repoRoot, Error: err.Error()}
		return nil, out, nil //nolint:nilerr // validation failure is tool output, not a transport error
	}
	return nil, configValidateOut{OK: true, Scope: "repo", Repo: repoRoot, Databases: len(cfg.Databases)}, nil
}

type configSchemaIn struct {
	Scope string `json:"scope,omitempty" jsonschema:"repo (default — .treeman.yaml keys) | global (~/.config/treeman/config.yaml keys) | full (every key). Repo and global accept different key subsets."`
}

// configSchemaTool returns the JSON Schema as a map[string]any so
// the SDK serialises it as a nested object instead of the byte-array
// shape that json.RawMessage produces by default. Defaults to the
// repo-scoped schema — the one that validates `.treeman.yaml`, which is
// what an agent pre-validating a repo config body wants.
func configSchemaTool(_ context.Context, _ *mcpsdk.CallToolRequest, in configSchemaIn) (*mcpsdk.CallToolResult, map[string]any, error) {
	var sc schema.Scope
	switch strings.ToLower(in.Scope) {
	case "", "repo":
		sc = schema.ScopeRepo
	case "global":
		sc = schema.ScopeGlobal
	case "full":
		sc = schema.ScopeFull
	default:
		return nil, nil, fmt.Errorf("invalid scope %q (want repo|global|full)", in.Scope)
	}
	b, err := schema.RenderScoped(sc)
	if err != nil {
		return nil, nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, nil, err
	}
	return nil, map[string]any{"schema": out, "scope": string(sc)}, nil
}

// ─── worktree_list / show ─────────────────────────────────────────

type worktreeListIn struct {
	Repo  string `json:"repo,omitempty"`
	Limit int    `json:"limit,omitempty" jsonschema:"max rows returned (default 200, max 1000)"`
}
type worktreeRow struct {
	ID        int64  `json:"id"`
	RepoPath  string `json:"repo_path"`
	Path      string `json:"path"`
	Slug      string `json:"slug"`
	Branch    string `json:"branch,omitempty"`
	CreatedAt int64  `json:"created_at_ms"`
}
type worktreeListOut struct {
	Worktrees []worktreeRow `json:"worktrees"`
}

func worktreeListTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in worktreeListIn) (*mcpsdk.CallToolResult, worktreeListOut, error) {
	st, err := openStore(ctx)
	if err != nil {
		return nil, worktreeListOut{}, err
	}
	defer func() { _ = st.Close() }()
	// Worktrees mid-teardown are excluded — same contract as the CLI's
	// `worktree list`, so an agent never acts on a path that's about to
	// disappear.
	//nolint:gosec // WorktreeNotTearingDown is a compile-time constant fragment
	q := `SELECT w.id, r.path, w.path, w.slug, COALESCE(w.branch,''), w.created_at
		FROM worktrees w JOIN repos r ON r.id = w.repo_id
		WHERE w.deleted_at IS NULL AND ` + store.WorktreeNotTearingDown
	args := []any{}
	if in.Repo != "" {
		repo, err := resolveRepo(ctx, in.Repo)
		if err != nil {
			return nil, worktreeListOut{}, err
		}
		q += " AND r.path = ? COLLATE NOCASE"
		args = append(args, repo)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	q += " ORDER BY w.id LIMIT ?"
	args = append(args, limit)
	rows, err := st.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, worktreeListOut{}, err
	}
	defer func() { _ = rows.Close() }()
	var out []worktreeRow
	for rows.Next() {
		var w worktreeRow
		if err := rows.Scan(&w.ID, &w.RepoPath, &w.Path, &w.Slug, &w.Branch, &w.CreatedAt); err != nil {
			return nil, worktreeListOut{}, err
		}
		out = append(out, w)
	}
	return nil, worktreeListOut{Worktrees: out}, rows.Err()
}

type worktreeShowIn struct {
	Repo string `json:"repo,omitempty"`
	Name string `json:"name,omitempty" jsonschema:"slug, branch, or basename of the worktree; omit to resolve the worktree containing the current directory"`
}
type worktreeShowOut struct {
	Worktree worktreeRow       `json:"worktree"`
	Ports    map[string]uint16 `json:"ports,omitempty"`
	// BranchScoped lists each branch_scoped database's active namespace
	// and which branch's data currently occupies it — the swap state an
	// agent needs to reason about resume/seed behaviour.
	BranchScoped []store.ActiveBranchRow `json:"branch_scoped,omitempty"`
	Recent       []store.EventJSON       `json:"recent_events"`
}

func worktreeShowTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in worktreeShowIn) (*mcpsdk.CallToolResult, worktreeShowOut, error) {
	st, err := openStore(ctx)
	if err != nil {
		return nil, worktreeShowOut{}, err
	}
	defer func() { _ = st.Close() }()

	var w worktreeRow
	var id int64
	if in.Name == "" {
		// No name — resolve the worktree containing the current dir.
		row, rerr := worktreeRowFromCwd(ctx, st)
		if rerr != nil {
			return nil, worktreeShowOut{}, rerr
		}
		id = row.ID
		w = row
	} else {
		repoRoot, rerr := resolveRepo(ctx, in.Repo)
		if rerr != nil {
			return nil, worktreeShowOut{}, rerr
		}
		repoID, err := lookupRepoID(ctx, st, repoRoot)
		if err != nil {
			return nil, worktreeShowOut{}, err
		}
		id, err = st.LookupWorktreeID(ctx, repoID, in.Name)
		if err != nil {
			return nil, worktreeShowOut{}, fmt.Errorf("look up worktree %q in %s: %w", in.Name, repoRoot, err)
		}
		if id == 0 {
			return nil, worktreeShowOut{}, fmt.Errorf("no worktree matches %q", in.Name)
		}
		w.RepoPath = repoRoot
		if err := st.DB.QueryRowContext(ctx, `SELECT id, slug, COALESCE(branch,''), path, created_at FROM worktrees WHERE id = ?`, id).
			Scan(&w.ID, &w.Slug, &w.Branch, &w.Path, &w.CreatedAt); err != nil {
			return nil, worktreeShowOut{}, err
		}
	}

	ports, err := st.LoadWorktreePorts(ctx, id)
	if err != nil {
		return nil, worktreeShowOut{}, fmt.Errorf("load the ports of worktree #%d: %w", id, err)
	}
	branchScoped, err := st.ListActiveBranches(ctx, id)
	if err != nil {
		return nil, worktreeShowOut{}, fmt.Errorf("list the branch_scoped databases of worktree #%d: %w", id, err)
	}
	events, err := st.QueryEvents(ctx, store.EventFilter{WorktreeID: id, Limit: 50, HydrateWT: false})
	if err != nil {
		return nil, worktreeShowOut{}, fmt.Errorf("read the recent events of worktree #%d: %w", id, err)
	}
	return nil, worktreeShowOut{Worktree: w, Ports: ports, BranchScoped: branchScoped, Recent: store.EventsJSON(events)}, nil
}

// ─── branch_scoped_status ─────────────────────────────────────────

type branchScopedStatusIn struct {
	Worktree string `json:"worktree,omitempty" jsonschema:"defaults to cwd's worktree"`
	Repo     string `json:"repo,omitempty"`
}
type branchScopedStatusOut struct {
	Databases []prepare.BranchScopedDB `json:"databases"`
}

func branchScopedStatusTool(
	ctx context.Context,
	_ *mcpsdk.CallToolRequest,
	in branchScopedStatusIn,
) (*mcpsdk.CallToolResult, branchScopedStatusOut, error) {
	dbs, err := runBranchScopedStatus(ctx, in.Worktree, in.Repo)
	if err != nil {
		return nil, branchScopedStatusOut{}, err
	}
	return nil, branchScopedStatusOut{Databases: dbs}, nil
}

// worktreeRowFromCwd resolves the worktree row containing the current
// working directory by walking parent dirs. Mirrors the CLI's
// argument-free `wt show`.
func worktreeRowFromCwd(ctx context.Context, st *store.Store) (worktreeRow, error) {
	// requestCwd, not os.Getwd: over the shared HTTP transport the "current"
	// directory is the requesting client's workspace root, not the daemon's.
	cwd, err := requestCwd(ctx)
	if err != nil {
		return worktreeRow{}, err
	}
	dir, err := filepath.Abs(cwd)
	if err != nil {
		return worktreeRow{}, err
	}
	for {
		row, err := st.LookupActiveWorktreeByPath(ctx, dir)
		if err != nil {
			return worktreeRow{}, err
		}
		if row.ID != 0 {
			return worktreeRow{
				ID:     row.ID,
				Slug:   row.Slug,
				Branch: row.Branch,
				Path:   row.Path,
			}, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return worktreeRow{}, errors.New(
				"not inside a tracked worktree (run from inside one, or pass a worktree name — see `treeman worktree list`)",
			)
		}
		dir = parent
	}
}

// ─── logs_query / logs_hooks ──────────────────────────────────────

type logsQueryIn struct {
	Repo        string   `json:"repo,omitempty"`
	Worktree    string   `json:"worktree,omitempty"     jsonschema:"slug, branch, or basename"`
	Levels      []string `json:"levels,omitempty"       jsonschema:"any of debug|info|warn|error"`
	EventTypes  []string `json:"event_types,omitempty"`
	Phases      []string `json:"phases,omitempty"`
	Since       string   `json:"since,omitempty"        jsonschema:"duration (10m, 2h) or RFC3339"`
	PayloadLike string   `json:"payload_like,omitempty" jsonschema:"SQL LIKE substring against the payload JSON (DB-side, fast)"`
	Regex       string   `json:"regex,omitempty"        jsonschema:"RE2 regex matched (in-process) against each event's message AND payload — use for patterns SQL LIKE can't express. Scans a window of up to 5000 recent matches of the other filters, then caps to limit."`
	RunID       string   `json:"run_id,omitempty"       jsonschema:"exact correlation id (8-char hex stamped on every event from one prepare/finalize/teardown/watcher flow)"`
	Limit       int      `json:"limit,omitempty"        jsonschema:"default 50, max 1000"`
}
type logsQueryOut struct {
	Events []store.EventJSON `json:"events"`
}

func clampLogLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 1000 {
		return 1000
	}
	return limit
}

// filterEventsByRegex keeps events whose message or payload matches re,
// capping the result at limit.
func filterEventsByRegex(events []store.Event, re *regexp.Regexp, limit int) []store.Event {
	filtered := events[:0]
	for _, e := range events {
		if re.MatchString(e.Message) || re.MatchString(e.PayloadJSON) {
			filtered = append(filtered, e)
			if len(filtered) >= limit {
				break
			}
		}
	}
	return filtered
}

func logsQueryTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in logsQueryIn) (*mcpsdk.CallToolResult, logsQueryOut, error) {
	levels, err := store.ParseLevels(in.Levels)
	if err != nil {
		return nil, logsQueryOut{}, err
	}
	limit := clampLogLimit(in.Limit)
	var re *regexp.Regexp
	if in.Regex != "" {
		var err error
		re, err = regexp.Compile(in.Regex)
		if err != nil {
			return nil, logsQueryOut{}, fmt.Errorf("invalid regex: %w", err)
		}
	}
	// With a regex we scan a wider window DB-side (regex can't push down
	// to SQL), filter in-process, then cap to the requested limit.
	fetchLimit := limit
	if re != nil {
		fetchLimit = 5000
	}
	f := store.EventFilter{
		Levels:      levels,
		EventTypes:  in.EventTypes,
		Phases:      in.Phases,
		PayloadLike: in.PayloadLike,
		RunID:       in.RunID,
		HydrateWT:   true,
		Limit:       fetchLimit,
	}
	if in.Since != "" {
		t, err := parseSince(in.Since)
		if err != nil {
			return nil, logsQueryOut{}, err
		}
		f.SinceMs = t.UnixMilli()
	}
	st, err := openStore(ctx)
	if err != nil {
		return nil, logsQueryOut{}, err
	}
	defer func() { _ = st.Close() }()
	if err := applyRepoWorktreeFilter(ctx, st, &f, in.Repo, in.Worktree); err != nil {
		return nil, logsQueryOut{}, err
	}
	events, err := st.QueryEvents(ctx, f)
	if err != nil {
		return nil, logsQueryOut{}, err
	}
	if re != nil {
		events = filterEventsByRegex(events, re, limit)
	}
	for i := range events {
		events[i].Message = redactSecrets(events[i].Message)
		events[i].PayloadJSON = redactSecrets(events[i].PayloadJSON)
	}
	return nil, logsQueryOut{Events: store.EventsJSON(events)}, nil
}

func parseSince(s string) (time.Time, error) {
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-d), nil
	}
	for _, f := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognised since %q", s)
}

func lookupRepoID(ctx context.Context, st *store.Store, root string) (int64, error) {
	id, err := st.LookupRepoID(ctx, root)
	if err != nil {
		return 0, fmt.Errorf("look up repo %s: %w", root, err)
	}
	if id == 0 {
		return 0, fmt.Errorf("repo %s is not enrolled", root)
	}
	return id, nil
}

// applyRepoWorktreeFilter resolves the optional repo/worktree scope onto
// an EventFilter. An explicit repo or worktree must resolve, or the
// call errors: a typo must never silently widen the query (or, for
// logs_purge, the delete). With only a worktree given, the repo is
// taken from the request's workspace when it resolves, and the
// worktree lookup spans every repo otherwise.
func applyRepoWorktreeFilter(ctx context.Context, st *store.Store, f *store.EventFilter, repo, worktree string) error {
	if repo == "" && worktree == "" {
		return nil
	}
	if repo != "" {
		repoRoot, err := resolveRepo(ctx, repo)
		if err != nil {
			return fmt.Errorf("resolve repo %q: %w", repo, err)
		}
		rid, err := lookupRepoID(ctx, st, repoRoot)
		if err != nil {
			return err
		}
		f.RepoID = rid
	} else if repoRoot, err := resolveRepo(ctx, ""); err == nil {
		rid, err := st.LookupRepoID(ctx, repoRoot)
		if err != nil {
			return fmt.Errorf("look up workspace repo %s: %w", repoRoot, err)
		}
		f.RepoID = rid
	}
	if worktree != "" {
		wid, err := st.LookupWorktreeID(ctx, f.RepoID, worktree)
		if err != nil {
			return err
		}
		if wid == 0 {
			return fmt.Errorf("no worktree matches %q", worktree)
		}
		f.WorktreeID = wid
	}
	return nil
}

type logsHooksIn struct {
	Repo     string `json:"repo,omitempty"`
	Worktree string `json:"worktree"        jsonschema:"slug, branch, or basename"`
	Limit    int    `json:"limit,omitempty" jsonschema:"default 50"`
}
type logsHooksOut struct {
	Runs []store.HookRunJSON `json:"runs"`
}

func logsHooksTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in logsHooksIn) (*mcpsdk.CallToolResult, logsHooksOut, error) {
	if in.Worktree == "" {
		return nil, logsHooksOut{}, errors.New("worktree is required")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	st, err := openStore(ctx)
	if err != nil {
		return nil, logsHooksOut{}, err
	}
	defer func() { _ = st.Close() }()
	repoRoot, err := resolveRepo(ctx, in.Repo)
	if err != nil {
		return nil, logsHooksOut{}, err
	}
	repoID, err := lookupRepoID(ctx, st, repoRoot)
	if err != nil {
		return nil, logsHooksOut{}, fmt.Errorf("lookup repo %s: %w", repoRoot, err)
	}
	wid, err := st.LookupWorktreeID(ctx, repoID, in.Worktree)
	if err != nil {
		return nil, logsHooksOut{}, fmt.Errorf("look up worktree %q in %s: %w", in.Worktree, repoRoot, err)
	}
	if wid == 0 {
		return nil, logsHooksOut{}, fmt.Errorf("no worktree matches %q", in.Worktree)
	}
	runs, err := st.QueryHookRuns(ctx, wid, limit)
	if err != nil {
		return nil, logsHooksOut{}, err
	}
	for i := range runs {
		runs[i].StdoutTail = redactSecrets(runs[i].StdoutTail)
		runs[i].StderrTail = redactSecrets(runs[i].StderrTail)
	}
	return nil, logsHooksOut{Runs: store.HookRunsJSON(runs)}, nil
}

// ─── fw_detect / slug_compute / daemon_status ─────────────────────

type fwDetectIn struct {
	Repo string `json:"repo,omitempty"`
}
type fwDetectOut struct {
	Repo            string           `json:"repo"`
	Migration       []framework.Spec `json:"migration"`
	Test            []testfw.Spec    `json:"test"`
	AutoCloneTarget uint32           `json:"auto_clone_target"`
}

func fwDetectTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in fwDetectIn) (*mcpsdk.CallToolResult, fwDetectOut, error) {
	repoRoot, err := resolveRepo(ctx, in.Repo)
	if err != nil {
		return nil, fwDetectOut{}, err
	}
	return nil, fwDetectOut{
		Repo:            repoRoot,
		Migration:       framework.DefaultRegistry().DetectAll(repoRoot),
		Test:            testfw.DetectAll(repoRoot),
		AutoCloneTarget: testfw.DetectedCloneCount(repoRoot),
	}, nil
}

type slugComputeIn struct {
	Path string `json:"path,omitempty" jsonschema:"defaults to cwd"`
}
type slugComputeOut struct {
	Slug            string `json:"slug"`
	Path            string `json:"path"`
	Branch          string `json:"branch,omitempty"`
	RedisQueueIndex int    `json:"redis_queue_index"`
	RedisCacheIndex int    `json:"redis_cache_index"`
}

func slugComputeTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in slugComputeIn) (*mcpsdk.CallToolResult, slugComputeOut, error) {
	wt, branch, err := resolveWorktree(ctx, in.Path)
	if _, unregistered := errors.AsType[*noWorktreeMatchError](err); err != nil && !unregistered {
		return nil, slugComputeOut{}, err
	}
	st, err := openStore(ctx)
	if err != nil {
		return nil, slugComputeOut{}, err
	}
	defer func() { _ = st.Close() }()
	sl, err := wtpkg.RegisteredSlug(ctx, st, wt)
	if err != nil {
		return nil, slugComputeOut{}, err
	}
	q, ca := sl.RedisIndices()
	return nil, slugComputeOut{
		Slug:            sl.Value,
		Path:            wt,
		Branch:          branch,
		RedisQueueIndex: int(q),
		RedisCacheIndex: int(ca),
	}, nil
}

type (
	daemonStatusIn  struct{}
	daemonStatusOut struct {
		Status   string `json:"status"`
		Version  string `json:"version,omitempty"`
		PID      int    `json:"pid,omitempty"`
		Watchers int    `json:"watchers,omitempty"`
		Error    string `json:"error,omitempty"`
	}
)

// ─── snapshots_list ───────────────────────────────────────────────

type snapshotsListIn struct {
	Repo  string `json:"repo,omitempty"`
	Limit int    `json:"limit,omitempty" jsonschema:"max rows returned (default 100, max 500)"`
}
type snapshotsListRow struct {
	Fingerprint  string `json:"fingerprint"`
	Engine       string `json:"engine"`
	TemplateName string `json:"template_name"`
	SourceDB     string `json:"source_db"`
	// Spares is the engine-side pre-warmed spare count for this
	// template (databases[].prewarm). Spares carry no SQLite row, so
	// this is the only programmatic surface that exposes the pool.
	Spares int `json:"spares,omitempty"`
}
type snapshotsListOut struct {
	Repo        string             `json:"repo"`
	Snapshots   []snapshotsListRow `json:"snapshots"`
	SparesError string             `json:"spares_error,omitempty" jsonschema:"why the pre-warmed spare counts could not be read; spares are unknown (not zero) when set"`
}

func snapshotsListTool(
	ctx context.Context,
	_ *mcpsdk.CallToolRequest,
	in snapshotsListIn,
) (*mcpsdk.CallToolResult, snapshotsListOut, error) {
	out, err := collectRepoSnapshots(ctx, in.Repo, in.Limit)
	if err != nil {
		return nil, snapshotsListOut{}, err
	}
	return nil, out, nil
}

// collectRepoSnapshots is the shared implementation for the
// snapshots_list tool and the treeman://repos/{repo}/snapshots
// resource. limit≤0 → default 100, capped at 500.
func collectRepoSnapshots(ctx context.Context, repo string, limit int) (snapshotsListOut, error) {
	repoRoot, err := resolveRepo(ctx, repo)
	if err != nil {
		return snapshotsListOut{}, err
	}
	st, err := openStore(ctx)
	if err != nil {
		return snapshotsListOut{}, err
	}
	defer func() { _ = st.Close() }()
	repoID, err := lookupRepoID(ctx, st, repoRoot)
	if err != nil {
		// Unknown repo → empty list, not an error.
		return snapshotsListOut{Repo: repoRoot}, nil
	}
	cands, err := st.ListSnapshotsForRepo(ctx, repoID)
	if err != nil {
		return snapshotsListOut{}, err
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	if len(cands) > limit {
		cands = cands[:limit]
	}
	spares, sparesErr := spareCounts(ctx, repoRoot)
	rows := make([]snapshotsListRow, 0, len(cands))
	for _, c := range cands {
		rows = append(rows, snapshotsListRow{
			Fingerprint:  c.Fingerprint,
			Engine:       c.Engine,
			TemplateName: c.TemplateName,
			SourceDB:     c.SourceDB,
			Spares:       spares[c.TemplateName],
		})
	}
	out := snapshotsListOut{Repo: repoRoot, Snapshots: rows}
	if sparesErr != nil {
		out.SparesError = sparesErr.Error()
	}
	return out, nil
}

func spareCounts(ctx context.Context, repoRoot string) (map[string]int, error) {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("load config of %s to count spares: %w", repoRoot, err)
	}
	counts, err := snapshot.SpareCounts(ctx, &cfg)
	if err != nil {
		return nil, fmt.Errorf("count pre-warmed spares of %s: %w", repoRoot, err)
	}
	return counts, nil
}

// daemonStateIn — no inputs; the snapshot is always whole-daemon.
type daemonStateIn struct{}

// daemonStateOut wraps the RPC payload so JSON shape stays stable when
// the rpc package adds fields later.
type daemonStateOut struct {
	Status string                   `json:"status"          jsonschema:"running|not-running"`
	State  *rpc.DaemonStateSnapshot `json:"state,omitempty"`
	Error  string                   `json:"error,omitempty"`
}

func daemonStateTool(ctx context.Context, _ *mcpsdk.CallToolRequest, _ daemonStateIn) (*mcpsdk.CallToolResult, daemonStateOut, error) {
	return nil, collectDaemonState(ctx), nil
}

// collectDaemonState is the shared implementation for the daemon_state
// tool and the treeman://daemon/state resource. A daemon-down return
// is encoded as status=not-running rather than a transport error so
// agents can react without parsing the error string.
func collectDaemonState(ctx context.Context) daemonStateOut {
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodDaemonState})
	if errors.Is(err, rpc.ErrDaemonUnreachable) {
		return daemonStateOut{Status: "not-running", Error: err.Error()}
	}
	if err != nil {
		return daemonStateOut{Status: "error", Error: err.Error()}
	}
	if resp.Kind == rpc.KindError {
		return daemonStateOut{Status: "error", Error: resp.Message}
	}
	return daemonStateOut{Status: "running", State: resp.State}
}

func daemonStatusTool(ctx context.Context, _ *mcpsdk.CallToolRequest, _ daemonStatusIn) (*mcpsdk.CallToolResult, daemonStatusOut, error) {
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodStatus})
	if errors.Is(err, rpc.ErrDaemonUnreachable) {
		out := daemonStatusOut{Status: "not-running", Error: err.Error()}
		return nil, out, nil
	}
	if err != nil {
		return nil, daemonStatusOut{}, fmt.Errorf("query daemon status: %w", err)
	}
	if resp.Kind == rpc.KindError {
		return nil, daemonStatusOut{Status: "error", Error: resp.Message}, nil
	}
	return nil, daemonStatusOut{
		Status:   "running",
		Version:  resp.DaemonVersion,
		PID:      int(resp.Pid),
		Watchers: int(resp.WatcherCount),
	}, nil
}
