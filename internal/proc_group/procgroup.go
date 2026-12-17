package proc_group

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"syscall"
	"time"

	"github.com/stubbedev/treeman/internal/detach"
	"github.com/stubbedev/treeman/pkg/safe_go"
)

const goneProbeInterval = 20 * time.Millisecond

type Spec struct {
	Shell  string
	Dir    string
	Env    []string
	Stdout io.Writer
	Stderr io.Writer
}

type Group struct {
	cmd      *exec.Cmd
	done     chan struct{}
	exitCode int
	err      error
}

func Start(spec Spec) (*Group, error) {
	c := exec.Command("/bin/sh", "-c", spec.Shell) //nolint:noctx // the group outlives its caller's ctx; Stop ends it
	c.Dir = spec.Dir
	c.Env = spec.Env
	c.Stdout = spec.Stdout
	c.Stderr = spec.Stderr
	if err := detach.NewSession(c); err != nil {
		return nil, fmt.Errorf("start `%s` in its own process group: %w", spec.Shell, err)
	}
	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("start `%s` in its own process group: %w", spec.Shell, err)
	}
	g := &Group{cmd: c, done: make(chan struct{})}
	safe_go.Go("procgroup:reap", spec.Shell, func() { g.reap(spec.Shell) })
	return g, nil
}

func (g *Group) reap(shell string) {
	defer close(g.done)
	err := g.cmd.Wait()
	if err == nil {
		return
	}
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if ok && exitErr.ExitCode() >= 0 {
		g.exitCode = exitErr.ExitCode()
		return
	}
	g.exitCode = -1
	g.err = fmt.Errorf("`%s` (pid %d) ended abnormally: %w", shell, g.PID(), err)
}

func (g *Group) PID() int {
	return g.cmd.Process.Pid
}

func (g *Group) Done() <-chan struct{} {
	return g.done
}

func (g *Group) Wait() (exitCode int, err error) {
	<-g.done
	return g.exitCode, g.err
}

func (g *Group) Stop(ctx context.Context, grace time.Duration) error {
	if err := g.signal(syscall.SIGTERM); err != nil {
		return err
	}
	graceCtx, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	if g.awaitGone(graceCtx) == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := g.signal(syscall.SIGKILL); err != nil {
		return err
	}
	return g.awaitGone(ctx)
}

func (g *Group) signal(sig syscall.Signal) error {
	err := Signal(g.PID(), sig)
	if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
		return nil
	}
	return err
}

func (g *Group) awaitGone(ctx context.Context) error {
	select {
	case <-g.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	ticker := time.NewTicker(goneProbeInterval)
	defer ticker.Stop()
	for Alive(g.PID()) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}
