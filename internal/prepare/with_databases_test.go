package prepare

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

func TestWithDatabasesRendersTheServerThatServesEachDatabase(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/a", "a", "a")
	cfg := &config.Config{
		Connections: config.ConnectionsConfig{Mysql: &config.MysqlConn{Host: "10.0.0.7", Port: 3307, User: "root"}},
		Stores: map[string]config.StoreConfig{
			"mysql": {Engine: "mysql", Name: "app_{slug}"},
			"redis": {Engine: "redis", Name: "app:{slug}:"},
		},
	}
	tplCtx := template.FromSlug(slug.Slug{Value: "a"}, slug.DefaultRedisDBRange())
	render := func(want string) {
		t.Helper()
		c, err := WithDatabases(ctx, cfg, tplCtx, "/tmp/repo/a", st, wtID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := template.Render("{db:0}@{db_host:0}:{db_port:0} {db:1}", c)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("rendered %q, want %q", got, want)
		}
	}

	render("app_a@10.0.0.7:3307 app:a:")
	srv := store.EphemeralServer{
		WorktreeID: wtID, DBKey: "app_a", ServedDB: "app_treeman_ephemeral", EngineBin: "docker",
		Container: "c", Host: "127.0.0.1", Port: 40123, Datadir: "/d", Fingerprint: "fp",
	}
	if err := st.SetEphemeralServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	render("app_treeman_ephemeral@127.0.0.1:40123 app:a:")

	c, err := WithDatabases(ctx, cfg, tplCtx, "/tmp/repo/a", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := template.Render("{db:0}@{db_port:0}", c); got != "app_a@3307" {
		t.Fatalf("prepare's own context must ignore the ephemeral server: rendered %q", got)
	}
	if _, err := template.Render("{db_host:1}", c); err == nil {
		t.Fatal("a redis database has no server to render")
	}
}
