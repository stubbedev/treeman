package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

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
	for i, h := range e.Holders {
		holders[i] = h.String()
	}
	return fmt.Sprintf("worktree %s is still in use after SIGKILL by %s", e.Path, strings.Join(holders, ", "))
}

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
	spared []int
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
	return s.locateForeign(ctx, scan), nil
}

func (s holderScanner) locateForeign(ctx context.Context, scan proc_use.Scan) []InUseHolder {
	holders := foreignHolders(scan, append(scan.Lineage(os.Getpid()), s.spared...), s.daemon)
	if len(holders) == 0 {
		return nil
	}
	return locateHolders(ctx, holders, scan, s.panes)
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

// StopUsers stops the processes using the worktree at wtPath, naming
// each one, and returns once they are gone. It spares the calling
// process, its ancestors and the daemon's processes.
func StopUsers(ctx context.Context, wtPath string, panes PaneLister, sink Sink) error {
	scanner, err := newHolderScanner(ctx, wtPath, panes)
	if err != nil {
		return err
	}
	return scanner.stop(ctx, sink, defaultStopSchedule)
}

// StopUsersFromDaemon is StopUsers run by the daemon for a caller that
// already named them with announceUsers and does not wait: spared is
// what announceUsers returned.
func StopUsersFromDaemon(ctx context.Context, wtPath string, spared []int, panes PaneLister) error {
	scanner := holderScanner{wtPath: wtPath, panes: panes, daemon: os.Getpid(), spared: spared}
	return scanner.stop(ctx, NoopSink{}, defaultStopSchedule)
}

// announceUsers names the processes the daemon is about to stop and
// returns the pids it must spare: this process and its ancestors.
func announceUsers(ctx context.Context, wtPath string, panes PaneLister, sink Sink) ([]int, error) {
	scanner, err := newHolderScanner(ctx, wtPath, panes)
	if err != nil {
		return nil, err
	}
	scan, err := proc_use.Under(ctx, wtPath)
	if err != nil {
		return nil, fmt.Errorf("check whether worktree %s is in use: %w", wtPath, err)
	}
	announceStop(sink, scanner.locateForeign(ctx, scan))
	return scan.Lineage(os.Getpid()), nil
}

func announceStop(sink Sink, holders []InUseHolder) {
	for _, h := range holders {
		sink.Info("stopping %s", h)
	}
}

func (s holderScanner) stop(ctx context.Context, sink Sink, schedule stopSchedule) error {
	holders, err := s.scan(ctx)
	if err != nil || len(holders) == 0 {
		return err
	}
	announceStop(sink, holders)
	for _, step := range []struct {
		signal os.Signal
		grace  time.Duration
	}{{syscall.SIGTERM, schedule.terminateGrace}, {os.Kill, schedule.killGrace}} {
		if err := signalHolders(holders, step.signal); err != nil {
			return fmt.Errorf("stop the processes using worktree %s: %w", s.wtPath, err)
		}
		holders, err = s.awaitRelease(ctx, step.grace, schedule.poll)
		if err != nil || len(holders) == 0 {
			return err
		}
	}
	return &InUseError{Path: s.wtPath, Holders: holders}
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

func foreignHolders(scan proc_use.Scan, spared []int, daemon int) []proc_use.Holder {
	var foreign []proc_use.Holder
	for _, h := range scan.Holders {
		if slices.Contains(spared, h.PID) || (daemon > 0 && scan.Descends(h.PID, daemon)) {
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
