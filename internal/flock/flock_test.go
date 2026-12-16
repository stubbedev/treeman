package flock

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestARemovableLockIsHeldUntilReleasedAndLeavesNoFile(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "locks", "pending.lock")
	release, err := WaitRemovable(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if held, err := Held(p); err != nil || !held {
		t.Fatalf("Held while locked = %v, %v; want true", held, err)
	}
	second := make(chan func(), 1)
	go func() {
		r, err := WaitRemovable(ctx, p)
		if err != nil {
			t.Error(err)
			close(second)
			return
		}
		second <- r
	}()
	select {
	case <-second:
		t.Fatal("a second holder acquired the lock while the first held it")
	case <-time.After(3 * pollInterval):
	}
	release()
	r, ok := <-second
	if !ok {
		t.Fatal("the second holder failed to acquire the released lock")
	}
	if held, err := Held(p); err != nil || !held {
		t.Fatalf("Held while the second holder has it = %v, %v; want true", held, err)
	}
	r()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("lock file after the last release: %v; want it removed", err)
	}
	if held, err := Held(p); err != nil || held {
		t.Fatalf("Held after release = %v, %v; want false", held, err)
	}
}

func TestReleaseLogsUnlockAndCloseFailuresWithTheLockPath(t *testing.T) {
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	p := filepath.Join(t.TempDir(), "held.lock")
	f, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	release, ok, err := Try(f, p)
	if err != nil || !ok {
		t.Fatalf("Try = %v, %v; want the lock", ok, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	release()

	out := logged.String()
	if !strings.Contains(out, "could not release a lock") || !strings.Contains(out, p) {
		t.Fatalf("release of an already closed lock logged %q; want a warning naming %s", out, p)
	}
	if !strings.Contains(out, os.ErrClosed.Error()) {
		t.Errorf("release logged %q; want the close error %q", out, os.ErrClosed)
	}
}

func TestTryRemovableSkipsAHeldLockAndRemovesItsFileOnRelease(t *testing.T) {
	p := filepath.Join(t.TempDir(), "locks", "pending.lock")
	held, err := WaitRemovable(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if release, ok, err := TryRemovable(p); err != nil || ok {
		if ok {
			release()
		}
		t.Fatalf("TryRemovable on a held lock = ok %t, err %v; want busy", ok, err)
	}
	held()
	release, ok, err := TryRemovable(p)
	if err != nil || !ok {
		t.Fatalf("TryRemovable on a free lock = ok %t, err %v; want it taken", ok, err)
	}
	if busy, err := Held(p); err != nil || !busy {
		t.Fatalf("Held while TryRemovable holds it = %v, %v; want true", busy, err)
	}
	release()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("lock file after release: %v; want it removed", err)
	}
}
