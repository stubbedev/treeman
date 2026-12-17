package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/proc_use"
	"github.com/stubbedev/treeman/internal/tmux"
	"github.com/stubbedev/treeman/pkg/rpc"
)

type PaneLister interface {
	ListPanes(ctx context.Context) ([]tmux.Pane, error)
}

type ancestry interface {
	Descends(pid, ancestor int) bool
}

type InUseHolder struct {
	proc_use.Holder
	Pane *tmux.Pane
}

func (h InUseHolder) paneShell() bool {
	return h.Pane != nil && h.Pane.PID == h.PID
}

func (h InUseHolder) String() string {
	if h.Pane == nil {
		return h.Holder.String()
	}
	return fmt.Sprintf("tmux pane %s (pid %d %q, %s)", h.Pane.Name, h.PID, h.Command, h.Use)
}

type InUseError struct {
	Path    string
	Holders []InUseHolder
}

func (e *InUseError) Error() string {
	holders := make([]string, len(e.Holders))
	allPaneShells := true
	for i, h := range e.Holders {
		holders[i] = h.String()
		allPaneShells = allPaneShells && h.paneShell()
	}
	remedy := "stop those processes or move them out of it"
	if allPaneShells {
		remedy = "cd out of it in those panes, or close them"
	}
	return fmt.Sprintf("worktree %s is in use by %s; %s, then retry", e.Path, strings.Join(holders, ", "), remedy)
}

func EnsureNotInUse(ctx context.Context, wtPath string, panes PaneLister) error {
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
	return cli_err.Classify(cli_err.KindConflict, &InUseError{Path: wtPath, Holders: locateHolders(ctx, holders, scan, panes)})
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

func locateHolders(ctx context.Context, holders []proc_use.Holder, tree ancestry, lister PaneLister) []InUseHolder {
	panes, err := lister.ListPanes(ctx)
	if err != nil {
		panes = nil
	}
	located := make([]InUseHolder, len(holders))
	for i, h := range holders {
		located[i] = InUseHolder{Holder: h, Pane: nearestPane(h.PID, tree, panes)}
	}
	return located
}

func nearestPane(pid int, tree ancestry, panes []tmux.Pane) *tmux.Pane {
	var nearest *tmux.Pane
	for i := range panes {
		p := &panes[i]
		if tree.Descends(pid, p.PID) && (nearest == nil || tree.Descends(p.PID, nearest.PID)) {
			nearest = p
		}
	}
	return nearest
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
