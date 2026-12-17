package doctor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/init_gen"
	"github.com/stubbedev/treeman/internal/migrations/framework"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/schema"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/internal/worktree_registry"
	"github.com/stubbedev/treeman/pkg/rpc"
)

type Status string

const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
	StatusSkip Status = "skip"
)

type Result struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
}

type Commands struct {
	Rerun            string
	Fix              string
	DaemonStart      string
	DaemonRestart    string
	Init             string
	SchemaInstall    string
	FrameworksDetect string
	Confirm          string
}

const (
	daemonCheck     = "daemon"
	repoCheck       = "repo"
	configCheck     = "config"
	configKeysCheck = "config-keys"
	schemaCheck     = "schema"
	frameworkCheck  = "framework"
	hooksCheck      = "hooks"
	servicesCheck   = "services"
	registryCheck   = "registry"
	teardownsCheck  = "teardowns"
	snapshotsCheck  = "snapshots"
	enginesCheck    = "engines"
	legacySweepName = "legacy-sweep"
	fixFailedPrefix = "fix failed: "
)

func Run(ctx context.Context, repoRoot string, repoErr error, cmds Commands) []Result {
	results := []Result{checkDaemon(ctx, cmds)}
	if repoErr != nil {
		return append(results, Result{Name: repoCheck, Status: StatusSkip, Detail: "repo-scoped checks skipped: " + repoErr.Error()})
	}
	return append(results,
		checkConfig(repoRoot, cmds),
		checkConfigKeys(repoRoot),
		checkSchema(repoRoot, cmds),
		checkFrameworks(repoRoot, cmds),
		checkHooks(repoRoot),
		checkServices(repoRoot),
		checkRegistry(ctx, repoRoot),
		checkTeardowns(ctx, repoRoot),
		checkSnapshots(ctx, repoRoot, cmds),
		checkEngines(ctx, repoRoot),
	)
}

// Confirm asks for consent to a fix. An error means nobody could
// answer, and stops Fix before any fix runs.
type Confirm func(prompt string) (bool, error)

type FixOptions struct {
	Confirm     Confirm
	LegacySweep bool
}

// fixer remediates one check. consent, when set, is the question the
// fix needs a yes to before it runs.
type fixer struct {
	consent func(repoRoot string) string
	apply   func(ctx context.Context, repoRoot string, cmds Commands) (Result, error)
}

var fixers = map[string]fixer{
	daemonCheck:    {apply: fixDaemon},
	configCheck:    {consent: configScaffoldConsent, apply: fixConfig},
	schemaCheck:    {apply: fixSchema},
	registryCheck:  {apply: fixRegistry},
	snapshotsCheck: {apply: fixSnapshots},
}

func Fixable(name string) bool {
	_, ok := fixers[name]
	return ok
}

// Fix applies the fixer of every failing check. Every consent is asked
// for first, so a question nobody can answer stops Fix before it has
// changed anything.
func Fix(ctx context.Context, repoRoot string, results []Result, cmds Commands, opts FixOptions) ([]Result, error) {
	declined := make([]string, len(results))
	for i, r := range results {
		fix, ok := pendingFix(r)
		if !ok || fix.consent == nil {
			continue
		}
		question := fix.consent(repoRoot)
		confirmed, err := opts.Confirm(question)
		if err != nil {
			return nil, err
		}
		if !confirmed {
			declined[i] = question
		}
	}
	out := make([]Result, len(results), len(results)+1)
	for i, r := range results {
		out[i] = r
		fix, ok := pendingFix(r)
		if !ok {
			continue
		}
		if declined[i] != "" {
			out[i].Hint = fmt.Sprintf("%s%s not confirmed (confirm with %s)", fixFailedPrefix, declined[i], cmds.Confirm)
			continue
		}
		fixed, err := fix.apply(ctx, repoRoot, cmds)
		if err != nil {
			out[i].Hint = fixFailedPrefix + err.Error()
			continue
		}
		out[i] = fixed
	}
	if opts.LegacySweep {
		out = append(out, legacySweep(ctx, repoRoot))
	}
	return out, nil
}

