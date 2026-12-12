//go:build e2e

package postgres_e2e

import (
	"database/sql"
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/treeman/e2e/harness"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

// TestOrphanTemplateDetection covers the doctor's snapshots probe
// end-to-end: a template whose create was written ahead but never
// recorded (crash between SnapshotCreate and RecordSnapshot) is found by
// its exact name together with its spare, and DropOrphans reclaims it;
// an orphan with no pending record (made before pending creates
// existed) is invisible to that probe and found only by the opt-in
// legacy sweep; the LIVE template (row present) is never flagged.
func TestOrphanTemplateDetection(t *testing.T) {
	harness.SkipIfNoDocker(t)
	composeDir := harness.MustAbs(".")
	t.Cleanup(harness.ComposeUp(t, composeDir))

	harness.WaitForReady(t, "postgres:15432", 60*time.Second, func() error {
		c, err := net.DialTimeout("tcp", "127.0.0.1:15432", 1*time.Second)
		if err != nil {
			return err
		}
		_ = c.Close()
		return nil
	})

	wt := t.TempDir()
	copyTree(t, "fixtures", filepath.Join(wt, "fixtures"))
	cfg := buildConfig()
	env := harness.NewEnv(t, wt)

	outs := env.RunPrepare(t, cfg)
	o1 := harness.AssertOutcome(t, outs, "postgres", false)

	const pending, legacy = "_tm_deadbeefdeadbeef", "_tm_feedfacefeedface"
	for _, name := range []string{pending, pending + "_spare1", legacy, legacy + "_spare1"} {
		mustExecPG(t, fmt.Sprintf("CREATE DATABASE %q", name))
		t.Cleanup(func() { mustExecPG(t, fmt.Sprintf("DROP DATABASE IF EXISTS %q", name)) })
	}
	end, err := env.Store.BeginPendingCreate(env.Ctx, store.PendingCreate{
		Kind: store.PendingTemplate, Engine: engine.FamilyPostgres, Name: pending,
	})
	if err != nil {
		t.Fatal(err)
	}
	end()
	afterLease := time.Now().Add(store.PendingCreateLease + time.Minute)

	audit, err := snapshot.FindOrphans(env.Ctx, cfg, env.Store, afterLease)
	if err != nil {
		t.Fatalf("FindOrphans: %v", err)
	}
	if len(audit.Orphans) != 1 || audit.Orphans[0].Name != pending {
		t.Fatalf("orphans = %+v, want exactly [%s] (live template %s and the unrecorded legacy %s must NOT be flagged)",
			audit.Orphans, pending, o1.TemplateName, legacy)
	}
	dropped, errs := snapshot.DropOrphans(env.Ctx, cfg, env.Store, audit)
	if len(errs) > 0 || dropped != 1 {
		t.Fatalf("DropOrphans: dropped=%d errs=%v", dropped, errs)
	}
	again, err := snapshot.FindOrphans(env.Ctx, cfg, env.Store, afterLease)
	if err != nil || len(again.Orphans) != 0 || len(again.Settled) != 0 {
		t.Fatalf("after reclaiming, FindOrphans = %+v, %v; want nothing pending", again, err)
	}

	legacyAudit, err := snapshot.FindLegacyOrphans(env.Ctx, cfg, env.Store)
	if err != nil {
		t.Fatalf("FindLegacyOrphans: %v", err)
	}
	if len(legacyAudit.Orphans) != 1 || legacyAudit.Orphans[0].Name != legacy {
		t.Fatalf("legacy orphans = %+v, want exactly [%s]", legacyAudit.Orphans, legacy)
	}
	if dropped, errs := snapshot.DropOrphans(env.Ctx, cfg, env.Store, legacyAudit); len(errs) > 0 || dropped != 1 {
		t.Fatalf("DropOrphans(legacy): dropped=%d errs=%v", dropped, errs)
	}
	for _, name := range []string{pending, pending + "_spare1", legacy, legacy + "_spare1"} {
		if pgDBExists(t, "127.0.0.1:15432", name) {
			t.Errorf("%s survived DropOrphans", name)
		}
	}
	if !pgDBExists(t, "127.0.0.1:15432", o1.TemplateName) {
		t.Errorf("live template %s was wrongly dropped", o1.TemplateName)
	}
}

// mustExecPG runs one statement against the e2e postgres as superuser.
func mustExecPG(t *testing.T, stmt string) {
	t.Helper()
	db, err := sql.Open("pgx", "postgres://postgres:pgpw@127.0.0.1:15432/postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(stmt); err != nil {
		t.Fatalf("exec %q: %v", stmt, err)
	}
}
