package prepare

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/adapter"
	"github.com/stubbedev/treeman/internal/db/engine_conn"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

// countingConn is a fake engine_conn.Conn that counts dials at the
// connect-func level (the pool, not the conn, is under test) and
// records every dropped name.
type countingConn struct {
	dropped *[]string
}

func (c countingConn) Close() error                                  { return nil }
func (c countingConn) EngineVersion(context.Context) (string, error) { return "", nil }
func (c countingConn) Exists(context.Context, string) (bool, error)  { return false, nil }
func (c countingConn) DropMatching(_ context.Context, n string) (int, error) {
	*c.dropped = append(*c.dropped, n)
	return 1, nil
}
func (c countingConn) DropSnapshot(context.Context, string) error { return nil }
func (c countingConn) DropDatabases(_ context.Context, names []string, _ adapter.Gate) ([]string, error) {
	*c.dropped = append(*c.dropped, names...)
	return names, nil
}

func (c countingConn) ListMatching(context.Context, string) ([]string, error) {
	return nil, nil
}
func (c countingConn) SizeKB(context.Context, string) (int64, error) { return 0, nil }

func runBatchTeardown(
	ctx context.Context,
	cfg *config.Config,
	slugs []string,
	repoID int64,
	st *store.Store,
	connect connectFunc,
) (int, error) {
	targets := make([]batchSlug, 0, len(slugs))
	for _, sl := range slugs {
		targets = append(targets, batchSlug{slug: sl, desc: "teardown slug " + sl})
	}
	return newBatchTeardown(cfg, repoID, 0, "", st, connect, nil).run(ctx, targets)
}

// TestBatchTeardownReusesConnections pins the #88 contract: a batch teardown
// over N slugs dials each engine family at most once, still renders
// and drops every slug's namespaces, and counts successful slugs.
func TestBatchTeardownReusesConnections(t *testing.T) {
	cfg := &config.Config{
		Stores: map[string]config.StoreConfig{
			"mysql":    {Engine: "mysql", Name: "app_{slug}"},
			"postgres": {Engine: "postgres", Name: "app_{slug}"},
		},
	}
	// Both engines count as configured: engine_conn.Configured is
	// still consulted, so force it by declaring connections.
	cfg.Connections.Mysql = &config.MysqlConn{Host: "127.0.0.1", Port: 3306}
	cfg.Connections.Postgres = &config.PostgresConn{Host: "127.0.0.1", Port: 5432}

	var dials atomic.Int64
	dropped := &[]string{}
	fakeConnect := func(context.Context, *config.Config, engine.Family, string) (engine_conn.Conn, bool, error) {
		dials.Add(1)
		return countingConn{dropped: dropped}, true, nil
	}

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(context.Background(), "/repo", "repo")

	slugs := []string{"app_alpha", "app_beta", "app_gamma"}
	purged, err := runBatchTeardown(context.Background(), cfg, slugs, repoID, st, fakeConnect)
	if err != nil {
		t.Fatalf("batch teardown: %v", err)
	}

	if purged != len(slugs) {
		t.Errorf("purged = %d, want %d", purged, len(slugs))
	}
	if got := dials.Load(); got != 2 {
		t.Errorf("dials = %d, want 2 (one per engine family, not per slug)", got)
	}
	if len(*dropped) != 2*len(slugs) {
		t.Errorf("drops = %d, want %d (every slug x every engine)", len(*dropped), 2*len(slugs))
	}
	for _, sl := range slugs {
		want, err := template.Render("app_{slug}", template.FromSlug(slug.Slug{Value: sl}, slug.DefaultRedisDBRange()))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, d := range *dropped {
			if d == want {
				n++
			}
		}
		if n != 2 {
			t.Errorf("target %q dropped %d times, want 2 (mysql + postgres); drops: %v", want, n, *dropped)
		}
	}
}

