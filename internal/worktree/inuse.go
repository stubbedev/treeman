package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/proc_use"
	"github.com/stubbedev/treeman/pkg/rpc"
)

type InUseError struct {
	Path    string
	Holders []proc_use.Holder
}

func (e *InUseError) Error() string {
	holders := make([]string, len(e.Holders))
	for i, h := range e.Holders {
		holders[i] = h.String()
	}
	return fmt.Sprintf("worktree %s is in use by %s; stop those processes or move them out of it, then retry",
		e.Path, strings.Join(holders, ", "))
}

func EnsureNotInUse(ctx context.Context, wtPath string) error {
	scan, err := proc_use.Under(ctx, wtPath)
	if err != nil {
		return fmt.Errorf("check whether worktree %s is in use: %w", wtPath, err)
	}
	daemon, err := daemonPID(ctx)
	if err != nil {
		return fmt.Errorf("check whether worktree %s is in use: %w", wtPath, err)
	}
	holders := foreignHolders(scan, os.Getpid(), daemon)
	if len(holders) == 0 {
		return nil
	}
	return cli_err.Classify(cli_err.KindConflict, &InUseError{Path: wtPath, Holders: holders})
}

func foreignHolders(scan proc_use.Scan, self, daemon int) []proc_use.Holder {
	var foreign []proc_use.Holder
	for _, h := range scan.Holders {
		if scan.Descends(self, h.PID) || (daemon > 0 && scan.Descends(h.PID, daemon)) {
			continue
		}
		foreign = append(foreign, h)
	}
	return foreign
}

func daemonPID(ctx context.Context) (int, error) {
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodStatus})
	if errors.Is(err, rpc.ErrDaemonUnreachable) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("ask the daemon for its pid: %w", err)
	}
	return int(resp.Pid), nil
}
