package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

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

type HolderPolicy int

const (
	RefuseHolders HolderPolicy = iota
	StopHolders
)

type stopSchedule struct {
	terminateGrace time.Duration
	killGrace      time.Duration
	poll           time.Duration
}

var defaultStopSchedule = stopSchedule{
	terminateGrace: 5 * time.Second,
	killGrace:      2 * time.Second,
	poll:           100 * time.Millisecond,
}

type holderScanner struct {
	wtPath string
	panes  PaneLister
	daemon int
}

func newHolderScanner(ctx context.Context, wtPath string, panes PaneLister) (holderScanner, error) {
	daemon, err := daemonPID(ctx)
	if err != nil {
		return holderScanner{}, fmt.Errorf("check whether worktree %s is in use: %w", wtPath, err)
	}
	return holderScanner{wtPath: wtPath, panes: panes, daemon: daemon}, nil
}

func (s holderScanner) scan(ctx context.Context) ([]InUseHolder, error) {
	scan, err := proc_use.Under(ctx, s.wtPath)
	if err != nil {
		return nil, fmt.Errorf("check whether worktree %s is in use: %w", s.wtPath, err)
	}
	holders := foreignHolders(scan, os.Getpid(), s.daemon)
	if len(holders) == 0 {
		return nil, nil
	}
	return locateHolders(ctx, holders, scan, s.panes), nil
}

func (s holderScanner) inUse(holders []InUseHolder) *InUseError {
	return &InUseError{Path: s.wtPath, Holders: holders}
}

func EnsureNotInUse(ctx context.Context, wtPath string, panes PaneLister) error {
	scanner, err := newHolderScanner(ctx, wtPath, panes)
	if err != nil {
		return err
	}
	holders, err := scanner.scan(ctx)
	if err != nil || len(holders) == 0 {
		return err
	}
	return cli_err.Classify(cli_err.KindConflict, scanner.inUse(holders))
}

func StopUsers(ctx context.Context, wtPath string, panes PaneLister, sink Sink) error {
	return stopUsers(ctx, wtPath, panes, sink, defaultStopSchedule)
}

func stopUsers(ctx context.Context, wtPath string, panes PaneLister, sink Sink, schedule stopSchedule) error {
	scanner, err := newHolderScanner(ctx, wtPath, panes)
	if err != nil {
		return err
	}
	holders, err := scanner.scan(ctx)
	if err != nil || len(holders) == 0 {
		return err
	}
	for _, h := range holders {
		sink.Info("stopping %s", h)
	}
	for _, step := range []struct {
		signal os.Signal
		grace  time.Duration
	}{{syscall.SIGTERM, schedule.terminateGrace}, {os.Kill, schedule.killGrace}} {
		if err := signalHolders(holders, step.signal); err != nil {
			return fmt.Errorf("stop the processes using worktree %s: %w", wtPath, err)
		}
		holders, err = scanner.awaitRelease(ctx, step.grace, schedule.poll)
		if err != nil || len(holders) == 0 {
			return err
		}
	}
	return cli_err.Classify(cli_err.KindConflict, fmt.Errorf("processes survived SIGKILL: %w", scanner.inUse(holders)))
}

func (s holderScanner) awaitRelease(ctx context.Context, grace, poll time.Duration) ([]InUseHolder, error) {
	deadline := time.Now().Add(grace)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		holders, err := s.scan(ctx)
		if err != nil || len(holders) == 0 || !time.Now().Before(deadline) {
			return holders, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func clearHolders(ctx context.Context, wtPath string, req DeleteRequest, sink Sink) error {
	switch req.Holders {
	case StopHolders:
		return StopUsers(ctx, wtPath, req.Panes, sink)
	case RefuseHolders:
		return EnsureNotInUse(ctx, wtPath, req.Panes)
	}
	return fmt.Errorf("unknown holder policy %d", req.Holders)
}

func signalHolders(holders []InUseHolder, signal os.Signal) error {
	for _, h := range holders {
		if err := signalProcess(h.PID, signal); err != nil {
			return fmt.Errorf("send %s to %s: %w", signal, h, err)
		}
	}
	return nil
}

func signalProcess(pid int, signal os.Signal) error {
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer func() { _ = process.Release() }()
	err = process.Signal(signal)
	if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
		return nil
	}
	return err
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
