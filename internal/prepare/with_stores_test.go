package prepare

import (
	"context"
	"path/filepath"
	"strings"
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
	linkedID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/a", "a", "a")
	mainID, _ := st.EnsureMainWorktree(ctx, repoID, "/tmp/repo", "main_main", "main")
	cfg := &config.Config{
		Connections: config.ConnectionsConfig{
			Mysql:    &config.MysqlConn{Host: "10.0.0.7", Port: 3307, User: "root"},
			Postgres: &config.PostgresConn{Host: "10.0.0.8", User: "pg"},
		},
		Ports: map[string]config.PortSpec{"mysql_test": {Range: config.PortRange{Min: 40000, Max: 40099}}},
		Stores: map[string]config.StoreConfig{
			"mysql": {Engine: "mysql", Name: "app_{slug}"},
			"pg":    {Engine: "postgres", Name: "pg_{slug}"},
			"redis": {Engine: "redis", Name: "app:{slug}:"},
			"test":  {Engine: "mysql", Name: "app_testing_{slug}", Server: config.ServerPrivate, Port: "mysql_test"},
		},
	}
	tplCtx := template.FromSlug(slug.Slug{Value: "a"}, slug.DefaultRedisDBRange()).
		WithPorts(map[string]uint16{"mysql_test": 40017})
	render := func(wtID int64, st *store.Store, want string) {
		t.Helper()
		c, err := WithStores(ctx, cfg, tplCtx, "/tmp/repo/a", st, wtID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := template.Render(
			"{store.mysql.name}@{store.mysql.host}:{store.mysql.port} {store.pg.name}@{store.pg.host}:{store.pg.port} {store.redis.name} {store.test.name}@{store.test.host}:{store.test.port}",
			c,
		)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("rendered %q, want %q", got, want)
		}
	}

	render(linkedID, st, "app_a@10.0.0.7:3307 pg_a@10.0.0.8:5432 app:a: app_testing_treeman_ephemeral@127.0.0.1:40017")
	render(mainID, st, "app_a@10.0.0.7:3307 pg_a@10.0.0.8:5432 app:a: app_testing_a@10.0.0.7:3307")
	render(0, nil, "app_a@10.0.0.7:3307 pg_a@10.0.0.8:5432 app:a: app_testing_a@10.0.0.7:3307")

	c, err := WithStores(ctx, cfg, tplCtx, "/tmp/repo/a", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := template.Render("{store.test.name}@{store.test.port}", c); got != "app_testing_a@3307" {
		t.Fatalf("prepare's own context must ignore the private server: rendered %q", got)
	}
	if _, err := template.Render("{store.redis.host}", c); err == nil {
		t.Fatal("a redis store has no server to render")
	}

	_, err = WithStores(ctx, cfg, template.FromSlug(slug.Slug{Value: "a"}, slug.DefaultRedisDBRange()),
		"/tmp/repo/a", st, linkedID)
	if err == nil || !strings.Contains(err.Error(), `stores.test: the private server's port slot "mysql_test" is not allocated`) {
		t.Fatalf("err = %v; want the unallocated port slot named", err)
	}
}
