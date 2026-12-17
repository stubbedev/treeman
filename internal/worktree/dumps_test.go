package worktree

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/slug"
)

const ignoredDumpRel = "database/dumps/seed.sql"

func newIgnoredDumpRepo(t *testing.T, withMainDump bool) (repo, wtPath string) {
	t.Helper()
	repo = filepath.Join(t.TempDir(), "repo")
	gitRunT(t, "", "init", "-q", "-b", "main", repo)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("/database/dumps\n/data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRunT(t, repo, "add", ".gitignore")
	gitRunT(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "init")
	if withMainDump {
		dump := filepath.Join(repo, ignoredDumpRel)
		if err := os.MkdirAll(filepath.Dir(dump), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dump, []byte("CREATE TABLE seeded (id INTEGER);\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wtPath = filepath.Join(t.TempDir(), "feature")
	gitRunT(t, repo, "worktree", "add", "-q", "-b", "feature", wtPath)
	if err := os.MkdirAll(filepath.Join(wtPath, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	return repo, wtPath
}

func ignoredDumpConfig(optional bool) *config.Config {
	return &config.Config{Stores: map[string]config.StoreConfig{"sqlite": {
		Engine: "sqlite",
		Name:   "data/app_{slug}.db",
		Dump:   config.DumpList{{Path: ignoredDumpRel, Optional: optional}},
	}}}
}

func runIgnoredDumpFinalize(t *testing.T, cfg *config.Config, repo, wtPath string) error {
	t.Helper()
	ctx := context.Background()
	st := withTempStore(t)
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, wtPath, "feature", "feature")
	if err != nil {
		t.Fatal(err)
	}
	return RunLocalFinalize(ctx, cfg, repo, wtPath, slug.Slug{Value: "feature", Source: slug.SourceTicket},
		false, st, repoID, wtID, nil, false, nil)
}

func TestRunLocalFinalizeLinksGitignoredDumpFromMainCheckout(t *testing.T) {
	repo, wtPath := newIgnoredDumpRepo(t, true)
	if err := runIgnoredDumpFinalize(t, ignoredDumpConfig(false), repo, wtPath); err != nil {
		t.Fatalf("finalize --local with a gitignored dump only in the main checkout: %v", err)
	}
	target, err := os.Readlink(filepath.Join(wtPath, ignoredDumpRel))
	if err != nil {
		t.Fatalf("dump not linked into the worktree: %v", err)
	}
	if want := filepath.Join(repo, ignoredDumpRel); target != want {
		t.Errorf("dump links to %s, want %s", target, want)
	}
}

func TestRunLocalFinalizeNamesGitignoredDumpMissingFromMainCheckout(t *testing.T) {
	repo, wtPath := newIgnoredDumpRepo(t, false)
	err := runIgnoredDumpFinalize(t, ignoredDumpConfig(false), repo, wtPath)
	if err == nil {
		t.Fatal("want an error for a required gitignored dump absent everywhere")
	}
	if !strings.Contains(err.Error(), "stores.sqlite.dump[0] "+ignoredDumpRel+" is gitignored") {
		t.Errorf("err = %v, want it to name the gitignored dump", err)
	}
}

func TestLinkPathsSkipsMissingOptionalAndTrackedDumps(t *testing.T) {
	repo, wtPath := newIgnoredDumpRepo(t, false)
	if err := os.WriteFile(filepath.Join(wtPath, "tracked.sql"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := ignoredDumpConfig(true)
	app := cfg.Stores["sqlite"]
	app.Dump = append(app.Dump, config.DumpSpec{Path: "tracked.sql"})
	cfg.Stores["sqlite"] = app
	cfg.Files = map[string]config.FileRule{"vendor": {Mode: config.FileLink}}
	got, err := LinkPaths(context.Background(), cfg, repo, wtPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"vendor"}; !slices.Equal(got, want) {
		t.Errorf("LinkPaths = %v, want %v", got, want)
	}
}

func TestLinkPathsAddsNoDumpLinksForTheMainCheckout(t *testing.T) {
	notARepo := t.TempDir()
	cfg := &config.Config{
		Stores: map[string]config.StoreConfig{"mysql": {Engine: "mysql", Dump: config.DumpList{{Path: ignoredDumpRel}}}},
	}
	cfg.Files = map[string]config.FileRule{"vendor": {Mode: config.FileLink}}
	got, err := LinkPaths(context.Background(), cfg, notARepo, notARepo+"/")
	if err != nil {
		t.Fatalf("LinkPaths on the main checkout must not consult git: %v", err)
	}
	if !slices.Equal(got, []string{"vendor"}) {
		t.Fatalf("LinkPaths = %v, want only the configured links", got)
	}
}
