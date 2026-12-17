// Package hooks runs the configured hook entries for a worktree
// trigger.
//
// Model: every entry under a trigger (see Trigger) is a "group". Each
// group spawns one detached driver via setsid; the driver runs the
// group's commands chained with `&&` so a failure short-circuits the
// rest of the group. Groups never wait for each other: they all kick
// off in parallel, and RunHooks either returns once they are spawned
// or, with wait, once every group has exited.
package hooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/container_ip"
	"github.com/stubbedev/treeman/internal/proc_group"
	"github.com/stubbedev/treeman/internal/shell_env"
	"github.com/stubbedev/treeman/internal/template"
	"github.com/stubbedev/treeman/pkg/safe_go"
)

// Worktree is the worktree a trigger's hooks run for: the repo's main
// checkout, the worktree's path, whether it is the main worktree, and
// the context its slug, ports and stores are exported from.
type Worktree struct {
	RepoRoot string
	Path     string
	IsMain   bool
	Context  template.Context
}

// RunOutcome bundles every group's status.
type RunOutcome struct {
	Groups            []GroupOutcome
	AggregateExitCode int // populated by RunHooks; always 0 for the async runner
}

// GroupOutcome — one row per group.
type GroupOutcome struct {
	// Command is the rendered shell string the driver ran
	// (sequence of `( cd <cwd> && <cmd> ) && …`).
	Command string
	// PID of the detached driver, or 0 when sync.
	PID int
	// LogPath under `<worktree>/.treeman-hooks/<phase>-<n>.log`,
	// empty for sync phases.
	LogPath string
	// ExitCode is populated by the sync phase runner.
	ExitCode        int
	ContinueOnError bool
	StdoutTail      string
	StderrTail      string
	Cancelled       bool
	// LogBody is the full captured merged stdout+stderr for the group,
	// kept verbatim (ANSI escapes preserved). Populated by the
	// wait=true path so `PersistOutcome` can stream it into the
	// hook_log_chunks table.
	LogBody []byte
}

// WorktreeLogDir is where RunHooks logs the groups it runs in worktreePath.
func WorktreeLogDir(worktreePath string) string {
	return filepath.Join(worktreePath, ".treeman-hooks")
}

// StateDir is treeman's per-user state directory: XDG_STATE_HOME,
// falling back to ~/.local/state, then a temp dir when no home exists.
func StateDir() string {
	if state := os.Getenv("XDG_STATE_HOME"); state != "" {
		return state
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state")
	}
	return filepath.Join(os.TempDir(), "treeman-state")
}

// OrphanLogDir is where RunHooksOrphan's logs go for a worktree whose
// directory (which would normally host `.treeman-hooks/`) no longer
// exists: a per-repo, per-run path under XDG_STATE_HOME.
func OrphanLogDir(repoPath, slug string) string {
	return filepath.Join(StateDir(), "treeman", "lifecycle-logs",
		filepath.Base(repoPath), slug+"-"+time.Now().UTC().Format("20060102T150405Z"))
}

// RunHooksOrphan is the lifecycle-watcher variant of RunHooks. The
// working tree at `worktreePath` no longer exists (a `git worktree
// remove` outside the treeman CLI already deleted it), so:
//
//   - log files cannot live under the working tree — they are written
//     to `logDir` instead (the daemon owns a per-repo path under
//     XDG_STATE_HOME for this).
//   - drivers cwd into `repoRoot` instead of `worktreePath`. User
//     scripts that want the deleted-tree path read it from the
//     `TREEMAN_WORKTREE` env var.
//
// Otherwise identical to RunHooks: each group spawns one detached
// setsid driver; when `wait` is true the call blocks until they all
// exit.
func RunHooksOrphan(
	ctx context.Context,
	trigger Trigger,
	actions []config.Action,
	wt Worktree,
	logDir string,
	inheritedEnv map[string]string,
	wait bool,
) (RunOutcome, error) {
	return RunHooksOrphanEntries(ctx, trigger, namedEntries(actions), wt, logDir, inheritedEnv, wait)
}

