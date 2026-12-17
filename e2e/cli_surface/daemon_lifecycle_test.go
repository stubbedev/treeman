//go:build e2e

// Daemon lifecycle CLI coverage: `treeman daemon start` / `status` /
// `reload` / `stop` driven against a REAL treemand process, fully
// isolated (own socket, DB, HOME, XDG dirs). The other daemon CLI
// tests (admin_test.go) only exercise the no-daemon error paths; this
// is the one that proves the start→status→reload→stop happy path.
//
// `daemon install` / `uninstall` are deliberately NOT covered e2e:
// they run `systemctl --user enable --now` (or launchctl) against the
// real per-user service manager, which a test must not mutate.
package cli_surface_e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/test_socket"
	"github.com/stubbedev/treeman/pkg/rpc"
)

var (
	daemonBinOnce sync.Once
	daemonBinDir  string
	daemonBinErr  error
)

// sharedDaemonBinDir compiles treemand once and returns the directory
// holding the binary (so callers can prepend it to PATH — daemonctl
// resolves treemand via exec.LookPath).
func sharedDaemonBinDir(t *testing.T) string {
	t.Helper()
	daemonBinOnce.Do(func() {
		if _, err := exec.LookPath("go"); err != nil {
			daemonBinErr = err
			return
		}
		repoRoot, err := os.Getwd()
		if err != nil {
			daemonBinErr = err
			return
		}
		repoRoot = filepath.Dir(filepath.Dir(repoRoot))
		dir, err := os.MkdirTemp("", "treemand-e2e-bin-*")
		if err != nil {
			daemonBinErr = err
			return
		}
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "treemand"), "./cmd/treemand")
		cmd.Dir = repoRoot
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			daemonBinErr = err
			return
		}
		daemonBinDir = dir
	})
	if daemonBinErr != nil {
		t.Skipf("treemand build failed / skipped: %v", daemonBinErr)
	}
	return daemonBinDir
}

// daemonCommand builds a treemand process confined to e's store and
// XDG dirs, serving sock.
func daemonCommand(t *testing.T, e *env, sock string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(filepath.Join(sharedDaemonBinDir(t), "treemand"))
	cmd.Env = append(os.Environ(), e.block()...)
	cmd.Env = append(cmd.Env, "TREEMAN_SOCKET="+sock)
	return cmd
}

