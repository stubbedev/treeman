package prepare

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

func openPendingStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func pendingOf(t *testing.T, st *store.Store, kind store.PendingKind) []store.PendingCreateRow {
	t.Helper()
	rows, err := st.ListPendingCreates(context.Background(), kind)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestATemplateIsWrittenAheadAndRecordedOnItsConnection(t *testing.T) {
	ctx := context.Background()
	st := openPendingStore(t)
	d := config.DatabaseConfig{Engine: "mariadb", Connection: "replica"}
	key := snapshot.New("mysql", "8", "replica", "", "", "", nil)
	end, err := writeAheadTemplate(ctx, st, d, key.TemplateName())
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	if rows := pendingOf(t, st, store.PendingTemplate); len(rows) != 1 || rows[0].Engine != "mysql" || rows[0].Connection != "replica" {
		t.Fatalf("pending templates = %+v; want the create written ahead under the canonical engine and its connection", rows)
	}
	if err := recordSnapshot(ctx, st, key, d, "8", "app", key.TemplateName(), nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if rows := pendingOf(t, st, store.PendingTemplate); len(rows) != 0 {
		t.Fatalf("pending templates after recording = %+v; want none", rows)
	}
	rec, err := st.LookupSnapshot(ctx, key.Fingerprint())
	if err != nil || rec == nil {
		t.Fatalf("lookup the recorded snapshot: %+v, %v", rec, err)
	}
	if rec.Connection != "replica" {
		t.Errorf("snapshot recorded on connection %q; GC and the orphan probe would dial the wrong server", rec.Connection)
	}
}

func TestACaptureStaysPendingUntilItsDurableIsRecorded(t *testing.T) {
	ctx := context.Background()
	st := openPendingStore(t)
	repoID, err := st.EnsureRepo(ctx, "/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	fake := newFakeNS()
	fake.data["app"] = map[string]string{"a": "1"}
	eng := &branchEngine{drv: fake, scope: scopeName, engine: "mysql", connection: "replica"}
	row := store.BranchDurableRow{RepoID: repoID, Engine: "mysql", DBKey: "app", Branch: "dev", DurableName: eng.durable("app", "dev")}

	crash := errors.New("engine died mid-capture")
	if err := captureTracked(
		ctx,
		eng,
		st,
		row,
		func(context.Context, nsDriver, string, string) error { return crash },
	); !errors.Is(
		err,
		crash,
	) {
		t.Fatalf("captureTracked = %v; want the capture error", err)
	}
	if rows := pendingOf(
		t,
		st,
		store.PendingDurable,
	); len(rows) != 1 || rows[0].Name != row.DurableName || rows[0].Connection != "replica" ||
		rows[0].Recorded {
		t.Fatalf("pending durables after a failed capture = %+v; want its name, unrecorded", rows)
	}
	if err := captureTracked(ctx, eng, st, row, captureVerified); err != nil {
		t.Fatal(err)
	}
	if rows := pendingOf(t, st, store.PendingDurable); len(rows) != 0 {
		t.Fatalf("pending durables after the capture was recorded = %+v; want none", rows)
	}
}
