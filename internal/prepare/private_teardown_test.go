package prepare

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/store"
)

func TestDropDatabasesOpensNoConnectionForAPrivatelyServedStoreOfALinkedWorktree(t *testing.T) {
	isolateTemplateRoot(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	linkedID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/.worktrees/x", "x", "x")
	mainID, _ := st.EnsureMainWorktree(ctx, repoID, "/tmp/repo", "main_main", "main")
	cfg := &config.Config{
		Connections: config.ConnectionsConfig{Mysql: &config.MysqlConn{Host: "127.0.0.1", Port: 1, User: "root"}},
		Stores: map[string]config.StoreConfig{
			"test": {Engine: "mysql", Name: "app_testing_{slug}", Server: config.ServerPrivate, Port: "mysql_test"},
		},
	}
	if err := DropDatabases(ctx, cfg, "x", repoID, linkedID, st, nil); err != nil {
		t.Fatalf("the linked worktree's teardown reached the unreachable shared server: %v", err)
	}
	if err := DropDatabases(ctx, cfg, "main_main", repoID, mainID, st, nil); err == nil {
		t.Fatal("the main worktree's teardown did not reach the shared server; it serves the main checkout")
	}
}
