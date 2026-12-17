//go:build e2e

package mysql_e2e

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/daemon"
	"github.com/stubbedev/treeman/internal/db/mysql/ephemeral"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/store"
)

const (
	sharedAddr         = "127.0.0.1:13306"
	privateStorePrefix = "tm_priv_"
	privateServedDB    = "tm_priv_treeman_ephemeral"
	privateIdle        = 3 * time.Second
)

const privateRepoConfig = `auto_fetch:
  enabled: false
connections:
  mysql:
    host: 127.0.0.1
    port: 3306
    user: root
    password: rootpw
    container: treeman-e2e-mysql
ports:
  mysql_test: [24100, 24199]
stores:
  mysql:
    engine: mysql
    name: tm_priv_{slug}
    dump: fixtures/seed.sql
    migrate:
      run: ./fixtures/migrate_tcp.sh
      env:
        DB_DATABASE: "{name}"
        DB_HOST: "{host}"
        DB_PORT: "{port}"
    inputs:
      - glob: fixtures/migrations/*.sql
        label: migrations
    workers: 2
    server: private
    port: mysql_test
    idle: 3s
patches:
  - file: .env.testing
    format: dotenv
    set:
      DB_DATABASE: "{store.mysql.name}"
      DB_HOST: "{store.mysql.host}"
      DB_PORT: "{store.mysql.port}"
`

type privateRepo struct {
	ctx   context.Context
	st    *store.Store
	state *daemon.State
	root  string
	env   map[string]string
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// newPrivateRepo is a git repo whose one store is served by private
// servers, with a daemon State over an isolated treeman store.
func newPrivateRepo(t *testing.T) *privateRepo {
	t.Helper()
	waitMySQL(t)
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "treeman.db"))
	t.Cleanup(func() { removeAllEphemerals(t) })
	root := t.TempDir()
	gitIn(t, "", "init", "-q", "-b", "main", root)
	copyTree(t, "fixtures", filepath.Join(root, "fixtures"))
	mustWrite(t, filepath.Join(root, ".treeman.yaml"), privateRepoConfig, 0o644)
	mustWrite(t, filepath.Join(root, ".env.testing"), "DB_DATABASE=app\nDB_HOST=localhost\nDB_PORT=3306\n", 0o644)
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "-m", "init")
	ctx := context.Background()
	dbPath, err := store.DefaultDBPath()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	state := daemon.NewState(ctx, st, config.DefaultLifecycleSlots)
	t.Cleanup(func() {
		if err := state.ClosePrivateServers(context.Background()); err != nil {
			t.Errorf("close private servers: %v", err)
		}
	})
	return &privateRepo{ctx: ctx, st: st, state: state, root: root, env: map[string]string{"PATH": os.Getenv("PATH")}}
}

type privateWorktree struct {
	path string
	id   int64
	addr string
}

// addWorktree creates a linked worktree and runs the daemon's create
// tail on it, which leaves it dormant with its private server
// listening.
func (r *privateRepo) addWorktree(t *testing.T, branch string) privateWorktree {
	t.Helper()
	path := filepath.Join(r.root, ".worktrees", branch)
	gitIn(t, r.root, "worktree", "add", "-q", "-b", branch, path)
	if err := daemon.FinalizeWorktree(r.ctx, r.state, r.root, path, r.env, false); err != nil {
		t.Fatalf("create tail of %s: %v", branch, err)
	}
	row, err := r.st.LookupActiveWorktreeByPath(r.ctx, path)
	if err != nil || row.ID == 0 {
		t.Fatalf("worktree %s not registered: %v", path, err)
	}
	port, err := r.st.LookupWorktreePort(r.ctx, row.ID, "mysql_test")
	if err != nil || port == 0 {
		t.Fatalf("port slot of %s: %d, %v", path, port, err)
	}
	return privateWorktree{path: path, id: row.ID, addr: net.JoinHostPort(prepare.PrivateServerHost, strconv.Itoa(int(port)))}
}

