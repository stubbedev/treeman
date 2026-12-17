package setup

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/store"
)

func setupStore(t *testing.T) (*store.Store, int64, string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, "/r", "r")
	if err != nil {
		t.Fatal(err)
	}
	wtRoot := t.TempDir()
	wtID, err := st.EnsureWorktree(ctx, repoID, wtRoot, "slug", "feature")
	if err != nil {
		t.Fatal(err)
	}
	return st, wtID, wtRoot
}

func writeFile(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHashChangesWithInputsDefinitionAndCwd(t *testing.T) {
	ctx := context.Background()
	st, _, wtRoot := setupStore(t)
	writeFile(t, wtRoot, "composer.json", `{"a":1}`)
	writeFile(t, wtRoot, "composer.lock", "lock1")
	var step config.SetupStep
	step.Run = []string{"composer install"}
	step.Cwd = "app"
	step.Inputs = []string{"composer.json", "composer.lock"}
	h, err := Hash(ctx, st, wtRoot, step)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 64 {
		t.Fatalf("hash length = %d, want 64 hex chars", len(h))
	}
	same, err := Hash(ctx, st, wtRoot, step)
	if err != nil || same != h {
		t.Fatalf("unchanged hash = %q, %v; want %q", same, err, h)
	}
	writeFile(t, wtRoot, "composer.lock", "lock2")
	changed, err := Hash(ctx, st, wtRoot, step)
	if err != nil || changed == h {
		t.Fatalf("changed input hash = %q, %v; want a different hash", changed, err)
	}
	step.Run = []string{"composer install --no-interaction"}
	edited, err := Hash(ctx, st, wtRoot, step)
	if err != nil || edited == changed {
		t.Fatalf("edited run hash = %q, %v; want a different hash", edited, err)
	}
	step.Run = []string{"composer install"}
	step.Cwd = "other"
	moved, err := Hash(ctx, st, wtRoot, step)
	if err != nil || moved == changed {
		t.Fatalf("edited cwd hash = %q, %v; want a different hash", moved, err)
	}
	step.Cwd = "app"
	step.Container = "php"
	container, err := Hash(ctx, st, wtRoot, step)
	if err != nil || container == changed {
		t.Fatalf("container change hash = %q, %v; want a different hash", container, err)
	}
}

func TestHashFoldsSortedRelativePaths(t *testing.T) {
	ctx := context.Background()
	st, _, wtRoot := setupStore(t)
	writeFile(t, wtRoot, "b.txt", "b")
	writeFile(t, wtRoot, "a/a.txt", "a")
	step := config.SetupStep{Inputs: []string{"a/*.txt", "b.txt"}}
	h1, err := Hash(ctx, st, wtRoot, step)
	if err != nil {
		t.Fatal(err)
	}
	step.Inputs = []string{"b.txt", "a/*.txt"}
	h2, err := Hash(ctx, st, wtRoot, step)
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 {
		t.Fatalf("input glob order changed the hash: %q != %q", h1, h2)
	}
	writeFile(t, wtRoot, "a/a.txt", "different")
	h3, err := Hash(ctx, st, wtRoot, step)
	if err != nil || h3 == h1 {
		t.Fatalf("changing a matched file left the hash %q (%v)", h3, err)
	}
}

func TestDueSkipsUnchangedWithOutputsAndRunsOnEveryChange(t *testing.T) {
	ctx := context.Background()
	st, wtID, wtRoot := setupStore(t)
	writeFile(t, wtRoot, "composer.lock", "v1")
	if err := os.MkdirAll(filepath.Join(wtRoot, "vendor"), 0o755); err != nil {
		t.Fatal(err)
	}
	steps := map[string]config.SetupStep{
		"composer": {
			Action:  config.Action{Run: []string{"composer install"}},
			Inputs:  []string{"composer.lock"},
			Outputs: []string{"vendor"},
		},
	}
	due, hashes, err := Due(ctx, st, wtRoot, wtID, steps)
	if err != nil || !slices.Equal(due, []string{"composer"}) || hashes["composer"] == "" {
		t.Fatalf("first due = %v hashes=%v err=%v", due, hashes, err)
	}
	if err := st.RecordSetupStep(ctx, wtID, "composer", hashes["composer"]); err != nil {
		t.Fatal(err)
	}
	due, _, err = Due(ctx, st, wtRoot, wtID, steps)
	if err != nil || len(due) != 0 {
		t.Fatalf("unchanged due = %v, err=%v; want none", due, err)
	}
	if err := os.RemoveAll(filepath.Join(wtRoot, "vendor")); err != nil {
		t.Fatal(err)
	}
	due, _, err = Due(ctx, st, wtRoot, wtID, steps)
	if err != nil || !slices.Equal(due, []string{"composer"}) {
		t.Fatalf("missing output due = %v, err=%v; want composer", due, err)
	}
	if err := os.MkdirAll(filepath.Join(wtRoot, "vendor"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, wtRoot, "composer.lock", "v2")
	due, _, err = Due(ctx, st, wtRoot, wtID, steps)
	if err != nil || !slices.Equal(due, []string{"composer"}) {
		t.Fatalf("changed input due = %v, err=%v; want composer", due, err)
	}
	// Record the changed input and confirm editing the step's run makes it due.
	_, hashes, _ = Due(ctx, st, wtRoot, wtID, steps)
	if err := st.RecordSetupStep(ctx, wtID, "composer", hashes["composer"]); err != nil {
		t.Fatal(err)
	}
	step := steps["composer"]
	step.Run = []string{"composer install --no-scripts"}
	steps["composer"] = step
	due, _, err = Due(ctx, st, wtRoot, wtID, steps)
	if err != nil || !slices.Equal(due, []string{"composer"}) {
		t.Fatalf("edited run due = %v, err=%v; want composer", due, err)
	}
}

func TestDueAlwaysRunsStepsWithoutInputsAndAllDueIgnoresRecords(t *testing.T) {
	ctx := context.Background()
	st, wtID, wtRoot := setupStore(t)
	steps := map[string]config.SetupStep{
		"assets":   {Action: config.Action{Run: []string{"build"}}},
		"composer": {Action: config.Action{Run: []string{"composer install"}}, Inputs: []string{"composer.lock"}},
	}
	writeFile(t, wtRoot, "composer.lock", "v1")
	_, hashes, err := Due(ctx, st, wtRoot, wtID, steps)
	if err != nil {
		t.Fatal(err)
	}
	for name, hash := range hashes {
		if err := st.RecordSetupStep(ctx, wtID, name, hash); err != nil {
			t.Fatal(err)
		}
	}
	due, _, err := Due(ctx, st, wtRoot, wtID, steps)
	if err != nil || !slices.Equal(due, []string{"assets"}) {
		t.Fatalf("due = %v, err=%v; want only the inputless step", due, err)
	}
	due, hashes, err = AllDue(ctx, st, wtRoot, steps)
	if err != nil || !slices.Equal(due, []string{"assets", "composer"}) || len(hashes) != 2 {
		t.Fatalf("AllDue = %v hashes=%v err=%v; want both steps", due, hashes, err)
	}
}

func TestDueRejectsEscapingOutput(t *testing.T) {
	ctx := context.Background()
	st, wtID, wtRoot := setupStore(t)
	writeFile(t, wtRoot, "composer.lock", "v1")
	steps := map[string]config.SetupStep{
		"composer": {
			Action:  config.Action{Run: []string{"composer install"}},
			Inputs:  []string{"composer.lock"},
			Outputs: []string{"../outside"},
		},
	}
	_, hashes, err := Due(ctx, st, wtRoot, wtID, steps)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSetupStep(ctx, wtID, "composer", hashes["composer"]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Due(ctx, st, wtRoot, wtID, steps); err == nil {
		t.Fatal("an output escaping the worktree must be an error")
	}
}

func TestDueReturnsGitWorktreeRelativePathsForIdenticalHashes(t *testing.T) {
	ctx := context.Background()
	st, _, wtRoot := setupStore(t)
	writeFile(t, wtRoot, "sub/package-lock.json", "same")
	steps := map[string]config.SetupStep{
		"node": {
			Action: config.Action{Run: []string{"npm ci"}},
			Inputs: []string{"**/package-lock.json"},
		},
	}
	_, hashes1, err := Due(ctx, st, wtRoot, 0, steps)
	if err != nil {
		t.Fatal(err)
	}
	// A second worktree path with identical contents hashes identically:
	// relpaths are worktree-relative, not absolute.
	wt2 := t.TempDir()
	writeFile(t, wt2, "sub/package-lock.json", "same")
	_, hashes2, err := Due(ctx, st, wt2, 0, steps)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(hashes1, hashes2) {
		t.Fatalf("equal worktrees hashed differently: %v vs %v", hashes1, hashes2)
	}
}
