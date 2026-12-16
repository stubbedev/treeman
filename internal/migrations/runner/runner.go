// Package runner invokes a user-declared shell command (either a
// migration runner from `databases[].migrate` or a seeder from
// `databases[].seed`) against a target database. The command and
// env-var overrides come verbatim from YAML — no framework-based
// dispatch lives here.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/envfile"
	"github.com/stubbedev/treeman/internal/shellenv"
	"github.com/stubbedev/treeman/internal/template"
)

// Spec is the shape the runner accepts: a shell command + env-var
// overrides + a label used in error messages so callers know which
// YAML block produced the failure.
//
// LogPath (optional): when non-empty, the merged stdout+stderr stream
// is teed to this file so a post-mortem can read the full output after
// the in-memory tails roll over. Parent directories are created. The
// file is truncated on each invocation — callers wanting history
// should rotate the path themselves.
type Spec struct {
	Run     string
	Env     map[string]string
	Label   string // e.g. "migrate", "seed" or "rollback"
	LogPath string
	// ExtraEnv holds already-resolved literal env vars (NOT template-
	// rendered, unlike Env) layered onto the subprocess after the
	// inherited base and rendered Env. Used to pass runtime values the
	// command needs but the user can't template — e.g.
	// TREEMAN_ROLLBACK_STEPS for the rollback path.
	ExtraEnv map[string]string
}

// FromMigrate converts a `databases[].migrate` block to a Spec.
func FromMigrate(s config.Step) Spec {
	return Spec{Run: s.Run, Env: s.Env, Label: "migrate"}
}

// FromSeed converts a `databases[].seed` block to a Spec.
func FromSeed(s config.Step) Spec {
	return Spec{Run: s.Run, Env: s.Env, Label: "seed"}
}

// FromRollback converts a `databases[].rollback` block to a Spec.
// `steps` is the number of migrations to unwind; it's exposed to the
// command as the TREEMAN_ROLLBACK_STEPS env var (Run is not template-
// rendered, so a brace placeholder wouldn't be substituted).
func FromRollback(s config.Step, steps int) Spec {
	return Spec{
		Run:      s.Run,
		Env:      s.Env,
		Label:    "rollback",
		ExtraEnv: map[string]string{"TREEMAN_ROLLBACK_STEPS": strconv.Itoa(steps)},
	}
}

// WithLogPath returns a copy of the Spec with LogPath set. Lets call
// sites stay fluent without mutating the source Spec.
func (s Spec) WithLogPath(p string) Spec {
	s.LogPath = p
	return s
}

// Outcome is the result of one runner invocation.
type Outcome struct {
	ExitCode   int
	StdoutTail string
	StderrTail string
	LogPath    string // mirror of Spec.LogPath; empty when no log was teed
}

// FormatError builds the canonical "<label> <target> exit N: …" string
// used by every prepare call site. Includes both stderr and stdout tails
// because frameworks like Laravel/Symfony Console write failure
// diagnostics to stdout, not stderr — earlier versions formatted only
// StderrTail and turned exit 1 into an empty diagnostic. Trailing
// whitespace is trimmed and empty streams are skipped. When a LogPath
// was teed, append a pointer to the full log.
func FormatError(label, target string, out Outcome) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s exit %d", label, target, out.ExitCode)
	stderrTrim := strings.TrimSpace(out.StderrTail)
	stdoutTrim := strings.TrimSpace(out.StdoutTail)
	wrote := false
	if stderrTrim != "" {
		fmt.Fprintf(&b, ": stderr=%q", stderrTrim)
		wrote = true
	}
	if stdoutTrim != "" {
		if wrote {
			b.WriteString(" ")
		} else {
			b.WriteString(": ")
		}
		fmt.Fprintf(&b, "stdout=%q", stdoutTrim)
		wrote = true
	}
	if !wrote {
		b.WriteString(": <no output captured>")
	}
	if out.LogPath != "" {
		fmt.Fprintf(&b, " (full log: %s)", out.LogPath)
	}
	return b.String()
}

// commandNotFoundExit is the status POSIX shells exit with when the
// command they were asked to run does not resolve on PATH.
const commandNotFoundExit = 127

// missingCommandPatterns extract the unresolved command from the shell's
// complaint: dash (`sh: 1: php: not found`), bash (`sh: line 1: php:
// command not found`) and env (`env: 'php': No such file or directory`).
var missingCommandPatterns = []*regexp.Regexp{
	regexp.MustCompile(`: ([^\s:]+): (?:command )?not found`),
	regexp.MustCompile(`env: '([^']+)': No such file or directory`),
}

// StepError is a step that ran and exited non-zero.
type StepError struct {
	Label   string
	Target  string
	Outcome Outcome
}

func (e *StepError) Error() string {
	msg := FormatError(e.Label, e.Target, e.Outcome)
	if !e.CommandNotFound() {
		return msg
	}
	what := "the command"
	if name := e.MissingCommand(); name != "" {
		what = "`" + name + "`"
	}
	return msg + "\nhint: " + what + " was not found on the PATH this step runs with (exit 127). " +
		"This is a configuration problem, not a database one: install it, or provide it from the worktree's " +
		"`.envrc` (treeman loads it via direnv)"
}

