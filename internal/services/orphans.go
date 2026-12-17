package services

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/stubbedev/treeman/internal/proc_group"
)

const orphanKillWait = 5 * time.Second

// SweepOrphans cleans up the process groups left behind by a daemon
// crash. Under logRoot every `<service>.pid` names a process group and
// its start time; a still-living group whose start time matches gets
// SIGTERM, then SIGKILL after the grace period, and the pidfile is
// removed.
func SweepOrphans(logRoot string) error {
	if logRoot == "" {
		return errors.New("services: empty log root for the orphan sweep")
	}
	if _, err := os.Stat(logRoot); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read service log root %s: %w", logRoot, err)
	}
	return sweepOrphans(context.Background(), logRoot, orphanGrace)
}

func sweepOrphans(ctx context.Context, logRoot string, grace time.Duration) error {
	var files []string
	err := filepath.WalkDir(logRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".pid") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("walk service log root %s for pidfiles: %w", logRoot, err)
	}
	var errs []error
	for _, path := range files {
		if err := sweepPidfile(ctx, path, grace); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func sweepPidfile(ctx context.Context, path string, grace time.Duration) error {
	pgid, wantStart, err := readPidfile(path)
	if err != nil {
		removeErr := removePidfile(path)
		return errors.Join(err, removeErr)
	}
	start, err := proc_group.StartTime(pgid)
	if err == nil && start == wantStart {
		err = killOrphanedGroup(ctx, pgid, wantStart, grace)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ESRCH) {
		return errors.Join(fmt.Errorf("probe process group %d from %s: %w", pgid, path, err), removePidfile(path))
	}
	return errors.Join(err, removePidfile(path))
}

func killOrphanedGroup(ctx context.Context, pgid int, startTime uint64, grace time.Duration) error {
	if err := signalGroup(pgid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("signal orphaned process group %d: %w", pgid, err)
	}
	graceCtx, cancel := context.WithTimeout(ctx, grace)
	gone, err := waitGone(graceCtx, pgid, startTime)
	cancel()
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return err
	}
	if gone {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := signalGroup(pgid, syscall.SIGKILL); err != nil {
		return fmt.Errorf("kill orphaned process group %d: %w", pgid, err)
	}
	killCtx, cancelKill := context.WithTimeout(ctx, orphanKillWait)
	defer cancelKill()
	gone, err = waitGone(killCtx, pgid, startTime)
	if err != nil {
		return fmt.Errorf("wait for orphaned process group %d to die: %w", pgid, err)
	}
	if !gone {
		return fmt.Errorf("orphaned process group %d survived SIGKILL", pgid)
	}
	return nil
}

func signalGroup(pgid int, sig syscall.Signal) error {
	err := proc_group.Signal(pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func waitGone(ctx context.Context, pgid int, startTime uint64) (bool, error) {
	ticker := time.NewTicker(orphanPoll)
	defer ticker.Stop()
	for {
		start, err := proc_group.StartTime(pgid)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				return true, nil
			}
			return false, err
		}
		if start != startTime {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-ticker.C:
		}
	}
}

func removePidfile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove pidfile %s: %w", path, err)
	}
	return nil
}
