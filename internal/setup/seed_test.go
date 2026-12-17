package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/run_id"
	"github.com/stubbedev/treeman/internal/store"
)

type seedFixture struct {
	t        *testing.T
	ctx      context.Context
	st       *store.Store
	repoID   int64
	target   string
	targetID int64
	step     config.SetupStep
}

func newSeedFixture(t *testing.T) seedFixture {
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
	target := t.TempDir()
	targetID, err := st.EnsureWorktree(ctx, repoID, target, "target", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeSetUp(ctx, targetID); err != nil {
		t.Fatal(err)
	}
	step := config.SetupStep{
		Run:     []string{"composer install"},
		Inputs:  []string{"composer.lock"},
		Outputs: []string{"vendor"},
	}
	return seedFixture{t: t, ctx: ctx, st: st, repoID: repoID, target: target, targetID: targetID, step: step}
}

func (f seedFixture) addWorktree(slug string, setUp bool, visited int64) (int64, string) {
	f.t.Helper()
	root := f.t.TempDir()
	id, err := f.st.EnsureWorktree(f.ctx, f.repoID, root, slug, slug)
	if err != nil {
		f.t.Fatal(err)
	}
	if setUp {
		if err := f.st.MarkWorktreeSetUp(f.ctx, id); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, err := f.st.DB.ExecContext(f.ctx,
		"UPDATE worktrees SET last_visited_at = ? WHERE id = ?", visited, id); err != nil {
		f.t.Fatal(err)
	}
	return id, root
}

func (f seedFixture) addMain(visited int64) (int64, string) {
	f.t.Helper()
	root := f.t.TempDir()
	id, err := f.st.EnsureMainWorktree(f.ctx, f.repoID, root, "main", "main")
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.st.DB.ExecContext(f.ctx,
		"UPDATE worktrees SET last_visited_at = ? WHERE id = ?", visited, id); err != nil {
		f.t.Fatal(err)
	}
	return id, root
}

func (f seedFixture) record(id int64, hash string) {
	f.t.Helper()
	if err := f.st.RecordSetupStep(f.ctx, id, "composer", hash); err != nil {
		f.t.Fatal(err)
	}
}

func writeSeedTree(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func supportedProbe() func(string, string) bool {
	return func(string, string) bool { return true }
}

func seedEvents(t *testing.T, st *store.Store, wtID int64) []map[string]any {
	t.Helper()
	evs, err := st.QueryEvents(context.Background(), store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtSetupSeed},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]map[string]any, 0, len(evs))
	for _, ev := range evs {
		var payload map[string]any
		if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
			t.Fatal(err)
		}
		payload["_level"] = ev.Level
		if ev.DurationMs.Valid {
			payload["_duration_ms"] = ev.DurationMs.Int64
		}
		out = append(out, payload)
	}
	return out
}

func TestSeedCopiesExactDonorOutputsAndEmitsEvent(t *testing.T) {
	f := newSeedFixture(t)
	donorID, donorRoot := f.addWorktree("donor", true, 10)
	f.record(donorID, "hash1")
	writeSeedTree(t, donorRoot, "vendor/a.txt", "alpha")
	writeSeedTree(t, donorRoot, "vendor/sub/b.txt", "beta")

	ctx := run_id.With(f.ctx, "seedrun1")
	donor, files, err := seed(ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, supportedProbe())
	if err != nil {
		t.Fatal(err)
	}
	if donor != donorRoot {
		t.Fatalf("donor = %q, want %q", donor, donorRoot)
	}
	if files != 2 {
		t.Fatalf("files = %d, want 2", files)
	}
	for rel, want := range map[string]string{"vendor/a.txt": "alpha", "vendor/sub/b.txt": "beta"} {
		got, err := os.ReadFile(filepath.Join(f.target, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", rel, got, want)
		}
	}
	entries, err := os.ReadDir(f.target)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "vendor" {
			t.Fatalf("unexpected leftover entry %q in target", e.Name())
		}
	}

	events := seedEvents(t, f.st, f.targetID)
	if len(events) != 1 {
		t.Fatalf("setup:seed events = %d, want 1", len(events))
	}
	ev := events[0]
	if ev["step"] != "composer" || ev["donor"] != donorRoot || ev["exact"] != true {
		t.Fatalf("setup:seed payload = %v, want step=composer donor=%s exact=true", ev, donorRoot)
	}
	if ev["files"] != float64(2) {
		t.Fatalf("setup:seed files = %v, want 2", ev["files"])
	}
	if _, ok := ev["duration_ms"]; !ok {
		t.Fatalf("setup:seed payload = %v, want duration_ms", ev)
	}
	if ev["_level"] != store.LevelInfo {
		t.Fatalf("setup:seed level = %v, want info", ev["_level"])
	}
}