// pendingFix returns the fixer for r when r is a check that failed and
// has one.
func pendingFix(r Result) (fixer, bool) {
	fix, ok := fixers[r.Name]
	if !ok || r.Status == StatusOK || r.Status == StatusSkip {
		return fixer{}, false
	}
	return fix, true
}

func fixDaemon(ctx context.Context, _ string, cmds Commands) (Result, error) {
	if err := worktree.EnsureDaemon(ctx); err != nil {
		return Result{}, fmt.Errorf("%w (restart with: %s)", err, cmds.DaemonRestart)
	}
	return checkDaemon(ctx, cmds), nil
}

func configScaffoldConsent(repoRoot string) string {
	return "scaffold " + configPath(repoRoot) + "?"
}

func configPath(repoRoot string) string {
	return filepath.Join(repoRoot, ".treeman.yaml")
}

func fixConfig(_ context.Context, repoRoot string, cmds Commands) (Result, error) {
	path := configPath(repoRoot)
	reg, err := init_gen.ScaffoldRegistry()
	if err != nil {
		return Result{}, fmt.Errorf("scaffold %s: %w", path, err)
	}
	if _, _, _, err := init_gen.WriteYAML(repoRoot, false, reg.DetectAll(repoRoot)); err != nil {
		return Result{}, fmt.Errorf("scaffold %s: %w", path, err)
	}
	return checkConfig(repoRoot, cmds), nil
}

func fixSchema(_ context.Context, repoRoot string, cmds Commands) (Result, error) {
	if _, _, err := schema.Install(repoRoot, schema.TargetRepo); err != nil {
		return Result{}, fmt.Errorf("install the schema into %s: %w", repoRoot, err)
	}
	return checkSchema(repoRoot, cmds), nil
}

func fixRegistry(ctx context.Context, repoRoot string, _ Commands) (Result, error) {
	st, err := openStore(ctx)
	if err != nil {
		return Result{}, err
	}
	_, err = worktree_registry.Repair(ctx, st, repoRoot, branchDetector(ctx))
	_ = st.Close()
	if err != nil {
		return Result{}, fmt.Errorf("repair the registry of %s: %w", repoRoot, err)
	}
	return checkRegistry(ctx, repoRoot), nil
}

func fixSnapshots(ctx context.Context, repoRoot string, cmds Commands) (Result, error) {
	if err := dropOrphanTemplates(ctx, repoRoot); err != nil {
		return Result{}, err
	}
	return checkSnapshots(ctx, repoRoot, cmds), nil
}

func branchDetector(ctx context.Context) func(string) string {
	return func(worktree string) string { return git_env.DetectBranch(ctx, worktree) }
}

func checkDaemon(ctx context.Context, cmds Commands) Result {
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodStatus})
	if pme, ok := errors.AsType[*rpc.ProtocolMismatchError](err); ok {
		return Result{
			Name:   daemonCheck,
			Status: StatusWarn,
			Detail: fmt.Sprintf("version mismatch (daemon v%s protocol v%d, cli expects protocol v%d)",
				resp.DaemonVersion, pme.DaemonProtocol, rpc.ProtocolVersion),
			Hint: "restart it with: " + cmds.DaemonRestart,
		}
	}
	if tooLong, ok := errors.AsType[*rpc.SocketPathTooLongError](err); ok {
		return Result{Name: daemonCheck, Status: StatusFail, Detail: tooLong.Err.Error(), Hint: tooLong.Remedy()}
	}
	if err != nil && !errors.Is(err, rpc.ErrDaemonUnreachable) {
		return Result{Name: daemonCheck, Status: StatusFail, Detail: "status request failed: " + err.Error()}
	}
	if err != nil {
		return Result{Name: daemonCheck, Status: StatusWarn, Detail: daemonUnreachableDetail(), Hint: "start it with: " + cmds.DaemonStart}
	}
	if resp.Kind == rpc.KindError {
		return Result{Name: daemonCheck, Status: StatusFail, Detail: resp.Message}
	}
	return Result{
		Name:   daemonCheck,
		Status: StatusOK,
		Detail: fmt.Sprintf("treemand %s pid=%d watchers=%d", resp.DaemonVersion, resp.Pid, resp.WatcherCount),
	}
}

