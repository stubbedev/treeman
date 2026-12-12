package store

import (
	"context"
	"strings"
	"testing"
)

func TestConnectionBackfillSetsTheConnectionOnceAndDequeues(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	for _, fp := range []string{"fp-a", "fp-b", "fp-c"} {
		if err := st.RecordSnapshot(ctx, SnapshotRecord{
			Fingerprint: fp, Engine: "mysql", EngineVersion: "8.0", SourceDB: "app", TemplateName: "_tm_" + fp,
			LockfileHashes: map[string]string{"composer.lock": "abc"},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.DB.ExecContext(ctx, `INSERT INTO snapshot_connection_backfill(fingerprint) VALUES (?)`, fp); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.DB.ExecContext(ctx, `DELETE FROM snapshots WHERE fingerprint = 'fp-c'`); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListConnectionBackfill(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Fingerprint != "fp-a" || rows[0].LockfileHashes["composer.lock"] != "abc" ||
		rows[0].EngineVersion != "8.0" {
		t.Fatalf("queued = %+v; want fp-a and fp-b with their key inputs (fp-c's row is gone)", rows)
	}
	if err := st.BackfillSnapshotConnection(ctx, "fp-a", "replica"); err != nil {
		t.Fatal(err)
	}
	rec, err := st.LookupSnapshot(ctx, "fp-a")
	if err != nil || rec == nil || rec.Connection != "replica" {
		t.Fatalf("fp-a after backfill = %+v, %v; want connection replica", rec, err)
	}
	if rows, err := st.ListConnectionBackfill(ctx); err != nil || len(rows) != 1 || rows[0].Fingerprint != "fp-b" {
		t.Fatalf("queued after backfill = %+v, %v; want only fp-b", rows, err)
	}
	var queued int
	if err := st.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM snapshot_connection_backfill`).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("queue rows = %d, %v; a deleted snapshot must leave the queue by cascade", queued, err)
	}
}

func TestConnectionBackfillQueueIsReadByKey(t *testing.T) {
	st := openTestStore(t)
	plan := explain(t, st, listConnectionBackfillSQL)
	if strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN s") ||
		!strings.Contains(plan, "SEARCH s USING INDEX sqlite_autoindex_snapshots_1") {
		t.Errorf("listing the backfill queue must read the queue in key order and look each snapshot up by its key:\n%s", plan)
	}
}
