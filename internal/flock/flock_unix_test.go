//go:build unix

package flock

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTryRemovableDoesNotTakeAFileThatWasRemoved(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pending.lock")
	f, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	release, current, err := removableIfCurrent(f, p, func() {})
	if err != nil || current || release != nil {
		t.Fatalf("removableIfCurrent on an unlinked file = current %t, err %v; want it refused", current, err)
	}
}