// spawnDaemon starts an isolated treemand in the background and kills
// it when the test ends.
func spawnDaemon(t *testing.T, e *env, sock string) {
	t.Helper()
	cmd := daemonCommand(t, e, sock)
	if err := cmd.Start(); err != nil {
		t.Fatalf("treemand start: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
}

// waitForPing polls $TREEMAN_SOCKET until the daemon answers ping.
func waitForPing(t *testing.T) rpc.Response {
	t.Helper()
	ctx := context.Background()
	for range 50 {
		resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodPing})
		if err == nil {
			return resp
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("ping never succeeded against the live daemon")
	return rpc.Response{}
}

// TestSecondDaemonRefusesSharedStore pins issue #127: a second treemand
// pointed at a store another daemon serves must exit without touching
// it — before the daemon lock it unlinked the live socket and its boot
// sweep failed the first daemon's in-flight creates as "stale".
func TestSecondDaemonRefusesSharedStore(t *testing.T) {
	e := newEnv(t)
	sock := test_socket.Path(t, "treeman.sock")
	spawnDaemon(t, e, sock)
	t.Setenv("TREEMAN_SOCKET", sock)
	waitForPing(t)

	second := daemonCommand(t, e, sock)
	var stderr strings.Builder
	second.Stderr = &stderr
	done := make(chan error, 1)
	if err := second.Start(); err != nil {
		t.Fatalf("second treemand start: %v", err)
	}
	go func() { done <- second.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("second treemand exited 0 against a store another daemon serves")
		}
	case <-time.After(10 * time.Second):
		_ = second.Process.Kill()
		t.Fatal("second treemand kept running against a store another daemon serves")
	}
	if !strings.Contains(stderr.String(), "another treemand is already serving this store") {
		t.Errorf("second treemand stderr = %q, want the already-serving error", stderr.String())
	}
	if _, err := rpc.Call(context.Background(), rpc.Request{Method: rpc.MethodPing}); err != nil {
		t.Fatalf("first daemon unreachable after the second one exited: %v", err)
	}
}

var pidRe = regexp.MustCompile(`pid (\d+)`)

func TestDaemonStartStatusReloadStop(t *testing.T) {
	binDir := sharedDaemonBinDir(t)
	e := newEnv(t)

	sock := test_socket.Path(t, "treeman.sock")

	// run with treemand on PATH + the pinned socket. The daemon
	// (spawned by `daemon start` via exec.Command with inherited env)
	// picks up the same TREEMAN_SOCKET, so CLI and daemon agree.
	run := func(args ...string) cliResult {
		cmd := exec.Command(sharedBin(t), args...)
		cmd.Env = append(os.Environ(), e.block()...)
		cmd.Env = append(cmd.Env,
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"TREEMAN_SOCKET="+sock,
		)
		var sout, serr strings.Builder
		cmd.Stdout = &sout
		cmd.Stderr = &serr
		err := cmd.Run()
		return cliResult{stdout: sout.String(), stderr: serr.String(), err: err}
	}

	// start
	startRes := run("daemon", "start")
	if startRes.err != nil {
		t.Fatalf("daemon start failed: %v\nstdout:%s\nstderr:%s", startRes.err, startRes.stdout, startRes.stderr)
	}
	// Best-effort reap so a hung daemon never outlives the test.
	if m := pidRe.FindStringSubmatch(startRes.stdout); m != nil {
		if pid, perr := strconv.Atoi(m[1]); perr == nil {
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		}
	}

	// status — poll until the daemon has bound the socket + answers.
	var statusUp bool
	for i := 0; i < 40; i++ {
		res := run("daemon", "status", "--json")
		if res.err == nil && strings.Contains(res.stdout, `"status":"running"`) {
			statusUp = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !statusUp {
		t.Fatalf("daemon never reported running after start")
	}

	verbose := run("daemon", "status", "--verbose", "--json")
	if verbose.err != nil {
		t.Fatalf("daemon status --verbose --json failed: %v\nstderr:%s", verbose.err, verbose.stderr)
	}
	var state map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(verbose.stdout)), &state); err != nil {
		t.Fatalf("decode daemon status --verbose JSON: %v\nstdout:%s", err, verbose.stdout)
	}
	if _, ok := state["watchers"]; !ok {
		t.Errorf("daemon status --verbose JSON lacks watchers: %v", state)
	}

	// reload (all repos) — exercises the MethodConfigReload RPC path.
	reloadRes := run("daemon", "reload")
	if reloadRes.err != nil {
		t.Errorf("daemon reload failed: %v\nstderr:%s", reloadRes.err, reloadRes.stderr)
	}

	// stop — graceful shutdown via RPC.
	stopRes := run("daemon", "stop")
	if stopRes.err != nil {
		t.Errorf("daemon stop failed: %v\nstderr:%s", stopRes.err, stopRes.stderr)
	}

	// status — poll until it reports not-running (socket gone).
	var down bool
	for i := 0; i < 40; i++ {
		res := run("daemon", "status", "--json")
		if strings.Contains(res.stdout, `"status":"not-running"`) {
			down = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !down {
		t.Errorf("daemon still reported running after stop")
	}
}

// TestDoctorFixStartsDaemon pins the #80 acceptance criterion: with a
// stopped daemon, `doctor --fix` brings it up via EnsureDaemon and the
// re-run daemon check reports ok. The socket-detail criterion (a
// TREEMAN_SOCKET override is named in the unreachable detail) is
// asserted against the same isolated env before the fix runs.
func TestDoctorFixStartsDaemon(t *testing.T) {
	binDir := sharedDaemonBinDir(t)
	e := newEnv(t)

	sock := test_socket.Path(t, "treeman.sock")

	run := func(args ...string) cliResult {
		cmd := exec.Command(sharedBin(t), args...)
		cmd.Env = append(os.Environ(), e.block()...)
		cmd.Env = append(cmd.Env,
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"TREEMAN_SOCKET="+sock,
		)
		var sout, serr strings.Builder
		cmd.Stdout = &sout
		cmd.Stderr = &serr
		err := cmd.Run()
		return cliResult{stdout: sout.String(), stderr: serr.String(), err: err}
	}

	// Before the fix: the daemon check must name the socket path AND
	// the override in its detail.
	// A failing check (an engine of this repo's config that is not
	// running) exits non-zero; the checks are printed either way.
	before := run("doctor", "--json")
	if !strings.Contains(before.stdout, sock) || !strings.Contains(before.stdout, "TREEMAN_SOCKET="+sock) {
		t.Errorf("unreachable detail must name the socket path + override:\n%s", before.stdout)
	}

	// Fix: should start the daemon and re-report the check as ok. Run
	// with --json so the ok status is greppable, and --yes because
	// without a terminal a fix's consent is otherwise a usage error (#314).
	fixRes := run("--yes", "doctor", "--fix", "--json")
	// daemon start may print a pid line; reap the process if we can.
	if m := pidRe.FindStringSubmatch(fixRes.stdout); m != nil {
		if pid, perr := strconv.Atoi(m[1]); perr == nil {
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		}
	}
	if !strings.Contains(fixRes.stdout, `"name":"daemon","status":"ok"`) {
		t.Errorf("doctor --fix should end with the daemon check ok:\n%s", fixRes.stdout)
	}

	// Best-effort shutdown so the spawned daemon doesn't outlive the test.
	_ = run("daemon", "stop")
}
