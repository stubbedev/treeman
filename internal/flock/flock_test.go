package flock

import (
	"context"
	"os"
	"path/filepath"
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
