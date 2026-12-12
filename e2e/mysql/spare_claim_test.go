//go:build e2e

package mysql_e2e

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/snapshot"
)

const (
	claimSrc    = "tm_claim_src"
	claimTpl    = "_tm_c1a1c1a1c1a1c1a1"
	claimTarget = "tm_claim_target"
	claimRival  = "tm_claim_rival"
)

func setUpClaimTemplate(t *testing.T, ctx context.Context) *dbmysql.Driver {
	t.Helper()
	waitMySQL(t)
	drv, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	recordStages(t, drv)
	spares := []string{snapshot.SpareName(claimTpl, 1), snapshot.SpareName(claimTpl, 2)}
	t.Cleanup(func() {
		for _, n := range append([]string{claimSrc, claimTpl, claimTarget, claimRival}, spares...) {
			_ = drv.DropDatabase(context.Background(), n)
		}
		_ = drv.Close()
	})
	for _, q := range []string{
		"DROP DATABASE IF EXISTS " + claimSrc, "CREATE DATABASE " + claimSrc,
		"CREATE TABLE " + claimSrc + ".parent (id INT PRIMARY KEY)",
		"CREATE TABLE " + claimSrc + ".child (id INT PRIMARY KEY, parent_id INT, FOREIGN KEY (parent_id) REFERENCES " + claimSrc + ".parent(id))",
		"CREATE TABLE " + claimSrc + ".audit (n INT)",
		"INSERT INTO " + claimSrc + ".parent VALUES (1)", "INSERT INTO " + claimSrc + ".child VALUES (1, 1)",
		"CREATE VIEW " + claimSrc + ".v AS SELECT id FROM " + claimSrc + ".child",
		"CREATE TRIGGER " + claimSrc + ".child_ai AFTER INSERT ON " + claimSrc + ".child FOR EACH ROW INSERT INTO audit VALUES (NEW.id)",
	} {
		if _, err := drv.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := drv.SnapshotCreate(ctx, claimSrc, claimTpl); err != nil {
		t.Fatalf("snapshot create: %v", err)
	}
	return drv
}

func TestClaimSpareMovesTheSpareIntoTheTargetAndConsumesIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	drv := setUpClaimTemplate(t, ctx)
	spare := snapshot.SpareName(claimTpl, 1)
	if err := drv.SnapshotRestore(ctx, claimTpl, spare); err != nil {
		t.Fatalf("build spare: %v", err)
	}
	if _, err := drv.DB.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS "+claimTarget); err != nil {
		t.Fatal(err)
	}
	if _, err := drv.DB.ExecContext(ctx, "CREATE TABLE "+claimTarget+".stale (n INT)"); err != nil {
		t.Fatal(err)
	}

	if err := drv.ClaimSpare(ctx, claimTpl, spare, claimTarget); err != nil {
		t.Fatalf("claim: %v", err)
	}

	if ok, err := drv.DatabaseExists(ctx, spare); err != nil || ok {
		t.Fatalf("spare %s still exists after the claim (err %v)", spare, err)
	}
	assertClaimedCopy(t, ctx, claimTarget)
}

func TestClaimSpareLetsOnlyOneOfTwoRacingClaimersWin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	drv := setUpClaimTemplate(t, ctx)
	spare := snapshot.SpareName(claimTpl, 1)
	if err := drv.SnapshotRestore(ctx, claimTpl, spare); err != nil {
		t.Fatalf("build spare: %v", err)
	}

	targets := []string{claimTarget, claimRival}
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Go(func() { errs[i] = drv.ClaimSpare(ctx, claimTpl, spare, target) })
	}
	wg.Wait()

	winners := 0
	for i, err := range errs {
		if err == nil {
			winners++
			assertClaimedCopy(t, ctx, targets[i])
		}
	}
	if winners != 1 {
		t.Fatalf("%d claims of one spare succeeded, want exactly 1: %v", winners, errs)
	}
	if ok, err := drv.DatabaseExists(ctx, spare); err != nil || ok {
		t.Fatalf("spare %s still exists after the claim (err %v)", spare, err)
	}
}

func TestClaimSpareRejectsAnIncompleteSpareAndKeepsIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	drv := setUpClaimTemplate(t, ctx)
	spare := snapshot.SpareName(claimTpl, 2)
	for _, q := range []string{
		"CREATE DATABASE " + spare,
		"CREATE TABLE " + spare + ".parent (id INT PRIMARY KEY)",
	} {
		if _, err := drv.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	err := drv.ClaimSpare(ctx, claimTpl, spare, claimTarget)
	if err == nil || !strings.Contains(err.Error(), "not a complete copy") {
		t.Fatalf("claim of an incomplete spare: err = %v, want a not-a-complete-copy error", err)
	}
	if ok, err := drv.DatabaseExists(ctx, spare); err != nil || !ok {
		t.Fatalf("incomplete spare %s was dropped by a refused claim (err %v)", spare, err)
	}
	if err := drv.ClaimSpare(ctx, claimTpl, snapshot.SpareName(claimTpl, 1), claimTarget); err == nil {
		t.Fatal("claim of a spare that does not exist succeeded")
	}
}

func assertClaimedCopy(t *testing.T, ctx context.Context, target string) {
	t.Helper()
	db := openMySQL(t, "127.0.0.1:13306", target)
	defer func(db *sql.DB) { _ = db.Close() }(db)
	var stale int
	if err := db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = 'stale'",
		target,
	).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("%s kept its previous table: count=%d err=%v", target, stale, err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO child VALUES (2, 1)"); err != nil {
		t.Fatalf("insert through the claimed FK: %v", err)
	}
	var audited, viewRows int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit").Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("trigger in the claimed target: audit rows=%d err=%v", audited, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM v").Scan(&viewRows); err != nil || viewRows != 2 {
		t.Fatalf("view in the claimed target: rows=%d err=%v", viewRows, err)
	}
	var refSchema string
	if err := db.QueryRowContext(ctx,
		`SELECT REFERENCED_TABLE_SCHEMA FROM information_schema.KEY_COLUMN_USAGE
		 WHERE TABLE_SCHEMA = ? AND TABLE_NAME = 'child' AND REFERENCED_TABLE_NAME IS NOT NULL`, target).Scan(&refSchema); err != nil || refSchema != target {
		t.Fatalf("child FK references schema %q (err %v), want %q", refSchema, err, target)
	}
}
