package prepare

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/db/mysql/ephemeral"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

func isolateTemplateRoot(t *testing.T) {
	t.Helper()
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "treeman.db"))
}

func makeAncestorDir(t *testing.T, fingerprint string) string {
	t.Helper()
	dir, err := ephemeral.TemplateDir(fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPinTemplateDatadirHoldsThePinUntilReleased(t *testing.T) {
	isolateTemplateRoot(t)
	want := makeAncestorDir(t, "ancfp")
	dir, unpin, err := pinTemplateDatadir(t.Context(), "ancfp")
	if err != nil {
		t.Fatal(err)
	}
	if dir != want {
		t.Fatalf("dir = %q, want %q", dir, want)
	}
	if !snapshot.IsPinned("ancfp") {
		t.Fatal("the ancestor is not pinned while its copy may still run")
	}
	unpin()
	if snapshot.IsPinned("ancfp") {
		t.Fatal("the ancestor stayed pinned after the build released it")
	}
}

func TestPinTemplateDatadirBuildsColdWhenTheAncestorIsGone(t *testing.T) {
	isolateTemplateRoot(t)
	dir, unpin, err := pinTemplateDatadir(t.Context(), "gonefp")
	if err != nil {
		t.Fatal(err)
	}
	defer unpin()
	if dir != "" {
		t.Fatalf("dir = %q, want a cold build", dir)
	}
	if snapshot.IsPinned("gonefp") {
		t.Fatal("a missing ancestor stayed pinned")
	}
}

func TestPinTemplateDatadirWaitsOutASweepAlreadyRemovingTheAncestor(t *testing.T) {
	isolateTemplateRoot(t)
	ancestor := makeAncestorDir(t, "sweptfp")
	unlock, err := worktree_lock.Acquire(t.Context(), worktree_lock.EphemeralTemplate, ancestor, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = os.RemoveAll(ancestor)
		unlock()
	}()
	dir, unpin, err := pinTemplateDatadir(t.Context(), "sweptfp")
	if err != nil {
		t.Fatalf("a swept ancestor failed the build instead of falling back to cold: %v", err)
	}
	defer unpin()
	if dir != "" {
		t.Fatalf("dir = %q; the sweep removed the ancestor, so the build must go cold", dir)
	}
}