func RunHooksOrphanEntries(
	ctx context.Context,
	trigger Trigger,
	entries []Entry,
	wt Worktree,
	logDir string,
	inheritedEnv map[string]string,
	wait bool,
) (RunOutcome, error) {
	if len(entries) == 0 {
		return RunOutcome{}, nil
	}
	if logDir == "" {
		return RunOutcome{}, fmt.Errorf("%s: run orphan hooks of %s: empty log dir", trigger, wt.Path)
	}
	return launch{
		trigger: trigger, entries: entries, cwd: wt.RepoRoot, logDir: logDir,
		wt: wt, inheritedEnv: inheritedEnv, wait: wait,
	}.run(ctx)
}

// RunHooks spawns one detached setsid driver per group, in parallel.
// Logs go to `<worktree>/.treeman-hooks/<phase>-<group-idx>.log`.
//
// When `wait` is false (legacy callers, tests, fire-and-forget
// dispatch), returns as soon as every group is spawned — groups
// continue running under the new session and are reaped by a
// detached goroutine. When `wait` is true, blocks until every
// group exits, stopping the groups still running once ctx ends,
// so the caller can rely on the phase being complete
// before invoking work that depends on it (e.g. `prepare.Run`
// reading vendor/ that a setup `composer install` populated).
// Groups still run in parallel under either flag; `wait` only
// changes whether RunHooks itself blocks on their completion.
func RunHooks(
	ctx context.Context,
	trigger Trigger,
	actions []config.Action,
	wt Worktree,
	inheritedEnv map[string]string,
	wait bool,
) (RunOutcome, error) {
	return RunHooksEntries(ctx, trigger, namedEntries(actions), wt, inheritedEnv, wait)
}

func RunHooksEntries(
	ctx context.Context,
	trigger Trigger,
	entries []Entry,
	wt Worktree,
	inheritedEnv map[string]string,
	wait bool,
) (RunOutcome, error) {
	if len(entries) == 0 {
		return RunOutcome{}, nil
	}
	return launch{
		trigger: trigger, entries: entries, cwd: wt.Path, logDir: WorktreeLogDir(wt.Path),
		wt: wt, inheritedEnv: inheritedEnv, wait: wait,
	}.run(ctx)
}

type launch struct {
	trigger      Trigger
	entries      []Entry
	cwd, logDir  string
	wt           Worktree
	inheritedEnv map[string]string
	wait         bool
}

func (l launch) run(ctx context.Context) (RunOutcome, error) {
	out, err := l.spawnAndWait(ctx)
	if err != nil {
		return out, fmt.Errorf("%s: %w", l.trigger, err)
	}
	return out, nil
}

func (l launch) spawnAndWait(ctx context.Context) (RunOutcome, error) {
	out := RunOutcome{}
	if err := os.MkdirAll(l.logDir, 0o755); err != nil {
		return out, fmt.Errorf("create %s: %w", l.logDir, err)
	}
	env, err := buildEnv(ctx, l.inheritedEnv, l.cwd, l.wt)
	if err != nil {
		return out, err
	}
	out.Groups = make([]GroupOutcome, 0, len(l.entries))
	procs, err := l.spawnAll(ctx, env, &out)
	if err != nil {
		return out, errors.Join(err, abandon(procs, out.Groups))
	}
	if !l.wait {
		return out, nil
	}
	return out, waitGroups(ctx, procs, out.Groups, func(idx int) {
		out.Groups[idx].LogBody = readFileBytes(out.Groups[idx].LogPath)
		if out.Groups[idx].ExitCode != 0 {
			out.Groups[idx].StderrTail = lastBytes(out.Groups[idx].LogBody, 4096)
		}
	})
}

