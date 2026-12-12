package store

import (
	"context"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/engine"
)

func pendingNames(t *testing.T, st *Store, kind PendingKind) map[string]bool {
	t.Helper()
	rows, err := st.ListPendingCreates(context.Background(), kind)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, r := range rows {
		out[r.Connection+"/"+r.Name] = r.Recorded
	}
	return out
}

func TestRecordingATemplateClearsItsPendingCreate(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	for _, p := range []PendingCreate{
		{Kind: PendingTemplate, Engine: engine.FamilyMySQL, Connection: "", Name: "_tm_aaaaaaaaaaaaaaaa"},
		{Kind: PendingTemplate, Engine: engine.FamilyMySQL, Connection: "replica", Name: "_tm_aaaaaaaaaaaaaaaa"},
		{Kind: PendingTemplate, Engine: engine.FamilyMySQL, Connection: "", Name: "_tm_bbbbbbbbbbbbbbbb"},
	} {
		if err := st.RecordPendingCreate(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RecordSnapshot(ctx, SnapshotRecord{
		Fingerprint: "fp-a", Engine: "mysql", SourceDB: "app", TemplateName: "_tm_aaaaaaaaaaaaaaaa",
	}); err != nil {
		t.Fatal(err)
	}
	got := pendingNames(t, st, PendingTemplate)
	if _, still := got["/_tm_aaaaaaaaaaaaaaaa"]; still {
		t.Errorf("recording the template must clear its pending create, pending = %v", got)
	}
	if recorded, ok := got["replica/_tm_aaaaaaaaaaaaaaaa"]; !ok || !recorded {
		t.Errorf("a same-named create on another connection must stay pending, flagged recorded; pending = %v", got)
	}
	if recorded, ok := got["/_tm_bbbbbbbbbbbbbbbb"]; !ok || recorded {
		t.Errorf("an unrecorded template must stay pending and unrecorded; pending = %v", got)
	}
}

func TestRecordingADurableClearsItsPendingCreate(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID := openTestStoreWithWt(t)
	for _, name := range []string{"_tmbs_aaaaaaaaaaaaaaaa", "_tmbs_bbbbbbbbbbbbbbbb"} {
		if err := st.RecordPendingCreate(ctx, PendingCreate{Kind: PendingDurable, Engine: engine.FamilyMySQL, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RecordBranchDurable(ctx, BranchDurableRow{
		RepoID: repoID, WorktreeID: wtID, Engine: "mysql", DBKey: "app", Branch: "dev", DurableName: "_tmbs_aaaaaaaaaaaaaaaa",
	}, ""); err != nil {
		t.Fatal(err)
	}
	got := pendingNames(t, st, PendingDurable)
	if len(got) != 1 || got["/_tmbs_bbbbbbbbbbbbbbbb"] {
		t.Fatalf("pending durables = %v, want only the unrecorded one, flagged untracked", got)
	}
	if err := st.ClearPendingCreate(ctx, PendingCreate{Kind: PendingDurable, Engine: engine.FamilyMySQL, Name: "_tmbs_bbbbbbbbbbbbbbbb"}); err != nil {
		t.Fatal(err)
	}
	if got := pendingNames(t, st, PendingDurable); len(got) != 0 {
		t.Fatalf("pending durables after clearing = %v, want none", got)
	}
	if got := pendingNames(t, st, PendingTemplate); len(got) != 0 {
		t.Fatalf("pending templates = %v; kinds must not mix", got)
	}
}

func TestPendingCreateQueriesUseAnIndex(t *testing.T) {
	st := openTestStore(t)
	for kind, q := range listPendingSQL {
		plan := explain(t, st, q)
		if strings.Contains(plan, "SCAN") || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("listing pending %s creates scans or sorts:\n%s", kind, plan)
		}
		want := map[PendingKind]string{
			PendingTemplate: "idx_snapshots_template_name",
			PendingDurable:  "idx_branch_durables_engine_name",
		}[kind]
		if !strings.Contains(plan, want) {
			t.Errorf("listing pending %s creates must probe %s:\n%s", kind, want, plan)
		}
	}
	plan := explain(t, st, `DELETE FROM pending_creates WHERE kind = ? AND engine = ? AND connection = ? AND name = ?`,
		"template", "mysql", "", "_tm_x")
	if strings.Contains(plan, "SCAN") {
		t.Errorf("clearing a pending create scans:\n%s", plan)
	}
	plan = explain(t, st, `SELECT durable_name FROM branch_durables WHERE engine = ?`, "mysql")
	if !strings.Contains(plan, "idx_branch_durables_engine_name") {
		t.Errorf("ListAllDurableNamesByEngine must be served by idx_branch_durables_engine_name:\n%s", plan)
	}
}
