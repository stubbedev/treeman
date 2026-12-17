package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/db/restore_stage"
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

func beginEnded(t *testing.T, st *Store, p PendingCreate) {
	t.Helper()
	end, err := st.BeginPendingCreate(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	end()
}

func TestAPendingCreateIsInFlightWhileYoungOrHeld(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	p := PendingCreate{Kind: PendingTemplate, Engine: engine.FamilyMySQL, Connection: "replica", Name: "_tm_cccccccccccccccc"}
	end, err := st.BeginPendingCreate(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListPendingCreates(ctx, PendingTemplate)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pending templates = %+v, %v; want the one begun", rows, err)
	}
	row := rows[0]
	afterLease := time.UnixMilli(row.CreatedAt).Add(PendingCreateLease + time.Minute)
	for _, c := range []struct {
		what string
		now  time.Time
		want bool
	}{
		{"younger than the lease", time.UnixMilli(row.CreatedAt), true},
		{"past the lease, its creator holding the lock", afterLease, true},
	} {
		if got, err := st.PendingCreateInFlight(row, c.now); err != nil || got != c.want {
			t.Errorf("%s: in flight = %v, %v; want %v", c.what, got, err, c.want)
		}
	}
	end()
	if got, err := st.PendingCreateInFlight(row, afterLease); err != nil || got {
		t.Errorf("past the lease, its creator gone: in flight = %v, %v; want false", got, err)
	}
	other := row
	other.Name = "_tm_dddddddddddddddd"
	if got, err := st.PendingCreateInFlight(other, afterLease); err != nil || got {
		t.Errorf("a create whose lock file was never made: in flight = %v, %v; want false", got, err)
	}
}

func TestRecordingATemplateClearsItsPendingCreate(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	for _, p := range []PendingCreate{
		{Kind: PendingTemplate, Engine: engine.FamilyMySQL, Connection: "", Name: "_tm_aaaaaaaaaaaaaaaa"},
		{Kind: PendingTemplate, Engine: engine.FamilyMySQL, Connection: "replica", Name: "_tm_aaaaaaaaaaaaaaaa"},
		{Kind: PendingTemplate, Engine: engine.FamilyMySQL, Connection: "", Name: "_tm_bbbbbbbbbbbbbbbb"},
	} {
		beginEnded(t, st, p)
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
		beginEnded(t, st, PendingCreate{Kind: PendingDurable, Engine: engine.FamilyMySQL, Name: name})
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
	if err := st.ClearPendingCreate(
		ctx,
		PendingCreate{Kind: PendingDurable, Engine: engine.FamilyMySQL, Name: "_tmbs_bbbbbbbbbbbbbbbb"},
	); err != nil {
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
			PendingTemplate:        "idx_snapshots_template_name",
			PendingDurable:         "idx_branch_durables_engine_name",
			PendingRestoreStage:    "PRIMARY KEY",
			PendingTemplateDatadir: "PRIMARY KEY",
		}[kind]
		if !strings.Contains(plan, want) {
			t.Errorf("listing pending %s creates must probe %s:\n%s", kind, want, plan)
		}
	}
	key := PendingCreate{Kind: PendingTemplate, Engine: engine.FamilyMySQL, Name: "_tm_x"}.keyArgs()
	for _, q := range []string{clearPendingSQL, pendingCreatedAtSQL} {
		if plan := explain(t, st, q, key...); strings.Contains(plan, "SCAN") {
			t.Errorf("a keyed pending create query scans:\n%s\n%s", q, plan)
		}
	}
	plan := explain(t, st, templateClaimedSQL, append(key, "_tm_x")...)
	if !strings.Contains(plan, "SEARCH pending_creates USING PRIMARY KEY") ||
		!strings.Contains(plan, "SEARCH snapshots USING COVERING INDEX idx_snapshots_template_name") {
		t.Errorf("checking whether a template is pending or recorded must use the primary key and idx_snapshots_template_name:\n%s", plan)
	}
	plan = explain(t, st, `SELECT durable_name FROM branch_durables WHERE engine = ?`, "mysql")
	if !strings.Contains(plan, "idx_branch_durables_engine_name") {
		t.Errorf("ListAllDurableNamesByEngine must be served by idx_branch_durables_engine_name:\n%s", plan)
	}
}

func TestARestoreStageStaysPendingUntilItIsDropped(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	ledger := st.RestoreStageLedger(engine.FamilyMySQL)
	kept, dropped := restore_stage.New(time.Now()), restore_stage.New(time.Now())
	settleKept, err := ledger(ctx, kept)
	if err != nil {
		t.Fatal(err)
	}
	settleDropped, err := ledger(ctx, dropped)
	if err != nil {
		t.Fatal(err)
	}
	if got := pendingNames(t, st, PendingRestoreStage); len(got) != 2 {
		t.Fatalf("pending stages = %v; want both written ahead", got)
	}
	settleKept(ctx, false)
	settleDropped(ctx, true)
	rows, err := st.ListPendingCreates(ctx, PendingRestoreStage)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Name != kept.Base() || rows[0].Engine != engine.FamilyMySQL || rows[0].Recorded {
		t.Fatalf("pending stages = %+v; want only the stage whose drop failed", rows)
	}
	if held, err := st.PendingCreateInFlight(rows[0], time.Now().Add(PendingCreateLease+time.Minute)); err != nil || held {
		t.Errorf("a settled stage's lock is still held: %v, %v", held, err)
	}
}

func TestPendingMovesListApartFromDurables(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	move := PendingCreate{Kind: PendingMove, Engine: engine.FamilyMySQL, Connection: "primary", Name: "app_wt"}
	beginEnded(t, st, move)
	beginEnded(t, st, PendingCreate{Kind: PendingDurable, Engine: engine.FamilyMySQL, Connection: "primary", Name: "_tmbs_x"})

	if got := pendingNames(t, st, PendingMove); len(got) != 1 || got["primary/app_wt"] {
		t.Fatalf("pending moves = %v, want only an unrecorded primary/app_wt", got)
	}
	if got := pendingNames(t, st, PendingDurable); len(got) != 1 || !hasKey(got, "primary/_tmbs_x") {
		t.Fatalf("pending durables = %v, want only _tmbs_x", got)
	}
	if err := st.ClearPendingCreate(ctx, move); err != nil {
		t.Fatal(err)
	}
	if got := pendingNames(t, st, PendingMove); len(got) != 0 {
		t.Fatalf("pending moves after clear = %v", got)
	}
}

func hasKey(m map[string]bool, k string) bool {
	_, ok := m[k]
	return ok
}

func moveFixture(t *testing.T) (*Store, PendingCreate, BranchDurableRow) {
	t.Helper()
	st, repoID, wtID := openTestStoreWithWt(t)
	p := PendingCreate{Kind: PendingMove, Engine: engine.FamilyMySQL, Connection: "primary", Name: "app_wt"}
	row := BranchDurableRow{
		RepoID: repoID, WorktreeID: wtID, Engine: "mysql",
		DBKey: "app_wt", Branch: "develop", DurableName: "_tmbs_dev", MigratedFP: "fp-old",
	}
	if err := st.RecordBranchDurable(context.Background(), row, p.Connection); err != nil {
		t.Fatal(err)
	}
	return st, p, row
}

func assertMigratedFP(t *testing.T, st *Store, row BranchDurableRow, want string) {
	t.Helper()
	fp, known, err := st.BranchDurableMigratedFP(context.Background(), row.RepoID, row.DurableName)
	if err != nil || fp != want || known != (want != "") {
		t.Fatalf("fingerprint of %s = %q known=%t err=%v, want %q", row.DurableName, fp, known, err, want)
	}
}

func TestPendingMoveDetailSurvivesARebegin(t *testing.T) {
	ctx := context.Background()
	st, p, row := moveFixture(t)
	if got, ok, err := st.PendingDetail(ctx, p); err != nil || ok || got != nil {
		t.Fatalf("detail of a missing row = %q ok=%t err=%v; want none", got, ok, err)
	}
	if err := st.TrackMoveTarget(ctx, p, []byte("begun"), row); err == nil {
		t.Fatal("journaling a move that was never begun succeeded")
	}
	beginEnded(t, st, p)
	if got, ok, err := st.PendingDetail(ctx, p); err != nil || !ok || got != nil {
		t.Fatalf("detail before it was recorded = %q ok=%t err=%v; want an empty row", got, ok, err)
	}
	if err := st.TrackMoveTarget(ctx, p, []byte("begun"), row); err != nil {
		t.Fatal(err)
	}
	beginEnded(t, st, p)
	if got, _, err := st.PendingDetail(ctx, p); err != nil || string(got) != "begun" {
		t.Fatalf("detail after a re-begin = %q, %v; want it kept", got, err)
	}
}

func TestTrackMoveTargetKeepsThePreviousRow(t *testing.T) {
	ctx := context.Background()
	st, p, row := moveFixture(t)
	beginEnded(t, st, p)
	unmigrated := row
	unmigrated.MigratedFP = ""
	if err := st.TrackMoveTarget(ctx, p, []byte("begun"), unmigrated); err != nil {
		t.Fatal(err)
	}
	assertMigratedFP(t, st, row, "fp-old")

	fresh := unmigrated
	fresh.Branch, fresh.DurableName = "feature", "_tmbs_feat"
	if err := st.TrackMoveTarget(ctx, p, []byte("begun"), fresh); err != nil {
		t.Fatal(err)
	}
	assertMigratedFP(t, st, fresh, "")
}

func TestCommitMoveTargetRecordsTheMovedFingerprint(t *testing.T) {
	ctx := context.Background()
	st, p, row := moveFixture(t)
	beginEnded(t, st, p)
	row.MigratedFP = "fp-new"
	if err := st.CommitMoveTarget(ctx, p, []byte("committed"), row); err != nil {
		t.Fatal(err)
	}
	assertMigratedFP(t, st, row, "fp-new")
	if got, _, err := st.PendingDetail(ctx, p); err != nil || string(got) != "committed" {
		t.Fatalf("detail after the commit = %q, %v", got, err)
	}
	if err := st.ForgetBranchDurableFP(ctx, row.RepoID, row.DurableName); err != nil {
		t.Fatal(err)
	}
	assertMigratedFP(t, st, row, "")
	rows, err := st.ListBranchDurables(ctx, row.RepoID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("tracked durables after forgetting the fingerprint = %+v, %v; want the row kept", rows, err)
	}
}

func TestClaimPendingCreateSkipsYoungAndHeldCreates(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	p := PendingCreate{Kind: PendingMove, Engine: engine.FamilyMySQL, Connection: "primary", Name: "app_wt"}
	end, err := st.BeginPendingCreate(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListPendingCreates(ctx, PendingMove)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pending moves = %+v, %v", rows, err)
	}
	afterLease := time.UnixMilli(rows[0].CreatedAt).Add(PendingCreateLease + time.Minute)
	if _, ok, err := st.ClaimPendingCreate(ctx, rows[0], time.UnixMilli(rows[0].CreatedAt)); err != nil || ok {
		t.Fatalf("claimed a create inside its lease: ok=%t err=%v", ok, err)
	}
	if _, ok, err := st.ClaimPendingCreate(ctx, rows[0], afterLease); err != nil || ok {
		t.Fatalf("claimed a create whose lock is held: ok=%t err=%v", ok, err)
	}
	end()
	release, ok, err := st.ClaimPendingCreate(ctx, rows[0], afterLease)
	if err != nil || !ok {
		t.Fatalf("could not claim a free create: ok=%t err=%v", ok, err)
	}
	waited := make(chan error, 1)
	go func() {
		end, err := st.BeginPendingCreate(ctx, p)
		if err == nil {
			end()
		}
		waited <- err
	}()
	select {
	case err := <-waited:
		t.Fatalf("a begin got through a claimed create: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	if err := <-waited; err != nil {
		t.Fatal(err)
	}
}

func TestClaimPendingCreateSkipsARowRewrittenOrClearedAfterItWasRead(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	p := PendingCreate{Kind: PendingDurable, Engine: engine.FamilyMySQL, Name: "_tmbs_x"}
	if _, err := st.DB.ExecContext(ctx,
		`INSERT INTO pending_creates(kind, engine, connection, name, created_at) VALUES (?, ?, ?, ?, ?)`,
		append(p.keyArgs(), time.Now().Add(-2*PendingCreateLease).UnixMilli())...); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListPendingCreates(ctx, PendingDurable)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pending durables = %+v, %v", rows, err)
	}
	afterLease := time.Now().Add(PendingCreateLease + time.Minute)
	beginEnded(t, st, p)
	if _, ok, err := st.ClaimPendingCreate(ctx, rows[0], afterLease); err != nil || ok {
		t.Fatalf("claimed a row a later create rewrote: ok=%t err=%v", ok, err)
	}
	if err := st.ClearPendingCreate(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.ClaimPendingCreate(ctx, rows[0], afterLease); err != nil || ok {
		t.Fatalf("claimed a row that is gone: ok=%t err=%v", ok, err)
	}
}
