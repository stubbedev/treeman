package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

func setMysqlTemplateLastUsed(t *testing.T, st *Store, fingerprint string, at int64) {
	t.Helper()
	if _, err := st.DB.ExecContext(context.Background(),
		`UPDATE mysql_templates SET last_used_at = ? WHERE fingerprint = ?`, at, fingerprint); err != nil {
		t.Fatal(err)
	}
}

func fingerprintsOf(ts []MysqlTemplate) []string {
	out := make([]string, len(ts))
	for i, tpl := range ts {
		out[i] = tpl.Fingerprint
	}
	return out
}

func TestMysqlTemplatesBeyondKeepsTheMostRecentlyUsed(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repoID, err := st.EnsureRepo(ctx, "/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	for i, fp := range []string{"aaa", "bbb", "ccc"} {
		if err := st.TouchMysqlTemplate(ctx, fp, repoID); err != nil {
			t.Fatal(err)
		}
		setMysqlTemplateLastUsed(t, st, fp, int64(1000+i))
	}
	got, err := st.ListMysqlTemplatesBeyond(ctx, repoID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if fps := fingerprintsOf(got); len(fps) != 1 || fps[0] != "aaa" {
		t.Fatalf("beyond 2 = %v; want only the least recently used aaa", fps)
	}
	old, err := st.ListMysqlTemplatesOlderThan(ctx, 1002)
	if err != nil {
		t.Fatal(err)
	}
	if fps := fingerprintsOf(old); len(fps) != 2 || fps[0] != "aaa" || fps[1] != "bbb" {
		t.Fatalf("older than 1002 = %v; want aaa, bbb", fps)
	}
}

func TestRecordMysqlTemplateSettlesItsPendingBuild(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repoID, err := st.EnsureRepo(ctx, "/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	end, err := st.BeginPendingCreate(ctx, TemplateDatadirPending("fp1"))
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	rows, err := st.ListPendingCreates(ctx, PendingTemplateDatadir)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Recorded {
		t.Fatalf("pending datadir builds = %+v; want one unrecorded", rows)
	}
	if err := st.RecordMysqlTemplate(ctx, "fp1", repoID); err != nil {
		t.Fatal(err)
	}
	if rows, err = st.ListPendingCreates(ctx, PendingTemplateDatadir); err != nil || len(rows) != 0 {
		t.Fatalf("pending datadir builds after record = %+v, %v; want none", rows, err)
	}
	fps, err := st.MysqlTemplateFingerprints(ctx)
	if err != nil || !fps["fp1"] {
		t.Fatalf("fingerprints = %v, %v; want fp1 recorded", fps, err)
	}
}

func TestAdoptMysqlTemplateTakesTheOwnerOfItsSnapshot(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repoID, err := st.EnsureRepo(ctx, "/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSnapshot(ctx, SnapshotRecord{
		Fingerprint: "owned", Engine: "mysql", SourceDB: "app", TemplateName: "_tm_0000000000000001", RepoID: repoID,
	}); err != nil {
		t.Fatal(err)
	}
	for _, fp := range []string{"owned", "stray"} {
		if err := st.AdoptMysqlTemplate(ctx, fp); err != nil {
			t.Fatal(err)
		}
	}
	mine, err := st.ListMysqlTemplatesOfRepo(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if fps := fingerprintsOf(mine); len(fps) != 1 || fps[0] != "owned" {
		t.Fatalf("repo templates = %v; want the one its snapshot attributes", fps)
	}
	unowned, err := st.ListUnownedMysqlTemplates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fps := fingerprintsOf(unowned); len(fps) != 1 || fps[0] != "stray" {
		t.Fatalf("unowned templates = %v; want stray", fps)
	}
	if err := st.TouchMysqlTemplate(ctx, "stray", repoID); err != nil {
		t.Fatal(err)
	}
	if unowned, err = st.ListUnownedMysqlTemplates(ctx); err != nil || len(unowned) != 0 {
		t.Fatalf("unowned after a repo used it = %v, %v; want none", unowned, err)
	}
}

func TestMysqlTemplateQueriesUseAnIndex(t *testing.T) {
	st := openTestStore(t)
	cutoff := time.Now().UnixMilli()
	for _, c := range []struct {
		query, index string
		args         []any
	}{
		{mysqlTemplatesBeyondSQL, "idx_mysql_templates_repo_lru", []any{int64(1), 2}},
		{unownedMysqlTemplatesSQL, "idx_mysql_templates_repo_lru", nil},
		{mysqlTemplatesOlderThanSQL, "idx_mysql_templates_lru", []any{cutoff}},
	} {
		plan := explain(t, st, c.query, c.args...)
		if strings.Contains(plan, "SCAN") || strings.Contains(plan, "TEMP B-TREE") || !strings.Contains(plan, c.index) {
			t.Errorf("%s must be served by %s without a scan or sort:\n%s", c.query, c.index, plan)
		}
	}
}
