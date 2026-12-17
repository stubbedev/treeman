// Package daemon_control starts and stops `treemand` without shelling
// through `treeman daemon …`. Shared by the CLI (`treeman daemon
// start|stop`) and the MCP `daemon_control` tool so neither needs to
// fork the parent binary just to flip the daemon's state.
package daemon_control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/detach"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// LaunchdLabel is the LaunchAgent identifier the macOS installer
// uses. Exposed so callers can mirror it from a single source.
const LaunchdLabel = "dev.stubbe.treemand"

// goos is the OS selector for Start/Stop. It mirrors runtime.GOOS in
// production and is overridable in tests so the launchd (darwin) and
// systemd (linux) branches can both be exercised on a single host.
var goos = runtime.GOOS

// systemdAvailable reports whether systemctl is on PATH — the probe
// Install/Uninstall use so systemd-less hosts (Alpine, Artix, WSL1,
// containers, chroots) get an actionable message instead of a raw
// exec error. Overridable in tests like goos.
var systemdAvailable = func() bool { _, err := exec.LookPath("systemctl"); return err == nil }

const readyTimeout = 10 * time.Second

const readyPoll = 100 * time.Millisecond

// Start brings treemand up and returns once it answers on its socket,
// so a command issued right after it reaches the daemon (#237). Tries
// the OS-native init first (systemd --user on Linux, launchctl
// kickstart on macOS) so an installed auto-start unit keeps managing
// the process; otherwise it forks the `treemand` binary detached and
// returns the spawned PID.
//
// Returns (pid, nil) when the binary was forked; (0, nil) when the
// init system handled it. A daemon that answers with another protocol
// version fails with rpc.ProtocolMismatchError.
func Start(ctx context.Context) (int, error) {
	pid, err := launch(ctx)
	if err != nil {
		return 0, err
	}
	return pid, awaitAnswer(ctx, readyTimeout)
}

func awaitAnswer(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(readyPoll)
	defer ticker.Stop()
	for {
		_, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodStatus})
		if err == nil {
			return nil
		}
		if _, mismatch := errors.AsType[*rpc.ProtocolMismatchError](err); mismatch {
			return err
		}
		select {
		case <-ctx.Done():
			if !errors.Is(err, rpc.ErrDaemonUnreachable) {
				err = fmt.Errorf("%w: %w", rpc.ErrDaemonUnreachable, err)
			}
			return fmt.Errorf("treemand did not answer on its socket within %s: %w", timeout, err)
		case <-ticker.C:
		}
	}
}

func launch(ctx context.Context) (int, error) {
	switch goos {
	case "darwin":
		uid := os.Getuid()
		domain := fmt.Sprintf("gui/%d", uid)
		if err := exec.CommandContext(ctx, "launchctl", "kickstart", "-k", domain+"/"+LaunchdLabel).Run(); err == nil {
			return 0, nil
		}
	default:
		if err := exec.CommandContext(ctx, "systemctl", "--user", "is-enabled", "treemand").Run(); err == nil {
			return 0, exec.CommandContext(ctx, "systemctl", "--user", "start", "treemand").Run()
		}
	}

	binPath, err := exec.LookPath("treemand")
	if err != nil {
		return 0, fmt.Errorf("treemand not on PATH: %w", err)
	}
	cmd := exec.Command(binPath) //nolint:noctx // detached daemon fork; must outlive caller ctx
	if err := detach.NewSession(cmd); err != nil {
		return 0, fmt.Errorf("start treemand detached: %w", err)
	}
	cmd.Env = daemonEnvironment(os.Environ())
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s for treemand output: %w", os.DevNull, err)
	}
	// The child gets its own descriptor; ours is only needed until it
	// starts.
	defer func() { _ = devNull.Close() }()
	cmd.Stdout, cmd.Stderr = devNull, devNull
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start %s: %w", binPath, err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

func daemonEnvironment(environ []string) []string {
	filtered := make([]string, 0, len(environ))
	for _, entry := range environ {
		if !strings.HasPrefix(entry, "TREEMAN_CONFIG=") {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

// Stop asks treemand to shut down. Prefers the OS-native init when
// available so an auto-start unit doesn't immediately respawn the
// process; falls back to the shutdown RPC.
func Stop(ctx context.Context) error {
	switch goos {
	case "darwin":
		uid := os.Getuid()
		domain := fmt.Sprintf("gui/%d", uid)
		if err := exec.CommandContext(ctx, "launchctl", "kill", "TERM", domain+"/"+LaunchdLabel).Run(); err == nil {
			return nil
		}
	default:
		if err := exec.CommandContext(ctx, "systemctl", "--user", "is-active", "treemand").Run(); err == nil {
			return exec.CommandContext(ctx, "systemctl", "--user", "stop", "treemand").Run()
		}
	}
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodShutdown})
	if err != nil {
		return err
	}
	if err := resp.Failure(); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	return nil
}

// StopViaRPC bypasses the OS init layer and asks the daemon directly
// via its shutdown RPC. Used by callers that don't want to disturb
// any installed auto-start unit (e.g. MCP agents that only have
// daemon-socket access).
func StopViaRPC(ctx context.Context) error {
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodShutdown})
	if err != nil {
		return err
	}
	if err := resp.Failure(); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	return nil
}
