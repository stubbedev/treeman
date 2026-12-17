package prepare

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engine_conn"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

func mainPurgeRepo(t *testing.T, branches ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q", "-b", "main")
	gitRun(t, repo, "config", "user.email", "t@t")
	gitRun(t, repo, "config", "user.name", "t")
	gitRun(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	for _, b := range branches {
		gitRun(t, repo, "branch", b)
	}
	return repo
}

func mainPurgeStore(t *testing.T, repo string) (*store.Store, int64) {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(t.Context(), repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	return st, repoID
}

func TestPurgeMainDatabasesReusesConnectionsAndReportsFailingBranch(t *testing.T) {
	repo := mainPurgeRepo(t, "feature", "release")

	cfg := config.Config{
		Stores: map[string]config.StoreConfig{
			"mysql":    {Engine: "mysql", Name: "app_{slug}"},
			"postgres": {Engine: "postgres", Name: "app_{slug}"},
		},
	}
	cfg.Connections.Mysql = &config.MysqlConn{Host: "127.0.0.1", Port: 3306}
	cfg.Connections.Postgres = &config.PostgresConn{Host: "127.0.0.1", Port: 5432}

	failingSlug := slug.ForMain(repo, "feature").Value
	failingDB := "app_" + failingSlug
	branches := []string{"main", "feature", "release"}
	names := make([]string, 0, len(branches))
	for _, b := range branches {
		names = append(names, "app_"+slug.ForMain(repo, b).Value)
	}
	servers := map[engine.Family]serverConn{
		engine.FamilyMySQL:    newServer(names...),
		engine.FamilyPostgres: newServer(names...),
	}
	var dials atomic.Int64
	fakeConnect := func(_ context.Context, _ *config.Config, fam engine.Family, _ string) (engine_conn.Conn, bool, error) {
		dials.Add(1)
		if fam == engine.FamilyMySQL {
			return failingDropConn{serverConn: servers[fam], fail: failingDB}, true, nil
		}
		return servers[fam], true, nil
	}

	st, repoID := mainPurgeStore(t, repo)

	purged, err := purgeMainDatabasesVia(t.Context(), cfg, repo, repoID, st, fakeConnect, nil)
	if purged != 2 {
		t.Errorf("purged = %d, want 2 (main and release; feature fails)", purged)
	}
	if got := dials.Load(); got != 2 {
		t.Errorf("dials = %d, want 2 (one per engine family across all branches)", got)
	}
	if err == nil {
		t.Fatal("purge with a failing mysql drop on branch feature returned no error")
	}
	for _, want := range []string{"branch feature", failingSlug, "stores.mysql (mysql)", "lock wait timeout"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	for _, ok := range []string{"branch main", "branch release"} {
		if strings.Contains(err.Error(), ok) {
			t.Errorf("error %q blames %s, which tore down cleanly", err, ok)
		}
	}
	if left := servers[engine.FamilyMySQL].remaining(); !slices.Equal(left, []string{failingDB}) {
		t.Errorf("mysql remaining = %v, want only the refused %s", left, failingDB)
	}
	if left := servers[engine.FamilyPostgres].remaining(); len(left) != 0 {
		t.Errorf("postgres remaining = %v, want every branch dropped", left)
	}
}

func TestPurgeMainDatabasesReportsBranchListingFailure(t *testing.T) {
	notARepo := t.TempDir()

	n, err := PurgeMainDatabases(t.Context(), config.Config{}, notARepo, 1, nil, nil)
	if err == nil {
		t.Fatalf("purge outside a git repo purged %d, want the git error", n)
	}
	if !strings.Contains(err.Error(), "list the local branches of "+notARepo) {
		t.Errorf("error %q does not report the failed branch listing of %s", err, notARepo)
	}
}

func TestPurgeMainDatabasesRemovesFileDatabasesUnderRepoRoot(t *testing.T) {
	repo := mainPurgeRepo(t, "feature")
	cfg := config.Config{Stores: map[string]config.StoreConfig{"sqlite": {Engine: "sqlite", Name: "app_{slug}.db"}}}
	branches := []string{"main", "feature"}
	files := make([]string, 0, len(branches))
	for _, b := range branches {
		f := filepath.Join(repo, "app_"+slug.ForMain(repo, b).Value+".db")
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	st, repoID := mainPurgeStore(t, repo)

	purged, err := PurgeMainDatabases(t.Context(), cfg, repo, repoID, st, nil)
	if err != nil {
		t.Fatalf("purge sqlite databases without base_dir: %v", err)
	}
	if purged != 2 {
		t.Errorf("purged = %d, want 2 (main and feature)", purged)
	}
	for _, f := range files {
		if _, err := os.Stat(f); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s survived the purge (stat err %v)", f, err)
		}
	}
}