// CommandNotFound reports whether the shell could not resolve the
// step's command: nothing ran, so the target database is untouched.
func (e *StepError) CommandNotFound() bool { return e.Outcome.ExitCode == commandNotFoundExit }

// MissingCommand names the command the shell could not resolve, or ""
// when its complaint is not in a recognised form.
func (e *StepError) MissingCommand() string {
	if !e.CommandNotFound() {
		return ""
	}
	name := ""
	for _, re := range missingCommandPatterns {
		for _, m := range re.FindAllStringSubmatch(e.Outcome.StderrTail, -1) {
			name = m[1]
		}
		if name != "" {
			return name
		}
	}
	return ""
}

// IsCommandNotFound reports whether err is, or wraps, a StepError whose
// command did not resolve.
func IsCommandNotFound(err error) bool {
	se, ok := errors.AsType[*StepError](err)
	return ok && se.CommandNotFound()
}

// Run executes `spec.Run` via `sh -c` against `targetDB`.
// `inheritedEnv` is the env captured at CLI invocation (the daemon's
// PATH-aware env layered on top of its own); `spec.Env` values are
// rendered through `template.Render` with `tplCtx.WithTargetDB(targetDB)`
// — the same template pass that already produced `targetDB` — so they
// can reference every supported placeholder (`{target_db}`, `{slug}`,
// `{slug_dash}`, `{slug_redis_queue}`, `{slug_redis_cache}`, `{n}`,
// `{db:<index>}`)
// and a typo like `{target-db}` fails loud instead of being passed
// through to the subprocess. Rendered env entries are appended last
// so they win over the inherited base.
func Run(
	ctx context.Context,
	spec Spec,
	repoRoot string,
	targetDB string,
	tplCtx template.Context,
	inheritedEnv map[string]string,
) (Outcome, error) {
	if strings.TrimSpace(spec.Run) == "" {
		label := spec.Label
		if label == "" {
			label = "command"
		}
		return Outcome{ExitCode: -1}, fmt.Errorf("%s.run is required", label)
	}
	tplCtx = tplCtx.WithTargetDB(targetDB)
	renderedEnv := make(map[string]string, len(spec.Env))
	for k, tmpl := range spec.Env {
		v, err := template.Render(tmpl, tplCtx)
		if err != nil {
			return Outcome{ExitCode: -1}, fmt.Errorf("%s.env[%s]: %w", spec.Label, k, err)
		}
		// ${VAR} interpolation after {key} rendering — the escape
		// hatch for per-machine values in migrate/seed env (#78).
		renderedEnv[k] = envfile.ExpandVars(v, nil)
	}

	c := exec.CommandContext(ctx, "sh", "-c", spec.Run)
	c.Dir = repoRoot

	merged, err := shellenv.CommandEnv(ctx, inheritedEnv, repoRoot)
	if err != nil {
		return Outcome{ExitCode: -1}, fmt.Errorf("%s environment: %w", spec.Label, err)
	}
	merged["TREEMAN_TARGET_DB"] = targetDB
	maps.Copy(merged, renderedEnv)
	maps.Copy(merged, spec.ExtraEnv)
	c.Env = shellenv.Flatten(merged)

	var stdout, stderr bytes.Buffer
	var stdoutW io.Writer = tailWriter(&stdout, 16*1024)
	var stderrW io.Writer = tailWriter(&stderr, 16*1024)

	if spec.LogPath != "" {
		if mkErr := os.MkdirAll(filepath.Dir(spec.LogPath), 0o755); mkErr != nil {
			return Outcome{ExitCode: -1}, fmt.Errorf("%s log dir: %w", spec.Label, mkErr)
		}
		f, fErr := os.Create(spec.LogPath)
		if fErr != nil {
			return Outcome{ExitCode: -1}, fmt.Errorf("%s log open: %w", spec.Label, fErr)
		}
		defer func() { _ = f.Close() }()
		stdoutW = io.MultiWriter(stdoutW, f)
		stderrW = io.MultiWriter(stderrW, f)
	}
	c.Stdout = stdoutW
	c.Stderr = stderrW

	err = c.Run()
	out := Outcome{
		StdoutTail: stdout.String(),
		StderrTail: stderr.String(),
		LogPath:    spec.LogPath,
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		out.ExitCode = exitErr.ExitCode()
		return out, nil
	}
	if err != nil {
		out.ExitCode = -1
		return out, err
	}
	out.ExitCode = 0
	return out, nil
}

// tailWriter caps a bytes.Buffer at `n` bytes by truncating the
// front when growing. Cheap and lossy on the head; good enough for
// driver logs.
func tailWriter(buf *bytes.Buffer, n int) *capWriter {
	return &capWriter{buf: buf, cap: n}
}

type capWriter struct {
	buf *bytes.Buffer
	cap int
}

func (w *capWriter) Write(p []byte) (int, error) {
	if _, err := w.buf.Write(p); err != nil {
		return 0, err
	}
	if w.buf.Len() > w.cap {
		drop := w.buf.Len() - w.cap
		w.buf.Next(drop)
	}
	return len(p), nil
}