func (l launch) spawnAll(ctx context.Context, env []string, out *RunOutcome) ([]*proc_group.Group, error) {
	procs := make([]*proc_group.Group, 0, len(l.entries))
	for _, entry := range l.entries {
		if len(entry.Action.Run) == 0 {
			continue
		}
		logPath := l.trigger.LogPathFor(l.logDir, entry.Name)
		cmdStr, err := renderAction(ctx, entry.Action, l.cwd)
		if err != nil {
			return procs, err
		}
		g, err := spawnDetached(cmdStr, l.cwd, logPath, env, l.wait)
		if err != nil {
			return procs, err
		}
		procs = append(procs, g)
		out.Groups = append(out.Groups, GroupOutcome{
			Command:         cmdStr,
			PID:             g.PID(),
			LogPath:         logPath,
			ContinueOnError: entry.Action.ContinueOnError,
		})
	}
	return procs, nil
}

func abandon(procs []*proc_group.Group, groups []GroupOutcome) error {
	stopErr := stopRunning(procs, groups)
	for i, g := range procs {
		collectExit(g, &groups[i])
	}
	return stopErr
}

// FirstFailureError returns a descriptive error for the first group in
// out that exited non-zero, or nil when every group exited zero. The
// message carries the failed group's command + the captured stderr
// tail, plus a `treeman logs hooks --show <id>` pointer (when the id is
// known via runIDs, index-aligned to out.Groups from PersistOutcome).
//
// Callers use this at a pipeline barrier — after a hook phase whose
// success a later phase depends on — so the abort surfaces the true
// cause (e.g. `composer install` exit 1) instead of a downstream
// symptom (a `migrate` that fails only because vendor/ is half-written).
func FirstFailureError(trigger Trigger, out RunOutcome, runIDs []int64) error {
	for i, g := range out.Groups {
		if g.ExitCode == 0 || g.ContinueOnError {
			continue
		}
		tail := strings.TrimSpace(g.StderrTail)
		if len(tail) > 600 {
			tail = "…" + tail[len(tail)-600:]
		}
		hint := "`treeman logs hooks --all`"
		if i < len(runIDs) && runIDs[i] > 0 {
			hint = fmt.Sprintf("`treeman logs hooks --all --show %d`", runIDs[i])
		}
		msg := fmt.Sprintf("%s: hook exited %d: %s", trigger, g.ExitCode, g.Command)
		if tail != "" {
			msg += "\n" + tail
		}
		msg += "\nfull output: " + hint
		return errors.New(msg)
	}
	return nil
}

// readFileBytes returns the full body of path, or nil on any I/O
// error. Used to copy the on-disk hook log into the DB chunk row.
func readFileBytes(path string) []byte {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return b
}

// lastBytes returns the trailing n bytes of b as a string. Used to
// stash a short tail in stderr_tail for the `treeman logs hooks`
// table-rendered listing.
func lastBytes(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}

// renderAction turns one Action into a single shell string. Steps
// chain through config.ChainCommands so a failure short-circuits the
// rest. The action's cwd applies group-wide:
//
//   - Host execution:  `( cd <cwd> && <step1> ) && ( cd <cwd> && <step2> )`
//   - Container exec:  `( <engine> exec [-w cwd] <id> sh -c '<step1>' )
//     && ( <engine> exec [-w cwd] <id> sh -c '<step2>' )`
//
// `defaultCwd` is the worktree root — used when the action's `cwd`
// is empty on the host path. In the container path the absence of
// `cwd` means "use the container's WORKDIR" (no `-w` flag).
func renderAction(ctx context.Context, a config.Action, defaultCwd string) (string, error) {
	if len(a.Run) == 0 {
		return "", nil
	}
	if a.Container == "" && a.ComposeService == "" {
		cwd := a.Cwd
		if cwd == "" {
			cwd = defaultCwd
		}
		steps := make([]string, 0, len(a.Run))
		for _, step := range a.Run {
			steps = append(steps, "cd "+shellSingleQuote(cwd)+" && "+step)
		}
		return config.ChainCommands(steps), nil
	}
	opts := container_ip.FromRef(a.ContainerRef, 0)
	engine := opts.EngineBin()
	id, err := container_ip.ContainerID(ctx, opts)
	if err != nil {
		return "", fmt.Errorf("action container resolve: %w", err)
	}
	parts := make([]string, 0, len(a.Run))
	for _, step := range a.Run {
		args := []string{"exec"}
		if a.Cwd != "" {
			args = append(args, "-w", a.Cwd)
		}
		args = append(args, id, "sh", "-c", step)
		parts = append(parts, shellJoin(append([]string{engine}, args...)))
	}
	return config.ChainCommands(parts), nil
}

