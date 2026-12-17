//go:build unix

package setup

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSeedFailedCopyRemovesTempDirectory(t *testing.T) {
	f := newSeedFixture(t)
	donorID, donorRoot := f.addWorktree("donor", true, 10)
	f.record(donorID, "hash1")
	writeSeedTree(t, donorRoot, "vendor/normal.txt", "ok")
	if err := syscall.Mkfifo(filepath.Join(donorRoot, "vendor", "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}

	donor, files, err := seed(f.ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, supportedProbe())
	if err == nil || !strings.Contains(err.Error(), "unsupported file type") {
		t.Fatalf("seed err = %v, want an unsupported file type error", err)
	}
	if donor != "" || files != 0 {
		t.Fatalf("failed seed = (%q, %d), want none", donor, files)
	}
	if _, err := os.Stat(filepath.Join(f.target, "vendor")); !os.IsNotExist(err) {
		t.Fatalf("failed copy left the real output name: %v", err)
	}
	entries, err := os.ReadDir(f.target)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed copy left entries in target: %v", entries)
	}
}
