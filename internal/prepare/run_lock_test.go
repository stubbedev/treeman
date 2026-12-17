package prepare

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

type lockFixture struct {
	st             *store.Store
	wt             string
	sl             slug.Slug
	repoID, wtID   int64
	cfg            *config.Config
	migrateWitness string
}

func newLockFixture(t *testing.T) lockFixture {
	t.Helper()
	ctx := context.Background()
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "treeman.db"))
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	wt := t.TempDir()
	repoID, err := st.EnsureRepo(ctx, wt, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, wt, "wtslug", "develop")
	if err != nil {
		t.Fatal(err)
	}
	dbFile := filepath.Join(wt, "data", "ok_wtslug.db")
	if err := os.MkdirAll(filepath.Dir(dbFile), 0o755); err != nil {
		t.Fatal(err)
	}
	migrated := filepath.Join(wt, "migrated")
	return lockFixture{
		st: st, wt: wt, repoID: repoID, wtID: wtID,
		sl: slug.Slug{Value: "wtslug", Source: slug.SourceTicket},
		cfg: &config.Config{Stores: map[string]config.StoreConfig{
			"sqlite": {Engine: "sqlite", Name: "data/ok_{slug}.db", Migrate: &config.Step{Run: "touch " + dbFile + " " + migrated}},
		}},
		migrateWitness: migrated,
	}
}

// waitsForPrepareLock runs op while another process holds the
// worktree's prepare lock, asserts it neither returns nor migrates until
// the lock is released, and returns op's error once it is.
func waitsForPrepareLock(t *testing.T, f lockFixture, op func() error) error {
	t.Helper()
	release, err := worktree_lock.Acquire(context.Background(), worktree_lock.Prepare, f.wt, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- op() }()
	select {
	case err := <-done:
		release()
		t.Fatalf("ran while another prepare held the worktree: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if _, serr := os.Stat(f.migrateWitness); serr == nil {
		release()
		t.Fatal("migrate ran while another prepare held the worktree")
	}
	release()
	return <-done
}

// TestRunWaitsForConcurrentPrepare: a prepare of a worktree that another
// process is already preparing (the daemon, `finalize --local`, the MCP
// server) must queue behind it instead of rebuilding the same databases
// under its feet (#123).
func TestRunWaitsForConcurrentPrepare(t *testing.T) {
	f := newLockFixture(t)
	err := waitsForPrepareLock(t, f, func() error {
		_, err := Run(context.Background(), f.cfg, f.wt, f.sl, f.st, f.repoID, f.wtID, nil)
		return err
	})
	if err != nil {
		t.Fatalf("prepare after the lock was released: %v", err)
	}
	if _, serr := os.Stat(f.migrateWitness); serr != nil {
		t.Fatalf("migrate did not run once the lock was free: %v", serr)
	}
}

// TestResetWaitsForConcurrentPrepare: a db reset — from the daemon task,
// the MCP server or anywhere else — must not drop branch databases a
// prepare in another process is capturing or restoring (#241).
func TestResetWaitsForConcurrentPrepare(t *testing.T) {
	f := newLockFixture(t)
	err := waitsForPrepareLock(t, f, func() error {
		return ResetBranchScoped(context.Background(), f.cfg, f.wt, f.sl, f.repoID, f.wtID, f.st, "")
	})
	if err != nil {
		t.Fatalf("reset after the lock was released: %v", err)
	}
}

// TestResetAndReseedWaitsForConcurrentPrepare: reset and re-seed run as
// one unit behind any other prepare of the worktree (#241), and report
// only the databases the reset touched.
func TestResetAndReseedWaitsForConcurrentPrepare(t *testing.T) {
	f := newLockFixture(t)
	var outs []Outcome
	err := waitsForPrepareLock(t, f, func() error {
		var err error
		outs, err = ResetAndReseed(context.Background(), f.cfg, f.wt, f.sl, f.st, f.repoID, f.wtID, nil, "", RunOptions{})
		return err
	})
	if err != nil {
		t.Fatalf("reset and re-seed after the lock was released: %v", err)
	}
	if _, serr := os.Stat(f.migrateWitness); serr != nil {
		t.Fatalf("re-seed did not prepare once the lock was free: %v", serr)
	}
	if len(outs) != 0 {
		t.Fatalf("outcomes %+v, want none: the only database is not branch_scoped, so the reset did not touch it", outs)
	}
}

// TestSaveWaitsForConcurrentPrepare: a db save must not capture a
// branch namespace while a prepare in another process — a branch
// switch restoring it — holds the worktree (#245).
func TestSaveWaitsForConcurrentPrepare(t *testing.T) {
	f := newLockFixture(t)
	err := waitsForPrepareLock(t, f, func() error {
		_, err := SaveBranchScoped(context.Background(), f.cfg, f.wt, f.sl, f.repoID, f.wtID, f.st, "")
		return err
	})
	if err != nil {
		t.Fatalf("save after the lock was released: %v", err)
	}
}
