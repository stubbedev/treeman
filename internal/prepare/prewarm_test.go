package prepare

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/stubbedev/treeman/internal/db/engineconn"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

// copyClaimConn is a spare-capable Conn whose claims leave the spare in
// place, so only the restorer's slot allocator can keep claims distinct
// and bounded.
type copyClaimConn struct {
	engineconn.Conn // unused methods panic via the nil embed
	mu              sync.Mutex
	claimed         map[string]int // spare → times claimed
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
	engineconn.Conn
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
