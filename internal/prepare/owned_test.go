package prepare

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engineconn"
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
	return serverConn{dropped: &[]string{}, live: live, listed: new(int)}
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
	tplCtx := template.FromSlug(slug.Slug{Value: "kon_1"}, slug.DefaultRedisDBRange())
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
	if left, err := st.ListTestClones(ctx, owner, "", clonePageSize); err != nil || len(left) != 0 {
		t.Errorf("recorded clones after teardown = %v, %v; every dropped clone must be forgotten", left, err)
	}
}

func TestDropOwnedDropsEveryRecordedCloneBeyondOnePage(t *testing.T) {
	ctx := context.Background()
	st := openPendingStore(t)
	owner := store.CloneOwner{Engine: engine.FamilyMySQL, Source: "app"}
	names := make([]string, 0, 2*clonePageSize+1)
	for i := range cap(names) {
		names = append(names, fmt.Sprintf("app_test_%d", i+1))
	}
	if err := st.RecordTestClones(ctx, owner, names); err != nil {
		t.Fatal(err)
	}
	srv := newServer(append([]string{"app"}, names...)...)
	n, err := dropOwned(ctx, srv, st, engine.FamilyMySQL, "", "app")
	if err != nil {
		t.Fatal(err)
	}
	if n != len(names)+1 {
		t.Errorf("dropped %d, want %d (source + every recorded clone)", n, len(names)+1)
	}
	if left := srv.remaining(); len(left) != 0 {
		t.Errorf("remaining = %v, want every recorded clone dropped across pages", left)
	}
	if left, err := st.ListTestClones(ctx, owner, "", clonePageSize); err != nil || len(left) != 0 {
		t.Errorf("recorded clones after teardown = %v, %v; want none", left, err)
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
	if left, err := st.ListTestClones(ctx, owner, "", clonePageSize); err != nil || !slices.Equal(left, []string{"app_test_2"}) {
		t.Errorf("recorded clones = %v, %v; want the clone whose drop failed kept for the next teardown", left, err)
	}
}

func TestLegacyCloneNamesMatchOnlyTheClonePattern(t *testing.T) {
	srv := newServer(
		"app_testing", "app_testing_test_1", "app_testing_test_12",
		"app_testing_test_x", "app_testing_kon_1_abcdef01_test_1",
	)
	tplCtx := template.FromSlug(slug.ForMain("/repo", "main"), slug.DefaultRedisDBRange())
	got, err := legacyCloneNames(context.Background(), srv, "app_testing",
		&config.TestClonesSpec{NameTemplate: "app_testing_test_{n}"}, tplCtx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"app_testing_test_1", "app_testing_test_12"}; !slices.Equal(got, want) {
		t.Errorf("legacy clones = %v, want %v", got, want)
	}
}

func TestAdoptLegacyTestClonesRecordsTheMainWorktreesPerBranchClones(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q", "-b", "develop")
	gitRun(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init")
	gitRun(t, repo, "branch", "feature/x")
	st := openPendingStore(t)
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	current := slug.ForMain(repo, "develop")
	if _, err := st.EnsureMainWorktree(ctx, repoID, repo, current.Value, "develop"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureWorktree(ctx, repoID, filepath.Join(repo, ".worktrees", "kon-1"), "kon_1", "kon-1"); err != nil {
		t.Fatal(err)
	}
	other := slug.ForMain(repo, "feature/x").Value
	cfg := &config.Config{
		Databases: []config.DatabaseConfig{{
			Engine:       "mysql",
			NameTemplate: "app_{slug}",
			TestClones:   &config.TestClonesSpec{Clones: config.ClonesSetting{Fixed: 2}, NameTemplate: "app_{slug}_test_{n}"},
		}},
		MainWorktree: config.MainWorktreeConfig{Databases: []config.DatabaseOverlay{{
			NameTemplate: "m_{slug}",
			TestClones:   &config.TestClonesSpec{Clones: config.ClonesSetting{Fixed: 2}, NameTemplate: "m_{slug}_t{n}"},
		}}},
	}
	cfg.Connections.Mysql = &config.MysqlConn{Host: "127.0.0.1", Port: 3306}
	srv := newServer(
		"app_kon_1", "app_kon_1_test_1",
		"m_"+current.Value, "m_"+current.Value+"_t1", "m_"+current.Value+"_t2",
		"m_"+other, "m_"+other+"_t1",
		"m_gone_t1",
	)
	connect := func(context.Context, *config.Config, engine.Family, string) (engineconn.Conn, bool, error) {
		return srv, true, nil
	}

	n, err := adoptLegacyTestClones(ctx, cfg, st, repoID, connect)
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Errorf("adopted %d, want 4 (1 linked + 2 on the checked-out branch + 1 on another local branch)", n)
	}
	for source, want := range map[string][]string{
		"app_kon_1":          {"app_kon_1_test_1"},
		"m_" + current.Value: {"m_" + current.Value + "_t1", "m_" + current.Value + "_t2"},
		"m_" + other:         {"m_" + other + "_t1"},
	} {
		owner := store.CloneOwner{Engine: engine.FamilyMySQL, Source: source}
		if got, err := st.ListTestClones(ctx, owner, "", clonePageSize); err != nil || !slices.Equal(got, want) {
			t.Errorf("recorded clones of %s = %v, %v; want %v", source, got, err, want)
		}
	}
}

func TestTeardownTargetRefusesEmptyName(t *testing.T) {
	d := config.DatabaseConfig{Engine: "elasticsearch", NameTemplate: "unused_{slug}"}
	_, err := teardownTarget(&config.Config{}, "", d, engine.FamilyES,
		template.FromSlug(slug.Slug{Value: "s_00000000"}, slug.DefaultRedisDBRange()))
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
