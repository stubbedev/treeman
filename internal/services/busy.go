package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/proc_group"
)

const (
	busyCheckTimeout = 30 * time.Second
	busyCheckGrace   = 2 * time.Second
	busyOutputLimit  = 2 << 10
	busyExitBusy     = 0
	busyExitNotBusy  = 1
)

type busyVerdict struct {
	busy bool
	err  error
}

func busyVerdictOf(exitCode int, waitErr error, output string) busyVerdict {
	switch {
	case waitErr != nil:
		return busyVerdict{busy: true, err: fmt.Errorf("%w%s", waitErr, outputSuffix(output))}
	case exitCode == busyExitBusy:
		return busyVerdict{busy: true}
	case exitCode == busyExitNotBusy:
		return busyVerdict{busy: false}
	default:
		return busyVerdict{busy: true, err: fmt.Errorf("exited with code %d, want %d (busy) or %d (not busy)%s",
			exitCode, busyExitBusy, busyExitNotBusy, outputSuffix(output))}
	}
}

func outputSuffix(output string) string {
	output = strings.TrimSpace(output)
	if output == "" {
		return ""
	}
	if len(output) > busyOutputLimit {
		output = "…" + output[len(output)-busyOutputLimit:]
	}
	return ": " + output
}

func (s *Set) busy(ctx context.Context, svc *Service) bool {
	verdict := s.runBusyCheck(ctx, svc)
	svc.mu.Lock()
	svc.busyErr = nil
	if verdict.err != nil {
		svc.busyErr = fmt.Errorf("service %s: busy check `%s`: %w; keeping it running", svc.id, svc.spec.cfg.Busy, verdict.err)
	}
	busyErr := svc.busyErr
	svc.mu.Unlock()
	if busyErr != nil {
		s.emit(Event{Kind: EventError, Service: svc.id, Err: busyErr})
	}
	return verdict.busy
}

func (s *Set) runBusyCheck(ctx context.Context, svc *Service) busyVerdict {
	env, err := s.getEnvFunc()(ctx, svc.id)
	if err != nil {
		return busyVerdict{busy: true, err: fmt.Errorf("build its environment: %w", err)}
	}
	svc.mu.Lock()
	port := svc.internalPort
	svc.mu.Unlock()
	if port != 0 {
		env = appendEnv(env, "PORT", strconv.Itoa(int(port)))
	}
	var output bytes.Buffer
	g, err := proc_group.Start(proc_group.Spec{
		Shell:  svc.spec.cfg.Busy,
		Dir:    svc.spec.dir,
		Env:    env,
		Stdout: &output,
		Stderr: &output,
	})
	if err != nil {
		return busyVerdict{busy: true, err: err}
	}
	timeout := time.NewTimer(busyCheckTimeout)
	defer timeout.Stop()
	select {
	case <-g.Done():
		code, waitErr := g.Wait()
		return busyVerdictOf(code, waitErr, output.String())
	case <-timeout.C:
		err = fmt.Errorf("did not finish within %s", busyCheckTimeout)
	case <-ctx.Done():
		err = fmt.Errorf("canceled: %w", ctx.Err())
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), busyCheckGrace*2)
	defer cancel()
	if stopErr := g.Stop(stopCtx, busyCheckGrace); stopErr != nil {
		err = errors.Join(err, fmt.Errorf("stop it: %w", stopErr))
	}
	return busyVerdict{busy: true, err: err}
}
