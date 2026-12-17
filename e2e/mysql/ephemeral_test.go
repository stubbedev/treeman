//go:build e2e

package mysql_e2e

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/treeman/e2e/harness"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/mysql/ephemeral"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

const sharedAddr = "127.0.0.1:13306"

func buildEphemeralConfig() *config.Config {
	return &config.Config{
		Connections: config.ConnectionsConfig{
			Mysql: &config.MysqlConn{
				Host: "127.0.0.1", Port: 3306, User: "root", Password: "rootpw", Container: "treeman-e2e-mysql",
			},
		},
		Ports: map[string]config.PortSpec{"mysql_test": {Range: config.PortRange{Min: 24000, Max: 24099}}},
		Stores: map[string]config.StoreConfig{"mysql": {
			Engine: "mysql",
			Name:   "treeman_eph_{slug}",
			Dump:   config.DumpList{{Path: "fixtures/seed.sql"}},
			Migrate: &config.Step{
				Run: "./fixtures/migrate_tcp.sh",
				Env: map[string]string{
					"DB_DATABASE": "{name}", "DB_HOST": "{host}", "DB_PORT": "{port}",
				},
			},
			Inputs: []config.Input{{Glob: "fixtures/migrations/*.sql", Label: "migrations"}},
			Workers: &config.WorkersSpec{
				Count: config.ClonesSetting{Fixed: 2},
				Name:  config.DefaultWorkersName,
			},
			Server: config.ServerPrivate,
			Port:   "mysql_test",
		}},
	}
}

type servedCollector struct {
	mu     sync.Mutex
	served map[string]store.EphemeralServer
}

func (c *servedCollector) add(storeID string, srv store.EphemeralServer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.served[storeID] = srv
}

func prepareEphemeral(t *testing.T, env *harness.Env, cfg *config.Config) (store.EphemeralServer, prepare.Outcome, time.Duration) {
	t.Helper()
	c := &servedCollector{served: map[string]store.EphemeralServer{}}
	started := time.Now()
	outs, err := prepare.RunFiltered(env.Ctx, cfg, env.WTPath, env.Slug, env.Store, env.RepoID, env.WTID, nil,
		prepare.RunOptions{CatchUp: c.add})
	took := time.Since(started)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	srv, ok := c.served["mysql"]
	if !ok {
		t.Fatalf("prepare served stores.mysql from the shared server; want an ephemeral server")
	}
	o := harness.AssertOutcome(t, outs, "mysql", false)
	if o.EphemeralServer != srv.Container {
		t.Fatalf("outcome names server %q, catch-up got %q", o.EphemeralServer, srv.Container)
	}
	return srv, o, took
}

func addrOf(srv store.EphemeralServer) string {
	return net.JoinHostPort(srv.Host, strconv.Itoa(int(srv.Port)))
}

func containerExists(name string) bool {
	return exec.Command("docker", "inspect", name).Run() == nil
}