func TestSeedOutputsAlreadyPresentSkipsSeed(t *testing.T) {
	f := newSeedFixture(t)
	donorID, donorRoot := f.addWorktree("donor", true, 10)
	f.record(donorID, "hash1")
	writeSeedTree(t, donorRoot, "vendor/new.txt", "donor")
	writeSeedTree(t, f.target, "vendor/existing.txt", "target")

	donor, files, err := seed(f.ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, supportedProbe())
	if err != nil {
		t.Fatal(err)
	}
	if donor != "" || files != 0 {
		t.Fatalf("seed = (%q, %d), want no seed", donor, files)
	}
	body, err := os.ReadFile(filepath.Join(f.target, "vendor", "existing.txt"))
	if err != nil || string(body) != "target" {
		t.Fatalf("existing output = %q, %v; want untouched", body, err)
	}
	if _, err := os.Stat(filepath.Join(f.target, "vendor", "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("seeding overwrote an existing output: %v", err)
	}
	if got := seedEvents(t, f.st, f.targetID); len(got) != 0 {
		t.Fatalf("setup:seed events = %v, want none", got)
	}
}

func TestSeedNoDonorWithOutputsSkipsSeed(t *testing.T) {
	f := newSeedFixture(t)
	donorID, _ := f.addWorktree("donor", true, 10)
	f.record(donorID, "hash1")

	donor, files, err := seed(f.ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, supportedProbe())
	if err != nil {
		t.Fatal(err)
	}
	if donor != "" || files != 0 {
		t.Fatalf("seed = (%q, %d), want no seed", donor, files)
	}
	if _, err := os.Stat(filepath.Join(f.target, "vendor")); !os.IsNotExist(err) {
		t.Fatalf("no donor should leave no output: %v", err)
	}
	if got := seedEvents(t, f.st, f.targetID); len(got) != 0 {
		t.Fatalf("setup:seed events = %v, want none", got)
	}
}

func TestSeedDonorPreferenceOrder(t *testing.T) {
	t.Run("exact hash wins over main and more recent", func(t *testing.T) {
		f := newSeedFixture(t)
		exactID, exactRoot := f.addWorktree("exact", true, 10)
		f.record(exactID, "hash1")
		writeSeedTree(t, exactRoot, "vendor/a.txt", "exact")
		mainID, mainRoot := f.addMain(100)
		f.record(mainID, "other")
		writeSeedTree(t, mainRoot, "vendor/a.txt", "main")
		recentID, recentRoot := f.addWorktree("recent", true, 200)
		f.record(recentID, "other")
		writeSeedTree(t, recentRoot, "vendor/a.txt", "recent")

		donor, _, err := seed(f.ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, supportedProbe())
		if err != nil {
			t.Fatal(err)
		}
		if donor != exactRoot {
			t.Fatalf("donor = %q, want exact-hash donor %q", donor, exactRoot)
		}
		events := seedEvents(t, f.st, f.targetID)
		if len(events) != 1 || events[0]["exact"] != true {
			t.Fatalf("setup:seed events = %v, want one exact seed", events)
		}
	})

	t.Run("main wins over more recently visited when no exact match", func(t *testing.T) {
		f := newSeedFixture(t)
		exactID, exactRoot := f.addWorktree("exact", true, 10)
		f.record(exactID, "different")
		writeSeedTree(t, exactRoot, "vendor/a.txt", "exact-different")
		mainID, mainRoot := f.addMain(50)
		f.record(mainID, "other")
		writeSeedTree(t, mainRoot, "vendor/a.txt", "main")
		recentID, recentRoot := f.addWorktree("recent", true, 300)
		f.record(recentID, "other")
		writeSeedTree(t, recentRoot, "vendor/a.txt", "recent")

		donor, _, err := seed(f.ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, supportedProbe())
		if err != nil {
			t.Fatal(err)
		}
		if donor != mainRoot {
			t.Fatalf("donor = %q, want main worktree %q", donor, mainRoot)
		}
		events := seedEvents(t, f.st, f.targetID)
		if len(events) != 1 || events[0]["exact"] != false {
			t.Fatalf("setup:seed events = %v, want one non-exact seed", events)
		}
	})

	t.Run("main without outputs falls through to most recently visited", func(t *testing.T) {
		f := newSeedFixture(t)
		mainID, _ := f.addMain(900)
		f.record(mainID, "other")
		recentID, recentRoot := f.addWorktree("recent", true, 300)
		f.record(recentID, "other")
		writeSeedTree(t, recentRoot, "vendor/a.txt", "recent")
		olderID, olderRoot := f.addWorktree("older", true, 100)
		f.record(olderID, "other")
		writeSeedTree(t, olderRoot, "vendor/a.txt", "older")

		donor, _, err := seed(f.ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, supportedProbe())
		if err != nil {
			t.Fatal(err)
		}
		if donor != recentRoot {
			t.Fatalf("donor = %q, want most recently visited with outputs %q", donor, recentRoot)
		}
	})

	t.Run("busy donor is skipped", func(t *testing.T) {
		f := newSeedFixture(t)
		exactID, exactRoot := f.addWorktree("exact", true, 10)
		f.record(exactID, "hash1")
		writeSeedTree(t, exactRoot, "vendor/a.txt", "exact")
		otherID, otherRoot := f.addWorktree("other", true, 20)
		f.record(otherID, "other")
		writeSeedTree(t, otherRoot, "vendor/a.txt", "other")
		busy := func(path string) bool { return path == exactRoot }

		donor, _, err := seed(f.ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", busy, supportedProbe())
		if err != nil {
			t.Fatal(err)
		}
		if donor != otherRoot {
			t.Fatalf("donor = %q, want busy donor skipped and %q chosen", donor, otherRoot)
		}
	})

	t.Run("dormant and deleted worktrees are not donors", func(t *testing.T) {
		f := newSeedFixture(t)
		dormantID, dormantRoot := f.addWorktree("dormant", false, 900)
		f.record(dormantID, "hash1")
		writeSeedTree(t, dormantRoot, "vendor/a.txt", "dormant")
		deletedID, deletedRoot := f.addWorktree("deleted", true, 800)
		f.record(deletedID, "hash1")
		writeSeedTree(t, deletedRoot, "vendor/a.txt", "deleted")
		if err := f.st.MarkWorktreeDeleted(f.ctx, deletedID); err != nil {
			t.Fatal(err)
		}

		donor, files, err := seed(f.ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, supportedProbe())
		if err != nil {
			t.Fatal(err)
		}
		if donor != "" || files != 0 {
			t.Fatalf("seed = (%q, %d), want no donor", donor, files)
		}
	})
}

func TestSeedOnFilesystemWithoutReflinkSkipsSeed(t *testing.T) {
	f := newSeedFixture(t)
	donorID, donorRoot := f.addWorktree("donor", true, 10)
	f.record(donorID, "hash1")
	writeSeedTree(t, donorRoot, "vendor/a.txt", "alpha")

	donor, files, err := seed(f.ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, func(string, string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if donor != "" || files != 0 {
		t.Fatalf("seed = (%q, %d), want no seed without reflink", donor, files)
	}
	if _, err := os.Stat(filepath.Join(f.target, "vendor")); !os.IsNotExist(err) {
		t.Fatalf("unsupported reflink left an output: %v", err)
	}
	if got := seedEvents(t, f.st, f.targetID); len(got) != 0 {
		t.Fatalf("setup:seed events = %v, want none", got)
	}
}

func TestSeedCancelledCopyLeavesNoOutputOrTemp(t *testing.T) {
	f := newSeedFixture(t)
	donorID, donorRoot := f.addWorktree("donor", true, 10)
	f.record(donorID, "hash1")
	for i := range 2000 {
		writeSeedTree(t, donorRoot, fmt.Sprintf("vendor/d%d/f%d.txt", i%20, i), "payload")
	}

	ctx, cancel := context.WithCancel(run_id.With(f.ctx, "cancelrun"))
	defer cancel()
	tmp := filepath.Join(f.target, "vendor.tmp-cancelrun")
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(50 * time.Microsecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if _, err := os.Stat(tmp); err == nil {
					cancel()
					return
				}
			}
		}
	}()
	probe := func(string, string) bool { return true }

	donor, files, err := seed(ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, probe)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("seed err = %v, want context.Canceled", err)
	}
	if donor != "" || files != 0 {
		t.Fatalf("cancelled seed = (%q, %d), want none", donor, files)
	}
	if _, err := os.Stat(filepath.Join(f.target, "vendor")); !os.IsNotExist(err) {
		t.Fatalf("cancelled copy left the real output name: %v", err)
	}
	entries, err := os.ReadDir(f.target)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("cancelled copy left entries in target: %v", entries)
	}
}

func TestSeedCopiesSymlinksAsSymlinks(t *testing.T) {
	f := newSeedFixture(t)
	donorID, donorRoot := f.addWorktree("donor", true, 10)
	f.record(donorID, "hash1")
	writeSeedTree(t, donorRoot, "vendor/bin/tool", "#!/bin/sh\n")
	absTarget := filepath.Join(donorRoot, "vendor", "bin", "tool")
	if err := os.Symlink("bin/tool", filepath.Join(donorRoot, "vendor", "relative-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(absTarget, filepath.Join(donorRoot, "vendor", "absolute-link")); err != nil {
		t.Fatal(err)
	}

	_, files, err := seed(f.ctx, f.st, f.repoID, f.target, "composer", f.step, "hash1", nil, supportedProbe())
	if err != nil {
		t.Fatal(err)
	}
	if files != 3 {
		t.Fatalf("files = %d, want 3 (one regular file and two symlinks)", files)
	}
	for link, want := range map[string]string{
		"relative-link": "bin/tool",
		"absolute-link": absTarget,
	} {
		path := filepath.Join(f.target, "vendor", link)
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s mode = %v, want a symlink", link, info.Mode())
		}
		got, err := os.Readlink(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s target = %q, want %q", link, got, want)
		}
	}
}