func shellJoin(argv []string) string {
	out := make([]string, 0, len(argv))
	for _, a := range argv {
		out = append(out, shellSingleQuote(a))
	}
	return strings.Join(out, " ")
}

// shellSingleQuote wraps a string in single quotes, escaping any
// embedded ` ' ` as `'\”` per POSIX.
func shellSingleQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for _, c := range s {
		if c == '\'' {
			b.WriteString(`'\''`)
		} else {
			b.WriteRune(c)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func spawnDetached(cmdStr, cwd, logPath string, env []string, wait bool) (*proc_group.Group, error) {
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open hook log %s: %w", logPath, err)
	}
	defer func() { _ = logFile.Close() }()
	g, err := proc_group.Start(proc_group.Spec{Shell: cmdStr, Dir: cwd, Env: env, Stdout: logFile, Stderr: logFile})
	if err != nil {
		return nil, fmt.Errorf("run hook: %w", err)
	}
	if !wait {
		safe_go.Go("hook:reap", "", func() {
			code, err := g.Wait()
			if err != nil {
				slog.Warn("background hook ended abnormally", "cmd", cmdStr, "err", err)
				return
			}
			if code != 0 {
				slog.Warn("background hook non-zero exit", "cmd", cmdStr, "exit_code", code)
			}
		})
	}
	return g, nil
}

// buildEnv assembles the env shipped to every hook subprocess of one
// phase: shell_env.CommandEnv for cwd (the user's terminal env, including
// cwd's direnv environment), overlaid with the treeman scoping vars,
// which always win: TREEMAN_MAIN_ROOT, _WORKTREE, _SLUG, _IS_MAIN,
// TREEMAN_PORT_<SLOT> for every allocated port slot, and
// TREEMAN_STORE_<ID>_NAME for every store plus _HOST and _PORT where
// the store is served at an address. _IS_MAIN is "1" when this hook is
// firing for the repo root's main-wt enrollment, "0" for any linked
// worktree.
//
// cwd is the hooks' working directory: the worktree normally, the repo
// root for the lifecycle-orphan flow, where wt.Path is the deleted
// path, still surfaced so user scripts can reference it.
func buildEnv(ctx context.Context, inheritedEnv map[string]string, cwd string, wt Worktree) ([]string, error) {
	merged, err := shell_env.CommandEnv(ctx, inheritedEnv, cwd)
	if err != nil {
		return nil, fmt.Errorf("hook environment: %w", err)
	}
	maps.Copy(merged, WorktreeEnv(wt))
	return shell_env.Flatten(merged), nil
}

// WorktreeEnv is the TREEMAN_* environment every hook, service and
// `worktree env` call receives for wt: the worktree's identity, every
// allocated port slot, and every store's rendered name plus host and
// port where it is served at an address.
func WorktreeEnv(wt Worktree) map[string]string {
	out := map[string]string{
		"TREEMAN_MAIN_ROOT": wt.RepoRoot,
		"TREEMAN_WORKTREE":  wt.Path,
		"TREEMAN_SLUG":      wt.Context.Slug,
		"TREEMAN_IS_MAIN":   "0",
	}
	if wt.IsMain {
		out["TREEMAN_IS_MAIN"] = "1"
	}
	for slot, port := range wt.Context.Ports {
		out["TREEMAN_PORT_"+strings.ToUpper(slot)] = strconv.Itoa(int(port))
	}
	for id, ref := range wt.Context.Stores {
		prefix := "TREEMAN_STORE_" + strings.ToUpper(id) + "_"
		out[prefix+"NAME"] = ref.Name
		if ref.Server != nil {
			out[prefix+"HOST"] = ref.Server.Host
			out[prefix+"PORT"] = strconv.Itoa(int(ref.Server.Port))
		}
	}
	return out
}
