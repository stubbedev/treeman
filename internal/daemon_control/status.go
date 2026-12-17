package daemon_control

import (
	"context"
	"errors"
	"fmt"

	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// The values of cli_out.DaemonStatus.Status.
const (
	StatusRunning          = "running"
	StatusNotRunning       = "not-running"
	StatusProtocolMismatch = "protocol-mismatch"
	StatusError            = "error"
)

// Status asks treemand how it is. A daemon that is down, speaks another
// protocol or answers with an error is a status, not a failure; only a
// call that broke after reaching the daemon fails.
func Status(ctx context.Context) (cli_out.DaemonStatus, error) {
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodStatus})
	var pme *rpc.ProtocolMismatchError
	switch {
	case errors.As(err, &pme):
		return cli_out.DaemonStatus{Status: StatusProtocolMismatch, Error: cli_out.String(err.Error())}, nil
	case errors.Is(err, rpc.ErrDaemonUnreachable):
		return cli_out.DaemonStatus{Status: StatusNotRunning, Error: cli_out.String(err.Error())}, nil
	case err != nil:
		return cli_out.DaemonStatus{}, fmt.Errorf("query daemon status: %w", err)
	case resp.Kind == rpc.KindError:
		return cli_out.DaemonStatus{Status: StatusError, Error: cli_out.String(resp.Message)}, nil
	}
	pid, watchers := int64(resp.Pid), int64(resp.WatcherCount)
	return cli_out.DaemonStatus{
		Status:   StatusRunning,
		Version:  cli_out.String(resp.DaemonVersion),
		PID:      &pid,
		Watchers: &watchers,
	}, nil
}
