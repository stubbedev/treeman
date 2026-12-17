package daemonctl

import (
	"context"
	"errors"
	"fmt"

	"github.com/stubbedev/treeman/pkg/cliout"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// The values of cliout.DaemonStatus.Status.
const (
	StatusRunning          = "running"
	StatusNotRunning       = "not-running"
	StatusProtocolMismatch = "protocol-mismatch"
	StatusError            = "error"
)

// Status asks treemand how it is. A daemon that is down, speaks another
// protocol or answers with an error is a status, not a failure; only a
// call that broke after reaching the daemon fails.
func Status(ctx context.Context) (cliout.DaemonStatus, error) {
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodStatus})
	var pme *rpc.ProtocolMismatchError
	switch {
	case errors.As(err, &pme):
		return cliout.DaemonStatus{Status: StatusProtocolMismatch, Error: cliout.String(err.Error())}, nil
	case errors.Is(err, rpc.ErrDaemonUnreachable):
		return cliout.DaemonStatus{Status: StatusNotRunning, Error: cliout.String(err.Error())}, nil
	case err != nil:
		return cliout.DaemonStatus{}, fmt.Errorf("query daemon status: %w", err)
	case resp.Kind == rpc.KindError:
		return cliout.DaemonStatus{Status: StatusError, Error: cliout.String(resp.Message)}, nil
	}
	pid, watchers := int64(resp.Pid), int64(resp.WatcherCount)
	return cliout.DaemonStatus{
		Status:   StatusRunning,
		Version:  cliout.String(resp.DaemonVersion),
		PID:      &pid,
		Watchers: &watchers,
	}, nil
}
