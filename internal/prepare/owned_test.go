package prepare

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

// serverConn is a fake name-scoped server: a set of live databases
// with prefix listing and exact drops.
type serverConn struct {
	countingConn
	live   map[string]bool
	listed *int
}

func (c serverConn) ListMatching(_ context.Context, prefix string) ([]string, error) {
	*c.listed++
	var out []string
	for n := range c.live {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (c serverConn) DropDatabase(_ context.Context, n string) error {
	delete(c.live, n)
	return nil
}

func newServer(names ...string) serverConn {
	live := map[string]bool{}
	for _, n := range names {
		live[n] = true
	}
	return serverConn{countingConn: countingConn{dropped: &[]string{}}, live: live, listed: new(int)}
}

func (c serverConn) remaining() []string {
	out := make([]string, 0, len(c.live))
	for n := range c.live {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func TestDropOwnedDropsTheRecordedClonesByExactName(t *testing.T) {
	ctx := context.Background()
	st := openPendingStore(t)
	srv := newServer(
		"app_kon_1", "app_kon_1_test_1", "app_kon_1_test_2", "app_kon_1_test_9",
		"app_kon_1_test_x", "app_kon_12", "app_kon_12_test_1",
	)
	d := config.DatabaseConfig{Engine: "mysql", TestClones: &config.TestClonesSpec{
		NameTemplate: "app_{slug}_test_{n}", Clones: config.ClonesSetting{Fixed: 2},
	}}
	tplCtx := template.FromSlug(slug.Slug{Value: "kon_1"})
	if _, err := ownCloneNames(ctx, st, d, "app_kon_1", tplCtx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	owner := store.CloneOwner{Engine: engine.FamilyMySQL, Source: "app_kon_1"}
	if err := st.RecordTestClones(ctx, owner, []string{"app_kon_1_test_9"}); err != nil {
		t.Fatal(err)
	}

	n, err := dropOwned(ctx, srv, st, engine.FamilyMySQL, "", "app_kon_1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Errorf("dropped %d, want 4 (source + the 3 clones ever recorded)", n)
	}
	if want := []string{"app_kon_12", "app_kon_12_test_1", "app_kon_1_test_x"}; !slices.Equal(srv.remaining(), want) {
		t.Errorf("remaining = %v, want %v (only recorded names are dropped)", srv.remaining(), want)
	}
	if *srv.listed != 0 {
		t.Errorf("teardown listed the server %d times; it must drop recorded names without listing", *srv.listed)
	}
	if left, err := st.ListTestClones(ctx, owner); err != nil || len(left) != 0 {
		t.Errorf("recorded clones after teardown = %v, %v; every dropped clone must be forgotten", left, err)
	}
}

type failingDropConn struct {
	serverConn
	fail string
}

func (c failingDropConn) DropDatabase(ctx context.Context, n string) error {
	if n == c.fail {
		return errors.New("lock wait timeout")
	}
	return c.serverConn.DropDatabase(ctx, n)
}

func TestDropOwnedKeepsAFailedCloneRecorded(t *testing.T) {
	ctx := context.Background()
	st := openPendingStore(t)
	owner := store.CloneOwner{Engine: engine.FamilyPostgres, Connection: "replica", Source: "app"}
	if err := st.RecordTestClones(ctx, owner, []string{"app_test_1", "app_test_2"}); err != nil {
		t.Fatal(err)
	}
	conn := failingDropConn{serverConn: newServer("app", "app_test_1", "app_test_2"), fail: "app_test_2"}
	if _, err := dropOwned(ctx, conn, st, engine.FamilyPostgres, "replica", "app"); err == nil {
		t.Fatal("a failed clone drop must surface")
	}
	if left, err := st.ListTestClones(ctx, owner); err != nil || !slices.Equal(left, []string{"app_test_2"}) {
		t.Errorf("recorded clones = %v, %v; want the clone whose drop failed kept for the next teardown", left, err)
	}
}

func TestLegacyCloneNamesMatchOnlyTheClonePattern(t *testing.T) {
	srv := newServer(
		"app_testing", "app_testing_test_1", "app_testing_test_12",
		"app_testing_test_x", "app_testing_kon_1_abcdef01_test_1",
	)
	tplCtx := template.FromSlug(slug.ForMain("/repo", "main"))
	got, err := legacyCloneNames(context.Background(), srv, "app_testing",
		&config.TestClonesSpec{NameTemplate: "app_testing_test_{n}"}, tplCtx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"app_testing_test_1", "app_testing_test_12"}; !slices.Equal(got, want) {
		t.Errorf("legacy clones = %v, want %v", got, want)
	}
}

func TestTeardownTargetRefusesEmptyName(t *testing.T) {
	d := config.DatabaseConfig{Engine: "elasticsearch", NameTemplate: "unused_{slug}"}
	_, err := teardownTarget(context.Background(), &config.Config{}, nil, 0, d, engine.FamilyES,
		template.FromSlug(slug.Slug{Value: "s_00000000"}))
	if err == nil || !strings.Contains(err.Error(), "renders empty") {
		t.Fatalf("empty key_prefix must be refused, got %v", err)
	}
}

func TestIsCloneName(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"app_test_1", true},
		{"app_test_10_x", true},
		{"app_test_", false},
		{"app_test_1a_x", false},
		{"app_test__x", false},
	} {
		suffix := ""
		if strings.HasSuffix(tc.name, "_x") {
			suffix = "_x"
		}
		if got := isCloneName(tc.name, "app_test_", suffix); got != tc.want {
			t.Errorf("isCloneName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