func daemonUnreachableDetail() string {
	sock, err := rpc.SocketPath()
	if err != nil {
		return "not reachable (socket path unresolved: " + err.Error() + ")"
	}
	detail := "not reachable: socket " + sock
	if _, err := os.Stat(sock); err != nil {
		detail += " not found"
	} else {
		detail += " exists but no daemon answers"
	}
	if override := os.Getenv(rpc.SocketEnv); override != "" {
		detail += " (" + rpc.SocketEnv + "=" + override + ")"
	}
	return detail
}

func checkConfig(repoRoot string, cmds Commands) Result {
	p := configPath(repoRoot)
	if _, err := os.Stat(p); err != nil {
		return Result{
			Name:   configCheck,
			Status: StatusWarn,
			Detail: ".treeman.yaml not found in " + repoRoot,
			Hint:   "scaffold one with: " + cmds.Init,
		}
	}
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return Result{Name: configCheck, Status: StatusFail, Detail: err.Error()}
	}
	return Result{Name: configCheck, Status: StatusOK, Detail: fmt.Sprintf("loaded %s (%d stores)", p, len(cfg.Stores))}
}

// checkConfigKeys loads every config layer on its own, so the unknown
// keys of all of them are reported at once instead of one per load.
func checkConfigKeys(repoRoot string) Result {
	files := config.LayerFiles(repoRoot)
	var problems []string
	for _, f := range files {
		keys, err := config.UnknownKeysInFile(f)
		if err != nil {
			problems = append(problems, err.Error())
		}
		for _, k := range keys {
			problems = append(problems, k.String())
		}
	}
	if len(problems) > 0 {
		return Result{
			Name:   configKeysCheck,
			Status: StatusFail,
			Detail: strings.Join(problems, "; "),
			Hint:   "rename or remove each key named; a removed key says what replaced it",
		}
	}
	return Result{Name: configKeysCheck, Status: StatusOK, Detail: "no unknown keys in " + strings.Join(files, ", ")}
}

func checkSchema(repoRoot string, cmds Commands) Result {
	modelineDetail := ""
	if ref := schema.ReadModeline(repoRoot); ref != "" {
		ok, detail := schema.ProbeRef(repoRoot, ref)
		if ok {
			return Result{Name: schemaCheck, Status: StatusOK, Detail: "modeline → " + detail}
		}
		modelineDetail = detail
	}
	if gp, err := schema.GlobalPath(); err == nil {
		if _, err := os.Stat(gp); err == nil {
			return Result{Name: schemaCheck, Status: StatusOK, Detail: "global install → " + gp}
		}
	}
	repoPath := filepath.Join(repoRoot, "schemas", "treeman.schema.json")
	if _, err := os.Stat(repoPath); err == nil {
		return Result{Name: schemaCheck, Status: StatusOK, Detail: "repo file → " + repoPath}
	}
	if modelineDetail != "" {
		return Result{
			Name:   schemaCheck,
			Status: StatusWarn,
			Detail: "modeline unresolved: " + modelineDetail,
			Hint:   "regenerate with: " + cmds.SchemaInstall,
		}
	}
	return Result{
		Name:   schemaCheck,
		Status: StatusWarn,
		Detail: "no schema installed",
		Hint:   "install for editor autocompletion: " + cmds.SchemaInstall,
	}
}

func checkFrameworks(repoRoot string, cmds Commands) Result {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return Result{Name: frameworkCheck, Status: StatusFail, Detail: "load config of " + repoRoot + ": " + err.Error()}
	}
	detected := framework.RegistryFor(&cfg).DetectAll(repoRoot)
	if len(detected) == 0 {
		return Result{
			Name:   frameworkCheck,
			Status: StatusWarn,
			Detail: "no migration framework detected",
			Hint:   "supported frameworks: laravel, rails, django, golang-migrate, goose, sqlx-cli, ... (see " + cmds.FrameworksDetect + ")",
		}
	}
	names := make([]string, 0, len(detected))
	for _, s := range detected {
		names = append(names, s.Name)
	}
	return Result{Name: frameworkCheck, Status: StatusOK, Detail: strings.Join(names, ", ")}
}

