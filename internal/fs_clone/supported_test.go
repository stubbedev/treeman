package fs_clone

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSupportedProbesAndCachesPerDevicePair(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	want := probeClone(srcDir, dstDir)
	if got := Supported(srcDir, dstDir); got != want {
		t.Fatalf("Supported = %v, want %v", got, want)
	}
	otherSrc := t.TempDir()
	otherDst := t.TempDir()
	if got := Supported(otherSrc, otherDst); got != want {
		t.Fatalf("cached Supported for the same device pair = %v, want %v", got, want)
	}
	for _, dir := range []string{srcDir, dstDir, otherSrc, otherDst} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("probe left temp files in %s: %v", dir, entries)
		}
	}
}

func TestSupportedRejectsMissingDirectories(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if Supported(missing, t.TempDir()) {
		t.Fatal("Supported with a missing source directory = true, want false")
	}
	if Supported(t.TempDir(), missing) {
		t.Fatal("Supported with a missing destination directory = true, want false")
	}
}
