package prepare

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engine_conn"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

// copyClaimConn is a spare-capable Conn whose claims leave the spare in
// place, so only the restorer's slot allocator can keep claims distinct
// and bounded.
type copyClaimConn struct {
	engine_conn.Conn // unused methods panic via the nil embed
	mu               sync.Mutex
	claimed          map[string]int // spare → times claimed
}

func (c *copyClaimConn) DropSnapshot(context.Context, string) error { return nil }

func (c *copyClaimConn) CreateSnapshot(context.Context, string, string) error { return nil }

func (c *copyClaimConn) ClaimSpare(_ context.Context, _, spare, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claimed[spare]++
	return nil
}

// TestSpareClaimRestoreDistinctBoundedSlots pins the pool contract for
// one prepare's concurrent restores (source + fanout clones): each
// spare is claimed at most once and a pool of N covers at most N
// restores — the rest fall back to the plain restore — even when a
// claim leaves the spare in place.
func TestSpareClaimRestoreDistinctBoundedSlots(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	conn := &copyClaimConn{claimed: map[string]int{}}
	se := spareEngineFromConn("mysql", conn)
	var plainMu sync.Mutex
	plain := 0
	restore := spareClaimRestore(se, st, 0, 0, 2, func(context.Context, string, string) error {
		plainMu.Lock()
		plain++
		plainMu.Unlock()
		return nil
	})

	const restores = 5
	var wg sync.WaitGroup
	for i := range restores {
		wg.Go(func() {
			if err := restore(ctx, "_tm_tpl", "target_"+strconv.Itoa(i)); err != nil {
				t.Errorf("restore: %v", err)
			}
		})
	}
	wg.Wait()

	for slot := 1; slot <= 2; slot++ {
		if n := conn.claimed[snapshot.SpareName("_tm_tpl", slot)]; n != 1 {
			t.Errorf("spare slot %d claimed %d times, want exactly 1", slot, n)
		}
	}
	if len(conn.claimed) != 2 {
		t.Errorf("claimed spares = %v, want only the 2 pool slots", conn.claimed)
	}
	if plain != restores-2 {
		t.Errorf("plain restores = %d, want %d (restores beyond the pool fall back)", plain, restores-2)
	}
}

type replenishConn struct {
	engine_conn.Conn
	mu         sync.Mutex
	probeErr   map[string]error
	spareErr   error
	spares     map[string]bool
	createErr  map[string]error
	created    []string
	createSeen []string
	dropped    []string
}

func (c *replenishConn) Exists(_ context.Context, name string) (bool, error) {
	if err := c.probeErr[name]; err != nil {
		return false, err
	}
	return name == "tpl", nil
}

func (c *replenishConn) ExistingNames(_ context.Context, names []string) ([]string, error) {
	if c.spareErr != nil {
		return nil, c.spareErr
	}
	var out []string
	for _, n := range names {
		if c.spares[n] {
			out = append(out, n)
		}
	}
	return out, nil
}

func (c *replenishConn) CreateSnapshot(ctx context.Context, _, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.createSeen = append(c.createSeen, name)
	if err := c.createErr[name]; err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.created = append(c.created, name)
	return nil
}

func (c *replenishConn) DropSnapshot(_ context.Context, name string) error {
	c.dropped = append(c.dropped, name)
	return nil
}

func TestReplenishSparesFillsMissingSlotsReapsExtrasAndKeepsGoingPastAFailedRestore(t *testing.T) {
	ctx := context.Background()
	present := snapshot.SpareName("tpl", 2)
	restoreFail := snapshot.SpareName("tpl", 1)
	extra := snapshot.SpareName("tpl", 6)
	conn := &replenishConn{
		spares:    map[string]bool{present: true, extra: true},
		createErr: map[string]error{restoreFail: errors.New("disk full")},
	}
	se := &spareEngine{engine: "postgres", conn: conn, creator: conn}
	got := replenishSpares(ctx, se, "tpl", 4)
	if got != 2 {
		t.Fatalf("created %d spares (%v), want 2: slot 1 fails, slot 2 exists, slots 3 and 4 succeed", got, conn.created)
	}
	for _, name := range conn.createSeen {
		if name == present {
			t.Errorf("restored %s although it already exists", name)
		}
	}
	if len(conn.dropped) != 1 || conn.dropped[0] != extra {
		t.Errorf("reaped %v; want only the slot beyond the pool, %s", conn.dropped, extra)
	}

	blind := &replenishConn{spareErr: errors.New("probe down")}
	if got := replenishSpares(ctx, &spareEngine{engine: "postgres", conn: blind, creator: blind}, "tpl", 2); got != 0 ||
		len(blind.createSeen) != 0 {
		t.Fatalf("spares that could not be probed still got %d restores (%v)", got, blind.createSeen)
	}

	dead := &replenishConn{probeErr: map[string]error{"tpl": errors.New("template probe down")}}
	if got := replenishSpares(
		ctx,
		&spareEngine{engine: "postgres", conn: dead, creator: dead},
		"tpl",
		2,
	); got != 0 ||
		len(dead.createSeen) != 0 {
		t.Fatalf("an unprobeable template still got %d spares (%v)", got, dead.createSeen)
	}
}

type poolConn struct {
	engine_conn.Conn
	mu       sync.Mutex
	template string
	spares   map[string]bool
}

func newPoolConn(template string) *poolConn {
	return &poolConn{template: template, spares: map[string]bool{}}
}

func (c *poolConn) Exists(_ context.Context, name string) (bool, error) {
	return name == c.template, nil
}

func (c *poolConn) ExistingNames(_ context.Context, names []string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, n := range names {
		if c.spares[n] {
			out = append(out, n)
		}
	}
	return out, nil
}

