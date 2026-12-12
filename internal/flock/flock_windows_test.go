//go:build windows

package flock

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestReleasingWhileAnotherHandleIsOpenKeepsTheFileForThatOpener(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "locks", "pending.lock")
	f, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	release, err := waitOn(ctx, f, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	racer, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := removeAndRelease(p, release); err != nil {
		t.Fatalf("release while another handle is open: %v; want the sharing violation tolerated", err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("lock file while a racing opener holds it: %v; want it kept", err)
	}
	racerRelease, ok, err := Try(racer, p)
	if err != nil || !ok {
		t.Fatalf("racing opener lock = %v, %v; want acquired", ok, err)
	}
	if held, err := Held(p); err != nil || !held {
		t.Fatalf("Held while the racing opener has it = %v, %v; want true", held, err)
	}
	if err := removeAndRelease(p, racerRelease); err != nil {
		t.Fatalf("last release: %v", err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("lock file after the last release: %v; want it removed", err)
	}
}