func (r *privateRepo) served(t *testing.T, w privateWorktree) (store.EphemeralServer, bool) {
	t.Helper()
	rows, err := r.st.EphemeralServersForWorktree(r.ctx, w.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) > 1 {
		t.Fatalf("worktree %d has %d private servers recorded; want at most one", w.id, len(rows))
	}
	for _, srv := range rows {
		return srv, true
	}
	return store.EphemeralServer{}, false
}

func (r *privateRepo) awaitRetired(t *testing.T, srv store.EphemeralServer) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for containerExists(srv.Container) || datadirExists(srv.Datadir) {
		if time.Now().After(deadline) {
			t.Fatalf("private server %s (datadir %s) still exists", srv.Container, srv.Datadir)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func containerExists(name string) bool {
	return exec.Command("docker", "inspect", name).Run() == nil
}

func datadirExists(dir string) bool {
	_, err := os.Stat(dir)
	return !errors.Is(err, fs.ErrNotExist)
}

// query runs fn on one fresh connection to addr and closes it, so the
// connection count the private server sees drops back to zero.
func query(t *testing.T, addr, dbName string, fn func(*sql.Conn)) {
	t.Helper()
	db := openMySQL(t, addr, dbName)
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("connect to %s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	fn(conn)
}

func countRowsOn(t *testing.T, conn *sql.Conn, table string) int {
	t.Helper()
	var n int
	if err := conn.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func tableExistsOn(t *testing.T, conn *sql.Conn, table string) bool {
	t.Helper()
	var n int
	if err := conn.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`, table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func assertPrivateDatabases(t *testing.T, addr string, wantTables []string) {
	t.Helper()
	assertTablesPresent(t, addr, privateServedDB, wantTables)
	for n := 1; n <= 2; n++ {
		assertTablesPresent(t, addr, privateServedDB+"_test_"+strconv.Itoa(n), wantTables)
	}
}

// assertNothingShared fails when the shared server holds any database
// of the private store.
func assertNothingShared(t *testing.T) {
	t.Helper()
	db := openMySQL(t, sharedAddr, "")
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SHOW DATABASES`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(name, privateStorePrefix) {
			t.Errorf("the shared server holds %s; a private store creates nothing there", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func assertPatched(t *testing.T, w privateWorktree) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(w.path, ".env.testing"))
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(w.addr)
	for _, want := range []string{"DB_DATABASE=" + privateServedDB, "DB_HOST=" + host, "DB_PORT=" + port} {
		if !strings.Contains(string(body), want) {
			t.Errorf(".env.testing of %s lacks %q:\n%s", w.path, want, body)
		}
	}
}

func eventCount(t *testing.T, r *privateRepo, wtID int64, kind string) int {
	t.Helper()
	r.st.FlushEvents(r.ctx)
	events, err := r.st.QueryEvents(r.ctx, store.EventFilter{EventTypes: []string{kind}, WorktreeID: wtID})
	if err != nil {
		t.Fatal(err)
	}
	return len(events)
}

// TestPrivateServerServesALinkedWorktreesTestDatabasesOnDemand: a
// linked worktree's test databases live only in a private mysqld that
// treemand starts on the first connection to the worktree's port,
// removes after the idle period and replaces after a migration change
// once its clients are gone; nothing is ever built on the shared
// server, and a teardown removes the server without touching it.
func TestPrivateServerServesALinkedWorktreesTestDatabasesOnDemand(t *testing.T) {
	r := newPrivateRepo(t)
	a := r.addWorktree(t, "a")
	b := r.addWorktree(t, "b")
	assertPatched(t, a)
	assertPatched(t, b)

	if err := daemon.SetUpWorktree(r.ctx, r.state, r.root, a.path, r.env, false); err != nil {
		t.Fatalf("set up a: %v", err)
	}
	if _, running := r.served(t, a); running {
		t.Fatal("setting the worktree up started its private server; only a connection may")
	}
	started := time.Now()
	query(t, a.addr, privateServedDB, func(c *sql.Conn) {
		if n := countRowsOn(t, c, "products"); n != 3 {
			t.Fatalf("products = %d, want the 3 seeded rows", n)
		}
		if _, err := c.ExecContext(r.ctx, "INSERT INTO products (name, price) VALUES ('written in the first session', 1)"); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("first connection to a set-up worktree served after %s", time.Since(started))
	assertPrivateDatabases(t, a.addr, []string{"products", "orders"})
	srvA, ok := r.served(t, a)
	if !ok {
		t.Fatal("no private server recorded for a after its first connection")
	}
	assertNothingShared(t)

	started = time.Now()
	query(t, b.addr, privateServedDB, func(c *sql.Conn) {
		if n := countRowsOn(t, c, "products"); n != 3 {
			t.Fatalf("products in b = %d, want 3: a's row must not reach another worktree", n)
		}
	})
	t.Logf("first connection to a dormant worktree served after %s (setup included)", time.Since(started))
	if setUp, err := r.st.WorktreeSetUp(r.ctx, b.id); err != nil || !setUp {
		t.Fatalf("the first connection did not set the dormant worktree up: %v, %v", setUp, err)
	}
	srvB, ok := r.served(t, b)
	if !ok || srvB.Container == srvA.Container || srvB.Datadir == srvA.Datadir {
		t.Fatalf("b is served by %+v; want its own server next to a's %+v", srvB, srvA)
	}

	r.awaitRetired(t, srvA)
	query(t, a.addr, privateServedDB, func(c *sql.Conn) {
		if n := countRowsOn(t, c, "products"); n != 3 {
			t.Fatalf("products after the idle restart = %d, want 3: every activation starts from the template", n)
		}
	})

	db := openMySQL(t, a.addr, privateServedDB)
	held, err := db.Conn(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	staleSrv, _ := r.served(t, a)
	editMigration(t, a.path)
	if err := daemon.FinalizeWorktreeForWatch(r.ctx, r.state, r.root, a.path, "mysql", r.env); err != nil {
		t.Fatalf("re-prepare after the migration change: %v", err)
	}
	if n := eventCount(t, r, a.id, store.EvtEphemeralStale); n != 1 {
		t.Fatalf("%d ephemeral:stale events; want one while a client holds the old server", n)
	}
	if tableExistsOn(t, held, "shipments") {
		t.Fatal("the connected client's server changed schema under it")
	}
	_ = held.Close()
	_ = db.Close()
	r.awaitRetired(t, staleSrv)
	query(t, a.addr, privateServedDB, func(c *sql.Conn) {
		if !tableExistsOn(t, c, "shipments") {
			t.Fatal("the server started after the migration change lacks the new table")
		}
	})
	assertNothingShared(t)

	srvB, _ = r.served(t, b)
	if err := daemon.TeardownWorktree(r.ctx, r.state, r.root, b.path, true, r.env); err != nil {
		t.Fatalf("teardown b: %v", err)
	}
	if stuck := r.state.WaitEngineCleanupsDrained(r.ctx); len(stuck) > 0 {
		t.Fatalf("engine cleanups still running: %v", stuck)
	}
	if srvB.Container != "" && (containerExists(srvB.Container) || datadirExists(srvB.Datadir)) {
		t.Fatalf("b's private server %s survived its teardown", srvB.Container)
	}
	if n := eventCount(t, r, b.id, store.EvtDBDrop); n != 0 {
		t.Fatalf("b's teardown dropped %d namespaces; a private store has nothing on the shared server", n)
	}
	assertNothingShared(t)
}

// TestNoPrivateServerSurvivesADaemonRestart: what a previous daemon
// left running is removed at start, and the next connection to the
// worktree's port starts a fresh server.
func TestNoPrivateServerSurvivesADaemonRestart(t *testing.T) {
	r := newPrivateRepo(t)
	a := r.addWorktree(t, "a")
	query(t, a.addr, privateServedDB, func(*sql.Conn) {})
	left, ok := r.served(t, a)
	if !ok {
		t.Fatal("no private server recorded after the first connection")
	}
	restarted := daemon.NewState(r.ctx, r.st, config.DefaultLifecycleSlots)
	daemon.SweepPrivateServers(r.ctx, restarted)
	if containerExists(left.Container) || datadirExists(left.Datadir) {
		t.Fatalf("the previous daemon's server %s survived the sweep", left.Container)
	}
	if names, err := ephemeral.Containers(r.ctx, "docker"); err != nil || len(names) != 0 {
		t.Fatalf("containers labelled %s after the sweep: %v (err %v)", ephemeral.Label, names, err)
	}
	if _, ok := r.served(t, a); ok {
		t.Fatal("the sweep left the previous daemon's server recorded")
	}

	if err := r.state.ClosePrivateServers(r.ctx); err != nil {
		t.Fatal(err)
	}
	wts, err := r.st.ListActiveWorktrees(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.StartWorktreeWatchers(r.ctx, restarted, wts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.ClosePrivateServers(context.Background()) })
	query(t, a.addr, privateServedDB, func(c *sql.Conn) {
		if n := countRowsOn(t, c, "products"); n != 3 {
			t.Fatalf("products = %d after the restart, want 3", n)
		}
	})
}

// TestTheCatchUpCleanupDropsTheOldSharedCopiesOnce: the shared-server
// copies a catch-up built for a worktree before private servers are
// dropped at the first start, and never looked for again.
func TestTheCatchUpCleanupDropsTheOldSharedCopiesOnce(t *testing.T) {
	r := newPrivateRepo(t)
	a := r.addWorktree(t, "a")
	row, err := r.st.LookupActiveWorktreeByPath(r.ctx, a.path)
	if err != nil {
		t.Fatal(err)
	}
	source := privateStorePrefix + row.Slug
	clones := []string{source + "_test_1", source + "_test_2"}
	shared := openMySQL(t, sharedAddr, "")
	defer func() { _ = shared.Close() }()
	for _, name := range append([]string{source}, clones...) {
		if _, err := shared.Exec("CREATE DATABASE `" + name + "`"); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.st.RecordTestClones(r.ctx, store.CloneOwner{Engine: "mysql", Source: source}, clones); err != nil {
		t.Fatal(err)
	}
	if err := r.st.SetTemplateBuilt(r.ctx, a.id, source, "mysql", "", store.TemplateBuilt{Fingerprint: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.DB.ExecContext(r.ctx, "INSERT INTO catch_up_cleanup (worktree_id) VALUES (?)", a.id); err != nil {
		t.Fatal(err)
	}

	daemon.DropCatchUpCopies(r.ctx, r.state)
	assertNothingShared(t)
	if _, built, err := r.st.GetTemplateBuilt(r.ctx, a.id, source, "mysql", ""); err != nil || built {
		t.Fatalf("the built-at fingerprint survived the cleanup: %v, %v", built, err)
	}
	if n := eventCount(t, r, a.id, store.EvtDBDrop); n != 1 {
		t.Fatalf("%d db:drop events, want one", n)
	}
	if queued, err := r.st.CatchUpCleanups(r.ctx); err != nil || len(queued) != 0 {
		t.Fatalf("still queued after a successful cleanup: %v (err %v)", queued, err)
	}

	if _, err := shared.Exec("CREATE DATABASE `" + source + "`"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = shared.Exec("DROP DATABASE IF EXISTS `" + source + "`") })
	daemon.DropCatchUpCopies(r.ctx, r.state)
	if n := eventCount(t, r, a.id, store.EvtDBDrop); n != 1 {
		t.Fatalf("the cleanup ran again: %d db:drop events", n)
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
