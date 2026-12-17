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

func TestWithStoresRendersTheServerThatServesEachStore(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/a", "a", "a")
	cfg := &config.Config{
		Connections: config.ConnectionsConfig{
			Mysql:    &config.MysqlConn{Host: "10.0.0.7", Port: 3307, User: "root"},
			Postgres: &config.PostgresConn{Host: "10.0.0.8", User: "pg"},
		},
		Stores: map[string]config.StoreConfig{
			"mysql": {Engine: "mysql", Name: "app_{slug}"},
			"pg":    {Engine: "postgres", Name: "pg_{slug}"},
			"redis": {Engine: "redis", Name: "app:{slug}:"},
		},
	}
	tplCtx := template.FromSlug(slug.Slug{Value: "a"}, slug.DefaultRedisDBRange())
	render := func(want string) {
		t.Helper()
		c, err := WithStores(ctx, cfg, tplCtx, "/tmp/repo/a", st, wtID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := template.Render(
			"{store.mysql.name}@{store.mysql.host}:{store.mysql.port} {store.pg.name}@{store.pg.host}:{store.pg.port} {store.redis.name}",
			c,
		)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("rendered %q, want %q", got, want)
		}
	}

	render("app_a@10.0.0.7:3307 pg_a@10.0.0.8:5432 app:a:")
	srv := store.EphemeralServer{
		WorktreeID: wtID, DBKey: "app_a", ServedDB: "app_treeman_ephemeral", EngineBin: "docker",
		Container: "c", Host: "127.0.0.1", Port: 40123, Datadir: "/d", Fingerprint: "fp",
	}
	if err := st.SetEphemeralServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	render("app_treeman_ephemeral@127.0.0.1:40123 pg_a@10.0.0.8:5432 app:a:")

	c, err := WithStores(ctx, cfg, tplCtx, "/tmp/repo/a", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := template.Render("{store.mysql.name}@{store.mysql.port}", c); got != "app_a@3307" {
		t.Fatalf("prepare's own context must ignore the private server: rendered %q", got)
	}
	if _, err := template.Render("{store.redis.host}", c); err == nil {
		t.Fatal("a redis store has no server to render")
	}
}
