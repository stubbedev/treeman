package snapshot

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engineconn"
	"github.com/stubbedev/treeman/internal/db/mysql/ephemeral"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/wtlock"
)

func openIsolatedStore(t *testing.T) (*store.Store, int64) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "treeman.db")
	t.Setenv("TREEMAN_DB_PATH", dbPath)
	ctx := context.Background()
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, "/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	return st, repoID
}

func makeTemplateDir(t *testing.T, name string) string {
	t.Helper()
	root, err := templatesRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ibdata1"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func builtTemplate(t *testing.T, st *store.Store, repoID int64, fingerprint string, lastUsed time.Time) string {
	t.Helper()
	dir := makeTemplateDir(t, fingerprint)
	if err := st.RecordMysqlTemplate(context.Background(), fingerprint, repoID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(context.Background(),
		`UPDATE mysql_templates SET last_used_at = ? WHERE fingerprint = ?`, lastUsed.UnixMilli(), fingerprint); err != nil {
		t.Fatal(err)
	}
	return dir
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func recorded(t *testing.T, st *store.Store, fingerprint string) bool {
	t.Helper()
	fps, err := st.MysqlTemplateFingerprints(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return fps[fingerprint]
}

func ageConfig() *config.Config {
	return &config.Config{Snapshots: config.SnapshotsConfig{MaxAgeDays: 30, CapPerRepo: new(uint32(2))}}
}

func TestATemplateWithoutASnapshotRowIsRemovedByAge(t *testing.T) {
	st, repoID := openIsolatedStore(t)
	now := time.Now()
	dir := builtTemplate(t, st, repoID, "orphanfp", now)
	SweepMysqlTemplatesByAge(context.Background(), ageConfig(), st, now.Add(31*24*time.Hour))
	if exists(t, dir) || recorded(t, st, "orphanfp") {
		t.Fatalf("a template unused for longer than max_age_days must go with its row, though no snapshot row ever named it")
	}
}

func TestPurgeRemovesEveryTemplateOfTheRepoAndUnownedOnes(t *testing.T) {
	ctx := context.Background()
	st, repoID := openIsolatedStore(t)
	owned := builtTemplate(t, st, repoID, "ownedfp", time.Now())
	stray := makeTemplateDir(t, "strayfp")
	if err := st.AdoptMysqlTemplate(ctx, "strayfp"); err != nil {
		t.Fatal(err)
	}
	removed, errs := PurgeRepo(ctx, &config.Config{}, st, repoID)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if removed != 2 || exists(t, owned) || exists(t, stray) {
		t.Fatalf("purge removed %d; want both template datadirs gone", removed)
	}
	if recorded(t, st, "ownedfp") || recorded(t, st, "strayfp") {
		t.Fatalf("purge must delete the template rows too")
	}
}

func TestCapRemovesTheLeastRecentlyUsedTemplate(t *testing.T) {
	st, repoID := openIsolatedStore(t)
	now := time.Now()
	oldest := builtTemplate(t, st, repoID, "fpa", now.Add(-3*time.Hour))
	middle := builtTemplate(t, st, repoID, "fpb", now.Add(-2*time.Hour))
	newest := builtTemplate(t, st, repoID, "fpc", now.Add(-time.Hour))
	EvictExcessMysqlTemplates(context.Background(), ageConfig(), st, repoID)
	if exists(t, oldest) || recorded(t, st, "fpa") {
		t.Fatalf("with cap_per_repo 2 the least recently used of three templates must go")
	}
	if !exists(t, middle) || !exists(t, newest) {
		t.Fatalf("the two most recently used templates must stay")
	}
}

func TestPinnedAndLockedTemplatesSurviveASweep(t *testing.T) {
	ctx := context.Background()
	st, repoID := openIsolatedStore(t)
	now := time.Now()
	pinned := builtTemplate(t, st, repoID, "pinnedfp", now)
	locked := builtTemplate(t, st, repoID, "lockedfp", now)
	defer Pin("pinnedfp")()
	unlock, err := wtlock.Acquire(ctx, wtlock.EphemeralTemplate, locked, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	SweepMysqlTemplatesByAge(ctx, ageConfig(), st, now.Add(31*24*time.Hour))
	if !exists(t, pinned) || !recorded(t, st, "pinnedfp") {
		t.Fatalf("a pinned template must survive the sweep")
	}
	if !exists(t, locked) || !recorded(t, st, "lockedfp") {
		t.Fatalf("a template whose build lock is held must survive the sweep")
	}
}

func TestPurgeKeepsPinnedAndLockedTemplatesAndReportsThem(t *testing.T) {
	ctx := context.Background()
	st, repoID := openIsolatedStore(t)
	now := time.Now()
	pinned := builtTemplate(t, st, repoID, "pinnedfp", now)
	locked := builtTemplate(t, st, repoID, "lockedfp", now)
	free := builtTemplate(t, st, repoID, "freefp", now)
	defer Pin("pinnedfp")()
	unlock, err := wtlock.Acquire(ctx, wtlock.EphemeralTemplate, locked, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	removed, errs := PurgeRepo(ctx, &config.Config{}, st, repoID)

	if removed != 1 || exists(t, free) || recorded(t, st, "freefp") {
		t.Fatalf("purge removed %d; want only the template no one uses", removed)
	}
	if !exists(t, pinned) || !recorded(t, st, "pinnedfp") {
		t.Fatal("purge removed a pinned template out from under its copy")
	}
	if !exists(t, locked) || !recorded(t, st, "lockedfp") {
		t.Fatal("purge removed a template whose build lock is held")
	}
	inUse := 0
	for _, err := range errs {
		if errors.Is(err, errTemplateInUse) {
			inUse++
		}
	}
	if inUse != 2 || len(errs) != 2 {
		t.Fatalf("purge errors = %v; want exactly the two kept templates reported as in use", errs)
	}
}

func TestASweepThatLockedBeforeTheBuilderPinnedKeepsTheTemplate(t *testing.T) {
	ctx := context.Background()
	st, repoID := openIsolatedStore(t)
	dir := builtTemplate(t, st, repoID, "racefp", time.Now())

	release, ok, err := tryLockTemplate("racefp")
	if err != nil || !ok {
		t.Fatalf("the sweep could not lock the template: ok=%v err=%v", ok, err)
	}
	unpin := Pin("racefp")
	defer unpin()
	builderLocked := make(chan func())
	go func() {
		unlock, err := wtlock.Acquire(ctx, wtlock.EphemeralTemplate, dir, nil)
		if err != nil {
			t.Error(err)
			close(builderLocked)
			return
		}
		builderLocked <- unlock
	}()

	removed, err := collectLockedMysqlTemplate(ctx, st, "racefp")
	release()
	if err != nil {
		t.Fatal(err)
	}
	if removed {
		t.Fatal("the sweep removed a template the builder pinned while the sweep held its lock")
	}
	unlock, ok := <-builderLocked
	if !ok {
		t.Fatal("the builder never got the template lock")
	}
	defer unlock()
	if !exists(t, dir) || !recorded(t, st, "racefp") {
		t.Fatal("the builder found its pinned ancestor gone after the sweep released the lock")
	}
}

func TestBootSweepReconcilesTemplateDatadirs(t *testing.T) {
	ctx := context.Background()
	st, repoID := openIsolatedStore(t)
	abandonedDir, err := TemplateBuildDir("buildfp", "deadbeef")
	if err != nil {
		t.Fatal(err)
	}
	abandoned := makeTemplateDir(t, filepath.Base(abandonedDir))
	unknown := makeTemplateDir(t, "unknownfp")
	if err := st.TouchMysqlTemplate(ctx, "danglingfp", repoID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx,
		`INSERT INTO pending_creates(kind, engine, connection, name, created_at) VALUES (?, ?, ?, ?, ?)`,
		store.PendingTemplateDatadir, "mysql", "", "buildfp", time.Now().Add(-2*store.PendingCreateLease).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	audit, err := SweepTemplateDatadirOrphans(ctx, st, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if exists(t, abandoned) {
		t.Errorf("the abandoned build directory must be removed; audit %+v", audit)
	}
	if !exists(t, unknown) || !recorded(t, st, "unknownfp") {
		t.Errorf("an unrecorded template datadir must be adopted, not deleted; audit %+v", audit)
	}
	if recorded(t, st, "danglingfp") {
		t.Errorf("a row without a datadir must be deleted; audit %+v", audit)
	}
	pending, err := st.ListPendingCreates(ctx, store.PendingTemplateDatadir)
	if err != nil || len(pending) != 0 {
		t.Errorf("the stale build record must be cleared, got %+v, %v", pending, err)
	}
	again, err := FindTemplateDatadirOrphans(ctx, st, time.Now())
	if err != nil || !again.Empty() {
		t.Errorf("a second audit must find nothing, got %+v, %v", again, err)
	}
}

func TestBootSweepKeepsABuildRecordWhoseLockIsTakenAfterTheAudit(t *testing.T) {
	ctx := context.Background()
	st, _ := openIsolatedStore(t)
	p := store.PendingCreate{Kind: store.PendingTemplateDatadir, Engine: "mysql", Name: "retakenfp"}
	if _, err := st.DB.ExecContext(ctx,
		`INSERT INTO pending_creates(kind, engine, connection, name, created_at) VALUES (?, ?, ?, ?, ?)`,
		p.Kind, p.Engine, p.Connection, p.Name, time.Now().Add(-2*store.PendingCreateLease).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	audit, err := FindTemplateDatadirOrphans(ctx, st, time.Now())
	if err != nil || len(audit.StalePending) != 1 {
		t.Fatalf("audit = %+v, %v; want the idle build record stale", audit, err)
	}
	end, err := st.BeginPendingCreate(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := FixTemplateDatadirOrphans(ctx, st, audit); err != nil {
		t.Fatal(err)
	}
	pending, err := st.ListPendingCreates(ctx, store.PendingTemplateDatadir)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending builds = %+v, %v; want the record of the build that took the lock kept", pending, err)
	}
	end()
	if err := FixTemplateDatadirOrphans(ctx, st, audit); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.ListPendingCreates(ctx, store.PendingTemplateDatadir); err != nil || len(pending) != 0 {
		t.Fatalf("pending builds after the lock was released = %+v, %v; want none", pending, err)
	}
}

func TestBootSweepLeavesABuildInProgress(t *testing.T) {
	ctx := context.Background()
	st, _ := openIsolatedStore(t)
	buildDir, err := TemplateBuildDir("livefp", "cafebabe")
	if err != nil {
		t.Fatal(err)
	}
	building := makeTemplateDir(t, filepath.Base(buildDir))
	target, err := ephemeral.TemplateDir("livefp")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := wtlock.Acquire(ctx, wtlock.EphemeralTemplate, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := SweepTemplateDatadirOrphans(ctx, st, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !exists(t, building) {
		t.Fatalf("a build directory whose build lock is held must survive the boot sweep")
	}
}

func TestEvictingASnapshotRemovesItsTemplateDatadirAndRow(t *testing.T) {
	ctx := context.Background()
	st, repoID := openIsolatedStore(t)
	fp := fingerprintForTest(3)
	dir := builtTemplate(t, st, repoID, fp, time.Now())
	if err := st.RecordSnapshot(ctx, store.SnapshotRecord{
		Fingerprint: fp, RepoID: repoID, Engine: "mysql", TemplateName: "_tm_d", SourceDB: "s",
	}); err != nil {
		t.Fatal(err)
	}
	fake := func(context.Context, *config.Config, engine.Family, string) (engineconn.Conn, bool, error) {
		return countingDropConn{mu: &sync.Mutex{}, dropped: &[]string{}}, true, nil
	}
	evictCandidates(ctx, newDropPool(&config.Config{}, st, fake), st, []store.SnapshotEvictionCandidate{
		{Fingerprint: fp, Engine: "mysql", TemplateName: "_tm_d", SourceDB: "s"},
	}, repoID, store.EvtSnapshotsEvictCap, "test", testEvictMsg)
	if exists(t, dir) || recorded(t, st, fp) {
		t.Fatalf("evicting a mysql snapshot must remove its template datadir and its mysql_templates row")
	}
}