func checkServices(repoRoot string) Result {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return Result{Name: servicesCheck, Status: StatusFail, Detail: "load config of " + repoRoot + ": " + err.Error()}
	}
	if len(cfg.Services) == 0 {
		return Result{Name: servicesCheck, Status: StatusOK, Detail: "no services declared"}
	}
	var unavailable []string
	for _, id := range slices.Sorted(maps.Keys(cfg.Services)) {
		svc := cfg.Services[id]
		if svc.Port == "" {
			continue
		}
		if spec, ok := cfg.Ports[svc.Port]; !ok || spec.Main == 0 {
			unavailable = append(unavailable, id+" (ports."+svc.Port+")")
		}
	}
	if len(unavailable) > 0 {
		return Result{
			Name:   servicesCheck,
			Status: StatusWarn,
			Detail: "not available in the main worktree: " + strings.Join(unavailable, ", ") + " — the port slot has no main",
			Hint:   "add `main: <port>` to each ports: slot so the service can use it in the main worktree",
		}
	}
	return Result{Name: servicesCheck, Status: StatusOK, Detail: fmt.Sprintf("%d service(s) declared", len(cfg.Services))}
}

func checkRegistry(ctx context.Context, repoRoot string) Result {
	st, err := openStore(ctx)
	if err != nil {
		return Result{Name: registryCheck, Status: StatusFail, Detail: err.Error()}
	}
	defer func() { _ = st.Close() }()
	drift, registered, err := worktree_registry.DetectDrift(ctx, st, repoRoot, branchDetector(ctx))
	if err != nil {
		return Result{Name: registryCheck, Status: StatusFail, Detail: err.Error()}
	}
	if drift.InSync() {
		return Result{Name: registryCheck, Status: StatusOK, Detail: fmt.Sprintf("%d worktree(s) synced with git", registered)}
	}
	return Result{Name: registryCheck, Status: StatusWarn, Detail: drift.Summary(), Hint: worktree_registry.DriftHint}
}

func checkTeardowns(ctx context.Context, repoRoot string) Result {
	st, err := openStore(ctx)
	if err != nil {
		return Result{Name: teardownsCheck, Status: StatusFail, Detail: err.Error()}
	}
	defer func() { _ = st.Close() }()
	return teardowns(ctx, st, repoRoot)
}

func teardowns(ctx context.Context, st *store.Store, repoRoot string) Result {
	repoID, err := st.LookupRepoID(ctx, repoRoot)
	if err != nil {
		return Result{Name: teardownsCheck, Status: StatusFail, Detail: fmt.Sprintf("look up repo %s: %v", repoRoot, err)}
	}
	if repoID == 0 {
		return Result{Name: teardownsCheck, Status: StatusSkip, Detail: "repo not enrolled"}
	}
	pending, err := st.ListPendingTeardowns(ctx, repoID)
	if err != nil {
		return Result{Name: teardownsCheck, Status: StatusFail, Detail: fmt.Sprintf("list the pending teardowns of %s: %v", repoRoot, err)}
	}
	var inProgress int
	failed := make([]string, 0, len(pending))
	for _, p := range pending {
		if p.HooksOwed() {
			inProgress++
			continue
		}
		failed = append(failed, fmt.Sprintf("%s (%s)", p.Path, p.Error))
	}
	if len(failed) == 0 {
		detail := "no failed database teardowns pending"
		if inProgress > 0 {
			detail += fmt.Sprintf("; %d deleted worktree(s) still have their engine cleanup to run", inProgress)
		}
		return Result{Name: teardownsCheck, Status: StatusOK, Detail: detail}
	}
	return Result{
		Name:   teardownsCheck,
		Status: StatusWarn,
		Detail: fmt.Sprintf("%d deleted worktree(s) still hold databases: %s", len(failed), strings.Join(failed, "; ")),
		Hint:   "the daemon retries these every snapshots.gc_interval_minutes; fix the error shown so the retry can succeed",
	}
}