// TestBatchTeardownFailureIsolation pins that one slug's
// connect/drop failure skips that slug without stranding the rest.
func TestBatchTeardownFailureIsolation(t *testing.T) {
	// Unconfigured engines (no connections block entry) are skipped,
	// not failed: redis has no connection here, so only the mysql drop
	// should happen per slug.
	cfg := &config.Config{
		Stores: map[string]config.StoreConfig{
			"mysql": {Engine: "mysql", Name: "app_{slug}"},
			"redis": {Engine: "redis"},
		},
		Connections: config.ConnectionsConfig{Mysql: &config.MysqlConn{Host: "127.0.0.1", Port: 3306}},
	}
	dropped := &[]string{}
	fakeConnect := func(context.Context, *config.Config, engine.Family, string) (engine_conn.Conn, bool, error) {
		return countingConn{dropped: dropped}, true, nil
	}

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	purged, err := runBatchTeardown(context.Background(), cfg, []string{"app_a", "app_b"}, 1, st, fakeConnect)
	if err != nil {
		t.Fatalf("batch teardown with unconfigured redis: %v", err)
	}
	if purged != 2 {
		t.Errorf("unconfigured redis must be skipped, not fail: purged = %d, want 2", purged)
	}
	if len(*dropped) != 2 {
		t.Errorf("drops = %d, want 2", len(*dropped))
	}
}

func TestBatchTeardownReportsFailingSlugAndEngine(t *testing.T) {
	cfg := &config.Config{
		Stores:      map[string]config.StoreConfig{"mysql": {Engine: "mysql", Name: "app_{slug}"}},
		Connections: config.ConnectionsConfig{Mysql: &config.MysqlConn{Host: "127.0.0.1", Port: 3306}},
	}
	server := newServer("app_a", "app_b", "app_c")
	fakeConnect := func(context.Context, *config.Config, engine.Family, string) (engine_conn.Conn, bool, error) {
		return failingDropConn{serverConn: server, fail: "app_b"}, true, nil
	}

	purged, err := runBatchTeardown(t.Context(), cfg, []string{"a", "b", "c"}, 1, openPendingStore(t), fakeConnect)
	if purged != 2 {
		t.Errorf("purged = %d, want 2 (a and c; b fails)", purged)
	}
	if err == nil {
		t.Fatal("batch teardown with a failing drop on slug b returned no error")
	}
	for _, want := range []string{"teardown slug b", "stores.mysql (mysql)", "lock wait timeout"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	for _, ok := range []string{"teardown slug a", "teardown slug c"} {
		if strings.Contains(err.Error(), ok) {
			t.Errorf("error %q blames %s, which tore down cleanly", err, ok)
		}
	}
}

func TestBatchTeardownDialsADownEngineOnce(t *testing.T) {
	cfg := &config.Config{
		Stores: map[string]config.StoreConfig{
			"mysql":    {Engine: "mysql", Name: "app_{slug}"},
			"postgres": {Engine: "postgres", Name: "app_{slug}"},
		},
		Connections: config.ConnectionsConfig{
			Mysql:    &config.MysqlConn{Host: "127.0.0.1", Port: 3306},
			Postgres: &config.PostgresConn{Host: "127.0.0.1", Port: 5432},
		},
	}
	errDown := errors.New("connection refused")
	dials := map[engine.Family]int{}
	server := newServer("app_a", "app_b", "app_c")
	fakeConnect := func(_ context.Context, _ *config.Config, fam engine.Family, _ string) (engine_conn.Conn, bool, error) {
		dials[fam]++
		if fam == engine.FamilyMySQL {
			return nil, true, errDown
		}
		return server, true, nil
	}

	slugs := []string{"a", "b", "c"}
	purged, err := runBatchTeardown(t.Context(), cfg, slugs, 1, openPendingStore(t), fakeConnect)
	if purged != 0 {
		t.Errorf("purged = %d, want 0 (mysql is down for every slug)", purged)
	}
	if dials[engine.FamilyMySQL] != 1 || dials[engine.FamilyPostgres] != 1 {
		t.Errorf("dials = %v, want one per engine family even with mysql down", dials)
	}
	if !errors.Is(err, errDown) {
		t.Fatalf("error %v does not wrap the failed connect", err)
	}
	for _, sl := range slugs {
		if want := "teardown slug " + sl + ": stores.mysql (mysql): connect: connection refused"; !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not report %q", err, want)
		}
	}
	if left := server.remaining(); len(left) != 0 {
		t.Errorf("postgres remaining = %v, want every slug dropped despite mysql being down", left)
	}
}
