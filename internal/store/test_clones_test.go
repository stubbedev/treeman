package store

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/engine"
)

func TestTestClonesStayRecordedUntilForgotten(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	app := CloneOwner{Engine: engine.FamilyMySQL, Source: "app_kon_1"}
	replica := CloneOwner{Engine: engine.FamilyMySQL, Connection: "replica", Source: "app_kon_1"}
	if err := st.RecordTestClones(ctx, app, []string{"app_kon_1_test_2", "app_kon_1_test_1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordTestClones(ctx, app, []string{"app_kon_1_test_1", "app_kon_1_test_3"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordTestClones(ctx, replica, []string{"app_kon_1_test_1"}); err != nil {
		t.Fatal(err)
	}
	list := func(o CloneOwner) []string {
		t.Helper()
		names, err := st.ListTestClones(ctx, o, "", 10)
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	if got, want := list(app), []string{"app_kon_1_test_1", "app_kon_1_test_2", "app_kon_1_test_3"}; !slices.Equal(got, want) {
		t.Fatalf("clones = %v, want every name ever recorded for the source, once each: %v", got, want)
	}
	if err := st.ForgetTestClones(ctx, app, []string{"app_kon_1_test_1", "app_kon_1_test_3"}); err != nil {
		t.Fatal(err)
	}
	if got, want := list(app), []string{"app_kon_1_test_2"}; !slices.Equal(got, want) {
		t.Fatalf("clones after forgetting = %v, want the one not dropped %v", got, want)
	}
	if got := list(replica); len(got) != 1 {
		t.Fatalf("clones on another connection = %v; forgetting must stay on its own connection", got)
	}
}

func TestTestClonesListInKeysetPages(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	o := CloneOwner{Engine: engine.FamilyPostgres, Source: "app"}
	want := []string{"app_test_1", "app_test_2", "app_test_3", "app_test_4", "app_test_5"}
	if err := st.RecordTestClones(ctx, o, want); err != nil {
		t.Fatal(err)
	}
	var got []string
	pages := 0
	for after := ""; ; pages++ {
		page, err := st.ListTestClones(ctx, o, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > 2 {
			t.Fatalf("page %v exceeds the page size of 2", page)
		}
		got = append(got, page...)
		if len(page) < 2 {
			break
		}
		after = page[len(page)-1]
	}
	if !slices.Equal(got, want) || pages != 2 {
		t.Fatalf("paged clones = %v over %d full pages, want %v over 2", got, pages, want)
	}
	if _, err := st.ListTestClones(ctx, o, "", 0); err == nil {
		t.Fatal("a non-positive page size must be refused")
	}
}

func TestTestCloneQueriesUseThePrimaryKey(t *testing.T) {
	st := openTestStore(t)
	for what, plan := range map[string]string{
		"list":   explain(t, st, listTestClonesSQL, "mysql", "", "app", "app_test_1", 128),
		"forget": explain(t, st, `DELETE FROM test_clones WHERE engine = ? AND connection = ? AND source = ? AND name IN (?, ?)`, "mysql", "", "app", "a", "b"),
	} {
		if strings.Contains(plan, "SCAN") || strings.Contains(plan, "TEMP B-TREE") || !strings.Contains(plan, "PRIMARY KEY") {
			t.Errorf("%s test clones is not served by the primary key:\n%s", what, plan)
		}
	}
}
