package worktree

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/stubbedev/treeman/internal/daemon_control"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// EnsureDaemon tries to reach the daemon. If the probe fails it
// invokes `daemon_control.Start` inline (systemd / launchd when installed,
// else a detached binary), which returns once the daemon answers.
// Returns nil when the daemon is reachable and speaks the expected
// protocol. A ProtocolMismatchError is returned as-is — restarting
// the daemon behind the user's command would paper over the stale
// binary instead of telling them to fix it.
func EnsureDaemon(ctx context.Context) error {
	err := probeDaemon(ctx)
	var pme *rpc.ProtocolMismatchError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &pme):
		return err
	}
	if _, err := daemon_control.Start(ctx); err != nil {
		if errors.As(err, &pme) {
			return err
		}
		return fmt.Errorf("daemon start: %w — %s", err, daemonDebugHint())
	}
	return nil
}

// probeDaemon reports whether the daemon answers status with the
// protocol version this CLI speaks. MethodStatus rather than ping:
// status has always carried ProtocolVersion/DaemonVersion, so even a
// binary from before response stamping identifies itself here.
func probeDaemon(ctx context.Context) error {
	_, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodStatus})
	return err
}

// daemonDebugHint returns a one-liner pointing at the right log
// surface for the current platform.
func daemonDebugHint() string {
	switch runtime.GOOS {
	case "darwin":
		return "check `log show --predicate 'process == \"treemand\"' --last 5m` and run `treeman doctor`"
	default:
		return "check `journalctl --user -u treemand -n 50` and run `treeman doctor`"
	}
}

// Note: teardown/finalize are dispatched to the daemon over the RPC
// socket (see dispatch.go + CallWithStart). There is deliberately no
// "detach a CLI child to do the work" fallback — when the daemon can't
// be reached even after an autostart attempt, delete runs the teardown
// in-process and create surfaces a hard error; nothing forks a
// `treeman worktree …` subprocess.