func (c *poolConn) CreateSnapshot(_ context.Context, _, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spares[name] = true
	return nil
}

func (c *poolConn) DropSnapshot(_ context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.spares, name)
	return nil
}

func (c *poolConn) ClaimSpare(_ context.Context, _, spare, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.spares[spare] {
		return errors.New("no such spare " + spare)
	}
	delete(c.spares, spare)
	return nil
}

func (c *poolConn) Close() error { return nil }

func (c *poolConn) spareCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.spares)
}

type dialLog struct {
	mu    sync.Mutex
	names []string
}

func (l *dialLog) connectTo(conns map[string]*poolConn) connectFunc {
	return func(_ context.Context, _ *config.Config, _ engine.Family, name string) (engine_conn.Conn, bool, error) {
		l.mu.Lock()
		l.names = append(l.names, name)
		l.mu.Unlock()
		conn, ok := conns[name]
		if !ok {
			return nil, false, nil
		}
		return conn, true, nil
	}
}

func (l *dialLog) dialed() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.names)
}

func replenishOnStore(t *testing.T, dbPath string, job prewarmJob, connect connectFunc) {
	t.Helper()
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	spawnPrewarm(&config.Config{}, st, job, connect)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSpawnPrewarmBuildsSparesOnTheStoresNamedConnection(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "t.db")
	const template = "_tm_tpl_named"
	secondary := newPoolConn(template)
	primary := newPoolConn(template)
	var dials dialLog
	connect := dials.connectTo(map[string]*poolConn{"": primary, "secondary": secondary})
	d := config.StoreConfig{Engine: "postgres", Connection: "secondary", Prewarm: 2}
	job := prewarmJob{
		engine:      d.Engine,
		connection:  d.Connection,
		fingerprint: "fp-named-connection",
		template:    template,
		pool:        d.Prewarm,
	}

	replenishOnStore(t, dbPath, job, connect)

	if n := secondary.spareCount(); n != 2 {
		t.Fatalf("secondary holds %d spares, want 2", n)
	}
	if n := primary.spareCount(); n != 0 {
		t.Fatalf("default connection holds %d spares, want none", n)
	}
	if got := dials.dialed(); !slices.Equal(got, []string{"secondary"}) {
		t.Fatalf("dialed %q, want only the store's connection", got)
	}

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	plain := func(context.Context, string, string) error {
		return errors.New("plain restore used although a spare was ready")
	}
	if err := restoreFor(d.Engine, secondary, plain, st, 0, 0, d)(ctx, template, "app_next"); err != nil {
		t.Fatalf("claim on the named connection: %v", err)
	}
	evs, err := st.QueryEvents(ctx, store.EventFilter{EventTypes: []string{store.EvtSnapshotsPrewarmClaim}})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 {
		t.Fatalf("got %d prewarm claim events, want 1", len(evs))
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if n := secondary.spareCount(); n != 1 {
		t.Fatalf("secondary holds %d spares after the claim, want 1", n)
	}

	replenishOnStore(t, dbPath, job, connect)

	if n := secondary.spareCount(); n != 2 {
		t.Fatalf("secondary holds %d spares after the top-up, want 2", n)
	}
	if n := primary.spareCount(); n != 0 {
		t.Fatalf("default connection holds %d spares after the top-up, want none", n)
	}
}

func TestSpawnPrewarmOnNamedConnectionNeedsNoDefaultBlock(t *testing.T) {
	const template = "_tm_tpl_nodefault"
	secondary := newPoolConn(template)
	var dials dialLog
	replenishOnStore(t, filepath.Join(t.TempDir(), "t.db"), prewarmJob{
		engine:      "mysql",
		connection:  "secondary",
		fingerprint: "fp-no-default",
		template:    template,
		pool:        2,
	}, dials.connectTo(map[string]*poolConn{"secondary": secondary}))

	if got := dials.dialed(); !slices.Equal(got, []string{"secondary"}) {
		t.Fatalf("dialed %q, want only the store's connection", got)
	}
	if n := secondary.spareCount(); n != 2 {
		t.Fatalf("secondary holds %d spares, want 2", n)
	}
}

func TestPrewarmInFlightKeysOnConnectionAndFingerprint(t *testing.T) {
	const fingerprint = "fp-shared-across-servers"
	held := prewarmKey{connection: "a", fingerprint: fingerprint}
	prewarmInFlight.Store(held, struct{}{})
	defer prewarmInFlight.Delete(held)

	const template = "_tm_tpl_shared"
	b := newPoolConn(template)
	var dials dialLog
	connect := dials.connectTo(map[string]*poolConn{"a": newPoolConn(template), "b": b})
	dbPath := filepath.Join(t.TempDir(), "t.db")
	for _, connection := range []string{"a", "b"} {
		replenishOnStore(t, dbPath, prewarmJob{
			engine:      "postgres",
			connection:  connection,
			fingerprint: fingerprint,
			template:    template,
			pool:        1,
		}, connect)
	}

	if got := dials.dialed(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("dialed %q; a busy pool on one server must not block the same fingerprint on another", got)
	}
	if n := b.spareCount(); n != 1 {
		t.Fatalf("server b holds %d spares, want 1", n)
	}
}

func TestConnectionPathNamesTheDialledBlock(t *testing.T) {
	if got := connectionPath(engine.FamilyPostgres, ""); got != "connections.postgres" {
		t.Errorf("default block = %q", got)
	}
	if got := connectionPath(engine.FamilyPostgres, "secondary"); got != "connections.postgres.secondary" {
		t.Errorf("named block = %q", got)
	}
}
