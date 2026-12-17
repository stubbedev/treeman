//go:build e2e

package cli_surface_e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/cli_err"
)

// runAtTerminal runs treeman on a pseudo-terminal through util-linux
// `script`, so stdin, stdout and stderr are all a terminal, and types
// answer into it. It returns what the terminal showed, as script
// recorded it, and the exit code.
func runAtTerminal(t *testing.T, e *env, cwd, answer string, args ...string) (string, int) {
	t.Helper()
	script, err := exec.LookPath("script")
	if err != nil {
		t.Fatalf("the pty tests need util-linux script on PATH: %v", err)
	}
	if version, err := exec.Command(script, "--version").CombinedOutput(); err != nil || !strings.Contains(string(version), "util-linux") {
		t.Fatalf("%s is not util-linux script (%v): %s", script, err, version)
	}
	quoted := make([]string, 0, len(args)+1)
	for _, a := range append([]string{sharedBin(t)}, args...) {
		quoted = append(quoted, "'"+strings.ReplaceAll(a, "'", `'\''`)+"'")
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinR.Close()
	defer stdinW.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	typescript := filepath.Join(t.TempDir(), "typescript")
	cmd := exec.CommandContext(ctx, script, "-q", "-f", "-e", "-c", strings.Join(quoted, " "), typescript)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), e.block()...)
	cmd.Stdin = stdinR
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %v at a terminal: %v", args, err)
	}
	if _, err := stdinW.WriteString(answer); err != nil {
		t.Fatal(err)
	}
	code := exitCode(cmd.Wait())
	out, err := os.ReadFile(typescript)
	if err != nil {
		t.Fatalf("read the terminal session of %v: %v", args, err)
	}
	return string(out), code
}

// TestDeclinedBatchDeleteAtATerminal pins #314's interactive half: a
// person who declines the one batch confirmation keeps the risky
// worktree, the clean one is still deleted, and the command names the
// skipped worktree and exits with the conflict code.
func TestDeclinedBatchDeleteAtATerminal(t *testing.T) {
	e := newEnv(t)
	f := newNoTerminalFixture(t, e)

	out, code := runAtTerminal(t, e, f.repo, "n\n", "worktree", "delete", "feature/clean", "feature/dirty")
	if want := cli_err.KindConflict.ExitCode(); code != want {
		t.Fatalf("exit = %d, want %d\n%s", code, want, out)
	}
	for _, want := range []string{
		"destroy 1 worktree with unregenerable state?",
		"deleting " + f.clean,
		"destroy confirmation declined, 1 worktree(s) not deleted: " + f.dirty,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("terminal output does not contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "deleting "+f.dirty) {
		t.Errorf("the declined worktree was deleted:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(f.dirty, "wip.txt")); err != nil {
		t.Errorf("the declined worktree lost its work: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		relDirty, err := filepath.Rel(f.repo, f.dirty)
		if err != nil {
			t.Fatal(err)
		}
		relClean, err := filepath.Rel(f.repo, f.clean)
		if err != nil {
			t.Fatal(err)
		}
		list := e.run(t, f.repo, "worktree", "list", "--plain")
		if !strings.Contains(list.stdout, relDirty) {
			t.Fatalf("the declined worktree must stay registered:\n%s", list.stdout)
		}
		if !strings.Contains(list.stdout, relClean) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the clean worktree must be torn down; still registered:\n%s", list.stdout)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
