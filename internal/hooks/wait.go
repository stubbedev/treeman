package hooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/stubbedev/treeman/internal/proc_group"
	"github.com/stubbedev/treeman/internal/progress"
	"github.com/stubbedev/treeman/pkg/safe_go"
)

const (
	logGrowthPoll = 15 * time.Second
	StopGrace     = 10 * time.Second
)

func waitGroups(ctx context.Context, procs []*proc_group.Group, groups []GroupOutcome, afterExit func(idx int)) error {
	stop := reportWhileLogsGrow(ctx, groups)
	defer stop()
	var stopErr error
	stopped := false
	for idx, g := range procs {
		if !stopped {
			select {
			case <-g.Done():
			case <-ctx.Done():
				stopped = true
				stopErr = stopRunning(procs[idx:], groups[idx:])
			}
		}
		collectExit(g, &groups[idx])
		afterExit(idx)
		progress.Report(ctx)
	}
	if !stopped {
		return nil
	}
	return errors.Join(fmt.Errorf("hooks stopped: %w", context.Cause(ctx)), stopErr)
}

func collectExit(g *proc_group.Group, group *GroupOutcome) {
	code, err := g.Wait()
	if err != nil {
		slog.Warn("hook group ended abnormally", "cmd", group.Command, "err", err)
	}
	group.ExitCode = code
}

func stopRunning(procs []*proc_group.Group, groups []GroupOutcome) error {
	errs := make([]error, len(procs))
	var wg sync.WaitGroup
	for i, g := range procs {
		select {
		case <-g.Done():
			continue
		default:
		}
		groups[i].Cancelled = true
		wg.Go(func() {
			if err := g.Stop(context.Background(), StopGrace); err != nil {
				errs[i] = fmt.Errorf("stop hook group `%s`: %w", groups[i].Command, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func reportWhileLogsGrow(ctx context.Context, groups []GroupOutcome) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	sizes := make([]int64, len(groups))
	safe_go.Go("hook:log-growth", "", func() {
		defer close(finished)
		ticker := time.NewTicker(logGrowthPoll)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if logsGrew(groups, sizes) {
					progress.Report(ctx)
				}
			}
		}
	})
	return func() {
		close(done)
		<-finished
	}
}

func logsGrew(groups []GroupOutcome, sizes []int64) bool {
	grew := false
	for i, g := range groups {
		if g.LogPath == "" {
			continue
		}
		info, err := os.Stat(g.LogPath)
		if err != nil {
			slog.Warn("hook log unreadable while watching for progress", "path", g.LogPath, "err", err)
			continue
		}
		if info.Size() > sizes[i] {
			sizes[i] = info.Size()
			grew = true
		}
	}
	return grew
}
