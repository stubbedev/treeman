//go:build e2e

package cli_surface_e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/cli_err"
)

// slowSetupConfig gives a worktree a setup hook that outlasts any
// timeout the tests pass, then leaves a marker behind.
const slowSetupConfig = `worktrees:
  root: .worktrees
setup:
  slow:
    run: "sleep 4 && touch slow-setup-done"
`

// failingHookConfig makes every prepare fail in its hook.
const failingHookConfig = `hooks:
  ready:
    - run: "exit 17"
`

// wantExit fails t unless res exited with want.
func wantExit(t *testing.T, res cliResult, want int) {
	t.Helper()
	if got := exitCode(res.err); got != want {
		t.Fatalf("exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", got, want, res.stdout, res.stderr)
	}
}

// TestExitCodes pins #313: each exit code has a case that produces it,
// so a script can branch on the code alone.
func TestExitCodes(t *testing.T) {
	t.Run("1 failed: a hook exits non-zero", func(t *testing.T) {
		e := newEnv(t)
		repo := newGitRepo(t)
		writeConfig(t, repo, failingHookConfig)
		wantExit(t, e.run(t, repo, "db", "prepare", "--no-daemon"), cli_err.ExitFailure)
	})

	t.Run("2 usage: a removed spelling names its replacement", func(t *testing.T) {
		e := newEnv(t)
		repo := newGitRepo(t)
		writeConfig(t, repo, minimalConfig)
		for _, args := range [][]string{
			{"db", "prepare", "--foreground"},
			{"worktree", "delete", "x", "-f"},
		} {
			res := e.run(t, repo, args...)
			wantExit(t, res, cli_err.KindUsage.ExitCode())
			if !strings.Contains(res.stderr, "--wait") {
				t.Errorf("%v: stderr does not name --wait:\n%s", args, res.stderr)
			}
		}
	})

	t.Run("2 usage: --timeout without --wait", func(t *testing.T) {
		e := newEnv(t)
		repo := newGitRepo(t)
		writeConfig(t, repo, minimalConfig)
		res := e.run(t, repo, "db", "prepare", "--timeout", "1s")
		wantExit(t, res, cli_err.KindUsage.ExitCode())
		if !strings.Contains(res.stderr, "--timeout bounds --wait") {
			t.Errorf("stderr does not explain the pairing:\n%s", res.stderr)
		}
	})

	t.Run("2 usage: a stray argument", func(t *testing.T) {
		e := newEnv(t)
		wantExit(t, e.run(t, e.home, "daemon", "status", "--verbose", "extra"), cli_err.KindUsage.ExitCode())
	})

	t.Run("3 daemon unavailable: --require-daemon with treemand down", func(t *testing.T) {
		e := newEnv(t)
		repo := newGitRepo(t)
		writeConfig(t, repo, minimalConfig)
		res := e.run(t, repo, "--require-daemon", "db", "prepare")
		wantExit(t, res, cli_err.KindDaemonUnavailable.ExitCode())
		if !strings.Contains(res.stderr, "treeman daemon start") {
			t.Errorf("stderr does not say how to start treemand:\n%s", res.stderr)
		}
	})

	t.Run("4 not found: a repo that is not enrolled", func(t *testing.T) {
		e := newEnv(t)
		repo := newGitRepo(t)
		res := e.run(t, repo, "registry", "remove", "--yes")
		wantExit(t, res, cli_err.KindNotFound.ExitCode())
		if !strings.Contains(res.stderr, "repo not enrolled") {
			t.Errorf("stderr does not name the missing repo:\n%s", res.stderr)
		}
	})

	t.Run("4 not found: a worktree that matches nothing", func(t *testing.T) {
		e := newEnv(t)
		repo, _, _ := makeWorktreeFixture(t, e)
		wantExit(t, e.run(t, repo, "worktree", "wait", "no-such-worktree"), cli_err.KindNotFound.ExitCode())
	})

	t.Run("5 timeout: --wait --timeout gives up and the work keeps running", func(t *testing.T) {
		e := newEnv(t)
		repo := newGitRepo(t)
		writeConfig(t, repo, slowSetupConfig)
		started := time.Now()
		res := e.run(t, repo, "worktree", "create", "feature/slow", "--setup", "--wait", "--timeout", "1ms")
		wantExit(t, res, cli_err.KindTimeout.ExitCode())
		if elapsed := time.Since(started); elapsed > 3*time.Second {
			t.Errorf("the wait took %s; the 1ms timeout did not end it before the hook", elapsed)
		}
		if !strings.Contains(res.stderr, "may still be running") {
			t.Errorf("stderr does not say the work may still run:\n%s", res.stderr)
		}
		marker := filepath.Join(repo, ".worktrees", "feature", "slow", "slow-setup-done")
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("the hook had already finished when the timeout fired")
		}
		// The daemon registers the worktree a moment after the create was
		// dispatched; until then the name matches nothing.
		var wait cliResult
		for range 50 {
			wait = e.run(t, repo, "worktree", "wait", "feature/slow", "--timeout", "1m")
			if exitCode(wait.err) != cli_err.KindNotFound.ExitCode() {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		wantExit(t, wait, 0)
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("the setup did not keep running after the timeout: %v", err)
		}
	})

	t.Run("6 conflict: a safety check --force would pass", func(t *testing.T) {
		e := newEnv(t)
		repo, _, _ := makeWorktreeFixture(t, e)
		res := e.run(t, repo, "registry", "remove", "--yes")
		wantExit(t, res, cli_err.KindConflict.ExitCode())
		if !strings.Contains(res.stderr, "--force") {
			t.Errorf("stderr does not name --force:\n%s", res.stderr)
		}

		fresh := newGitRepo(t)
		wantExit(t, e.run(t, fresh, "init"), 0)
		wantExit(t, e.run(t, fresh, "init"), cli_err.KindConflict.ExitCode())
	})

	t.Run("130 interrupted: SIGINT stops a wait", func(t *testing.T) {
		e := newEnv(t)
		repo, _, _ := makeWorktreeFixture(t, e)
		cmd := exec.Command(sharedBin(t), "worktree", "wait", "feat_a")
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), e.block()...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if got := exitCode(err); got != cli_err.KindInterrupted.ExitCode() {
				t.Fatalf("exit = %d, want %d\nstderr:\n%s", got, cli_err.KindInterrupted.ExitCode(), stderr.String())
			}
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("worktree wait did not stop on SIGINT")
		}
	})
}