func dbExists(t *testing.T, addr, name string) bool {
	t.Helper()
	db := openMySQL(t, addr, "")
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func assertServed(t *testing.T, srv store.EphemeralServer, wantTables []string) {
	t.Helper()
	addr := addrOf(srv)
	assertTablesPresent(t, addr, srv.ServedDB, wantTables)
	assertRowCount(t, addr, srv.ServedDB, "products", 3)
	for n := 1; n <= 2; n++ {
		assertTablesPresent(t, addr, srv.ServedDB+"_test_"+strconv.Itoa(n), wantTables)
	}
}

func assertPatchesRender(t *testing.T, env *harness.Env, cfg *config.Config, wantName string, wantPort uint16) {
	t.Helper()
	ctx, err := prepare.PatchContext(env.Ctx, cfg, env.Slug, env.WTPath, env.Store, env.WTID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := template.Render("{store.mysql.name}@{store.mysql.host}:{store.mysql.port}", ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := wantName + "@127.0.0.1:" + strconv.Itoa(int(wantPort)); got != want {
		t.Fatalf("patches render %q, want %q", got, want)
	}
}

func removeAllEphemerals(t *testing.T) {
	t.Helper()
	names, _ := ephemeral.Containers(context.Background(), "docker")
	for _, n := range names {
		_ = exec.Command("docker", "rm", "-f", n).Run()
	}
	if root, err := ephemeral.Root(); err == nil {
		_ = os.RemoveAll(root)
	}
}

// TestEphemeralServerServesUntilTheSharedServerCatchesUp: a worktree
// whose shared test databases are not built yet is served by a private
// mysqld booted on a template datadir, its patches point there, and the
// catch-up builds the shared copies, points the patches back and
// removes the private server and its datadir.
func TestEphemeralServerServesUntilTheSharedServerCatchesUp(t *testing.T) {
	waitMySQL(t)
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "treeman.db"))
	t.Cleanup(func() { removeAllEphemerals(t) })
	cfg := buildEphemeralConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	wt1 := t.TempDir()
	copyTree(t, "fixtures", filepath.Join(wt1, "fixtures"))
	env1 := harness.NewEnv(t, wt1)
	srv1, o1, cold := prepareEphemeral(t, env1, cfg)
	t.Logf("first worktree served by %s at %s after %s (template built cold)", srv1.Container, addrOf(srv1), cold)
	assertServed(t, srv1, []string{"products", "orders"})
	if dbExists(t, sharedAddr, o1.SourceDB) {
		t.Fatalf("the shared server already holds %s; the ephemeral path must not wait for it", o1.SourceDB)
	}
	assertPatchesRender(t, env1, cfg, srv1.ServedDB, srv1.Port)

	wt2 := t.TempDir()
	copyTree(t, "fixtures", filepath.Join(wt2, "fixtures"))
	env2 := harness.NewEnvShared(t, env1.Store, wt2, "second")
	srv2, _, warm := prepareEphemeral(t, env2, cfg)
	t.Logf("second worktree served by %s after %s (template reused)", srv2.Container, warm)
	assertServed(t, srv2, []string{"products", "orders"})
	if warm > 30*time.Second {
		t.Errorf("serving from an existing template took %s; it must not rebuild", warm)
	}

	repatched := 0
	if err := prepare.CatchUpEphemeral(env1.Ctx, cfg, env1.WTPath, env1.Slug, env1.Store, env1.RepoID, env1.WTID, "mysql",
		srv1, nil, prepare.RunOptions{}, func(context.Context) { repatched++ }); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	if repatched != 1 {
		t.Errorf("patches re-rendered %d times during the catch-up, want 1", repatched)
	}
	assertTablesPresent(t, sharedAddr, o1.SourceDB, []string{"products", "orders"})
	for n := 1; n <= 2; n++ {
		assertTablesPresent(t, sharedAddr, o1.SourceDB+"_test_"+strconv.Itoa(n), []string{"products", "orders"})
	}
	assertPatchesRender(t, env1, cfg, o1.SourceDB, 13306)
	if containerExists(srv1.Container) {
		t.Errorf("container %s still exists after the catch-up", srv1.Container)
	}
	if _, err := os.Stat(srv1.Datadir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("datadir %s still exists after the catch-up: %v", srv1.Datadir, err)
	}

	if err := prepare.TeardownDatabases(env2.Ctx, cfg, env2.Slug.Value, env2.RepoID, env2.WTID, env2.Store, nil); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if containerExists(srv2.Container) {
		t.Errorf("container %s survived the teardown of its worktree", srv2.Container)
	}
	if left, err := env2.Store.EphemeralServersForWorktree(env2.Ctx, env2.WTID); err != nil || len(left) != 0 {
		t.Errorf("teardown left ephemeral server rows %v (err %v)", left, err)
	}

	editMigration(t, wt1)
	srv3, _, incremental := prepareEphemeral(t, env1, cfg)
	t.Logf("migration change served by %s after %s (template built from the ancestor datadir)", srv3.Container, incremental)
	assertServed(t, srv3, []string{"products", "orders", "shipments"})
	assertTemplateBuiltFrom(t, env1, srv1.Fingerprint)
	if err := prepare.TeardownDatabases(env1.Ctx, cfg, env1.Slug.Value, env1.RepoID, env1.WTID, env1.Store, nil); err != nil {
		t.Fatalf("teardown: %v", err)
	}
}

func assertTemplateBuiltFrom(t *testing.T, env *harness.Env, ancestor string) {
	t.Helper()
	db := env.Store.DB
	var payload string
	if err := db.QueryRow(`SELECT payload_json FROM events WHERE event_type = ? ORDER BY id DESC LIMIT 1`,
		store.EvtEphemeralTemplateStart).Scan(&payload); err != nil {
		t.Fatalf("read the last template build event: %v", err)
	}
	root, err := ephemeral.Root()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "templates", ancestor)
	if !strings.Contains(payload, want) {
		t.Fatalf("template build payload %s does not name the ancestor datadir %s", payload, want)
	}
}
