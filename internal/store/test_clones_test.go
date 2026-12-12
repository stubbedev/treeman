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
		names, err := st.ListTestClones(ctx, o)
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

func TestTestCloneQueriesUseThePrimaryKey(t *testing.T) {
	st := openTestStore(t)
	for what, plan := range map[string]string{
		"list":   explain(t, st, listTestClonesSQL, "mysql", "", "app"),
		"forget": explain(t, st, `DELETE FROM test_clones WHERE engine = ? AND connection = ? AND source = ? AND name IN (?, ?)`, "mysql", "", "app", "a", "b"),
	} {
		if strings.Contains(plan, "SCAN") || strings.Contains(plan, "TEMP B-TREE") || !strings.Contains(plan, "PRIMARY KEY") {
			t.Errorf("%s test clones is not served by the primary key:\n%s", what, plan)
		}
	}
}
