package flock

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

var ErrBusy = errors.New("lock busy")

const pollInterval = 200 * time.Millisecond

func Open(p string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, fmt.Errorf("create the lock directory of %s: %w", p, err)
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", p, err)
	}
	return f, nil
}

func Try(f *os.File, p string) (release func(), ok bool, err error) {
	err = tryLock(f)
	if err == nil {
		return func() {
			if err := errors.Join(unlock(f), f.Close()); err != nil {
				slog.Warn("could not release a lock", "lock", p, "err", err)
			}
		}, true, nil
	}
	if errors.Is(err, ErrBusy) {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("lock %s: %w", p, err)
}

func TryPath(p string) (release func(), ok bool, err error) {
	f, err := Open(p)
	if err != nil {
		return nil, false, err
	}
	release, ok, err = Try(f, p)
	if !ok {
		_ = f.Close()
	}
	return release, ok, err
}

func Held(p string) (bool, error) {
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open lock %s: %w", p, err)
	}
	release, ok, err := Try(f, p)
	if !ok {
		_ = f.Close()
		return err == nil, err
	}
	release()
	return false, nil
}

func WaitRemovable(ctx context.Context, p string) (func(), error) {
	for {
		f, err := Open(p)
		if err != nil {
			return nil, err
		}
		release, err := waitOn(ctx, f, p, nil)
		if err != nil {
			return nil, err
		}
		removable, current, err := removableIfCurrent(f, p, release)
		if err != nil || current {
			return removable, err
		}
	}
}

func TryRemovable(p string) (release func(), ok bool, err error) {
	for {
		f, err := Open(p)
		if err != nil {
			return nil, false, err
		}
		release, ok, err := Try(f, p)
		if err != nil || !ok {
			_ = f.Close()
			return nil, false, err
		}
		removable, current, err := removableIfCurrent(f, p, release)
		if err != nil || current {
			return removable, current, err
		}
	}
}

func removableIfCurrent(f *os.File, p string, release func()) (func(), bool, error) {
	locked, err := f.Stat()
	if err != nil {
		release()
		return nil, false, fmt.Errorf("stat the locked %s: %w", p, err)
	}
	onDisk, err := os.Stat(p)
	if err == nil && os.SameFile(locked, onDisk) {
		return func() {
			if err := removeAndRelease(p, release); err != nil {
				slog.Warn("released a lock but could not remove its file", "lock", p, "err", err)
			}
		}, true, nil
	}
	release()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, fmt.Errorf("stat lock %s: %w", p, err)
	}
	return nil, false, nil
}

func Wait(ctx context.Context, p string, onWait func()) (func(), error) {
	f, err := Open(p)
	if err != nil {
		return nil, err
	}
	return waitOn(ctx, f, p, onWait)
}

func waitOn(ctx context.Context, f *os.File, p string, onWait func()) (func(), error) {
	waited := false
	for {
		release, ok, err := Try(f, p)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if ok {
			return release, nil
		}
		if !waited && onWait != nil {
			onWait()
		}
		waited = true
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
