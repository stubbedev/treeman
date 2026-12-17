package ports

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/store"
)

func openStore(t *testing.T) (*store.Store, int64, int64) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, "/repos/test", "test")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, "/repos/test/.worktrees/x", "x", "feature/x")
	if err != nil {
		t.Fatal(err)
	}
	return st, repoID, wtID
}

// pickFreePort asks the kernel for a usable port, then closes the
// listener so the port returns to the free pool. Used to seed test
// ranges with values that won't fight a real service for the bind.
func pickFreePort(t *testing.T) uint16 {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	_, p, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	return uint16(n) //nolint:gosec // n parsed from a live TCP listener addr; always a valid 0-65535 port
}

// TestPortFreeForeignHeldImmediate pins the deterministic-failure
// fast path (#43): a port held by a live listener must be reported
// not-free on the first probe — no burning the 100 ms ProbeTimeout
// per candidate in allocateOne's range scan.
func TestPortFreeForeignHeldImmediate(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener addr is %T, want *net.TCPAddr", l.Addr())
	}
	port := uint16(addr.Port) //nolint:gosec // port from a live listener addr

	start := time.Now()
	if portFree(context.Background(), port) {
		t.Fatal("foreign-held port reported free")
	}
	if el := time.Since(start); el > 10*time.Millisecond {
		t.Errorf("portFree took %v on a held port; want immediate refusal", el)
	}
}

func TestAllocateAssignsPortsInOrder(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID := openStore(t)
	a := pickFreePort(t)
	b := pickFreePort(t)
	cfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"alpha": {Range: config.PortRange{Min: a, Max: a}},
			"beta":  {Range: config.PortRange{Min: b, Max: b}},
		},
	}
	allocs, err := New().Allocate(ctx, st, cfg, repoID, wtID)
	if err != nil {
		t.Fatal(err)
	}
	if len(allocs) != 2 {
		t.Fatalf("expected 2 allocs, got %d", len(allocs))
	}
	if allocs[0].Name != "alpha" || allocs[1].Name != "beta" {
		t.Errorf("expected alphabetical order, got %+v", allocs)
	}
	if allocs[0].Port != a || allocs[1].Port != b {
		t.Errorf("unexpected port assignment: %+v (want alpha=%d beta=%d)", allocs, a, b)
	}
}

func TestAllocateSkipsHeldPortAndPicksNext(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID := openStore(t)

	// Bind a port for the lifetime of the test so the listen probe
	// rejects it; the allocator should fall through to the next slot.
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	_, p, _ := net.SplitHostPort(l.Addr().String())
	pn, _ := strconv.Atoi(p)
	held := uint16(pn) //nolint:gosec // pn parsed from a live TCP listener addr; always a valid 0-65535 port
	next := pickFreePort(t)
	cfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"octane": {Range: config.PortRange{Min: held, Max: max16(held, next)}},
		},
	}
	if next <= held {
		t.Skipf("test prerequisite: free probe (%d) must be above held (%d)", next, held)
	}
	allocs, err := New().Allocate(ctx, st, cfg, repoID, wtID)
	if err != nil {
		t.Fatal(err)
	}
	if len(allocs) != 1 || allocs[0].Port == held {
		t.Fatalf("expected allocator to skip held port %d, got %+v", held, allocs)
	}
}

func TestAllocateExhaustsRange(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID := openStore(t)

	// Pick a free port, then bind it for the duration so no port in
	// the single-port range is bindable. allocateOne should report
	// ErrExhausted.
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	_, p, _ := net.SplitHostPort(l.Addr().String())
	pn, _ := strconv.Atoi(p)
	port := uint16(pn) //nolint:gosec // pn parsed from a live TCP listener addr; always a valid 0-65535 port
	cfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"only": {Range: config.PortRange{Min: port, Max: port}},
		},
	}
	_, err = New().Allocate(ctx, st, cfg, repoID, wtID)
	if !errors.Is(err, ErrExhausted) {
		t.Fatalf("want ErrExhausted, got %v", err)
	}
}

// TestAllocateReleasesEarlierSlotsOnLaterFailure locks the cleanup
// contract: when allocation succeeds for one slot but a later slot
// exhausts its range, the earlier slot's row MUST be released so the
// worktree doesn't end up half-populated. Without this rollback, a
// `wt create` that fails midway leaves stale rows that permanently
// shrink the pool of allocatable ports.
func TestAllocateReleasesEarlierSlotsOnLaterFailure(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID := openStore(t)

	// alpha: a single free port — succeeds.
	// beta:  a single port we hold for the test duration — exhausts.
	a := pickFreePort(t)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	_, p, _ := net.SplitHostPort(l.Addr().String())
	pn, _ := strconv.Atoi(p)
	held := uint16(pn) //nolint:gosec // pn parsed from a live TCP listener addr; always a valid 0-65535 port
	if held == a {
		t.Skipf("test prerequisite: free port (%d) collided with held port (%d)", a, held)
	}

	cfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"alpha": {Range: config.PortRange{Min: a, Max: a}},
			"beta":  {Range: config.PortRange{Min: held, Max: held}},
		},
	}
	if _, err := New().Allocate(ctx, st, cfg, repoID, wtID); !errors.Is(err, ErrExhausted) {
		t.Fatalf("want ErrExhausted from beta, got %v", err)
	}

	// alpha's row must NOT remain — otherwise the next retry leaks a
	// permanently-allocated port.
	leftover, err := st.LoadWorktreePorts(ctx, wtID)
	if err != nil {
		t.Fatal(err)
	}
	if len(leftover) != 0 {
		t.Fatalf("mid-allocation failure must release earlier slots; leftover=%v", leftover)
	}
}

// TestAllocateIsIdempotent pins the contract FinalizeWorktree relies
// on: re-running Allocate keeps already-held slots untouched and fills
// only newly-declared ones. Without this the daemon finalize path would
// fail on every CLI-created worktree (slot already held) or never fill
// ports for an external `git worktree add`.
func TestAllocateIsIdempotent(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID := openStore(t)
	a := pickFreePort(t)
	cfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"alpha": {Range: config.PortRange{Min: a, Max: a}},
		},
	}
	first, err := New().Allocate(ctx, st, cfg, repoID, wtID)
	if err != nil {
		t.Fatal(err)
	}
	// Second call, same config: no error, same port, no extra row.
	second, err := New().Allocate(ctx, st, cfg, repoID, wtID)
	if err != nil {
		t.Fatalf("re-allocate should be a no-op, got %v", err)
	}
	if len(second) != 1 || second[0].Port != first[0].Port {
		t.Fatalf("re-allocate changed alpha: first=%+v second=%+v", first, second)
	}

	// Now a new slot appears in config — Allocate fills it without
	// disturbing alpha.
	b := pickFreePort(t)
	if b == a {
		t.Skipf("test prerequisite: distinct free ports (a=%d b=%d)", a, b)
	}
	cfg.Ports["beta"] = config.PortSpec{Range: config.PortRange{Min: b, Max: b}}
	third, err := New().Allocate(ctx, st, cfg, repoID, wtID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]uint16{}
	for _, al := range third {
		got[al.Name] = al.Port
	}
	if got["alpha"] != a || got["beta"] != b {
		t.Fatalf("expected alpha=%d beta=%d, got %+v", a, b, got)
	}
}

// TestAllocateReusesSlotWonByConcurrentPass is the regression guard for
// the `wt create` failure:
//
//	worktree_create: port allocation: allocate port "octane": allocate
//	worktree port: worktree N already holds slot "octane" (port=8005)
//
// Two allocate passes run for the same worktree — the synchronous create
// handler and the detached FinalizeWorktree. When they race, both read the
// slot as unassigned, both probe the same free port, and both INSERT. The
// loser's insert hits the (worktree_id, name) unique index. That used to
// surface as a fatal error; it must instead reuse the port the winner
// recorded so the create succeeds.
//
// allocateOne is exercised directly (white-box) because Allocate's
// up-front LoadWorktreePorts pre-check skips the insert entirely once the
// row exists — the conflict only fires when the row lands AFTER the
// pre-check, which a pre-seeded row reproduces deterministically.
func TestAllocateReusesSlotWonByConcurrentPass(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID := openStore(t)

	// Simulate the winning pass: octane already on record for this wt.
	won := pickFreePort(t)
	if err := st.AllocateWorktreePort(ctx, repoID, wtID, "octane", won); err != nil {
		t.Fatal(err)
	}

	// The losing pass walks the range and tries to insert — must reuse.
	spec := config.PortSpec{Range: config.PortRange{Min: won, Max: max16(won, won+8)}}
	port, reused, err := allocateOne(ctx, st, repoID, wtID, "octane", spec)
	if err != nil {
		t.Fatalf("concurrent same-worktree alloc must not fail, got %v", err)
	}
	if !reused {
		t.Fatalf("expected reused=true for slot won by concurrent pass")
	}
	if port != won {
		t.Fatalf("expected reuse of recorded port %d, got %d", won, port)
	}

	// Exactly one octane row survives — no duplicate, no leaked port.
	held, err := st.LoadWorktreePorts(ctx, wtID)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || held["octane"] != won {
		t.Fatalf("expected single octane=%d row, got %v", won, held)
	}
}

func max16(a, b uint16) uint16 {
	if a > b {
		return a
	}
	return b
}

func twoFreePorts(t *testing.T) (uint16, uint16) {
	t.Helper()
	first, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	second, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()
	a, ok := first.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener addr %T is not TCP", first.Addr())
	}
	b, ok := second.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener addr %T is not TCP", second.Addr())
	}
	return uint16(a.Port), uint16(b.Port) //nolint:gosec // ports from live TCP listeners are 0-65535
}

func TestMainWorktreeGetsDeclaredMainPortsOnly(t *testing.T) {
	ctx := context.Background()
	st, repoID, _ := openStore(t)
	mainID, err := st.EnsureMainWorktree(ctx, repoID, "/repos/test", "main_test", "main")
	if err != nil {
		t.Fatal(err)
	}
	first, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	firstAddr, ok := first.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener addr %T is not TCP", first.Addr())
	}
	a := uint16(firstAddr.Port) //nolint:gosec // port from a live TCP listener
	b := pickFreePort(t)
	cfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"assets": {Range: config.PortRange{Min: 1, Max: 1}},
			"web":    {Range: config.PortRange{Min: 1, Max: 1}, Main: a},
			"ws":     {Range: config.PortRange{Min: 1, Max: 1}, Main: b},
		},
	}
	allocs, err := New().Allocate(ctx, st, cfg, repoID, mainID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]uint16{}
	for _, al := range allocs {
		got[al.Name] = al.Port
	}
	if len(allocs) != 2 || got["web"] != a || got["ws"] != b {
		t.Fatalf("main allocations = %+v, want web=%d ws=%d without assets", allocs, a, b)
	}
	rows, err := st.LoadWorktreePorts(ctx, mainID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows["web"] != a || rows["ws"] != b {
		t.Fatalf("main port rows = %v, want web=%d ws=%d", rows, a, b)
	}
	if _, ok := rows["assets"]; ok {
		t.Fatal("a slot without main must yield no row")
	}
}

func TestLinkedWorktreeIsNeverAllocatedAReposMainPort(t *testing.T) {
	ctx := context.Background()
	st, repoID, linkedID := openStore(t)
	mainID, err := st.EnsureMainWorktree(ctx, repoID, "/repos/test", "main_test", "main")
	if err != nil {
		t.Fatal(err)
	}
	port := pickFreePort(t)
	mainCfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"web": {Range: config.PortRange{Min: 1, Max: 1}, Main: port},
		},
	}
	if _, err := New().Allocate(ctx, st, mainCfg, repoID, mainID); err != nil {
		t.Fatal(err)
	}
	linkedCfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"web": {Range: config.PortRange{Min: port, Max: port}},
		},
	}
	if _, err := New().Allocate(ctx, st, linkedCfg, repoID, linkedID); !errors.Is(err, ErrExhausted) {
		t.Fatalf("linked worktree allocation = %v, want ErrExhausted for the main port", err)
	}
	otherRepoID, err := st.EnsureRepo(ctx, "/repos/other", "other")
	if err != nil {
		t.Fatal(err)
	}
	otherWtID, err := st.EnsureWorktree(ctx, otherRepoID, "/repos/other/.worktrees/x", "x", "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New().Allocate(ctx, st, linkedCfg, otherRepoID, otherWtID); !errors.Is(err, ErrExhausted) {
		t.Fatalf("another repo's linked worktree allocation = %v, want ErrExhausted for the main port", err)
	}
}

func TestSyncMainUpdatesAndReleasesMainPorts(t *testing.T) {
	ctx := context.Background()
	st, repoID, _ := openStore(t)
	mainID, err := st.EnsureMainWorktree(ctx, repoID, "/repos/test", "main_test", "main")
	if err != nil {
		t.Fatal(err)
	}
	oldPort, newPort := twoFreePorts(t)
	cfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"web": {Range: config.PortRange{Min: 1, Max: 1}, Main: oldPort},
		},
	}
	if _, err := New().Allocate(ctx, st, cfg, repoID, mainID); err != nil {
		t.Fatal(err)
	}
	cfg.Ports["web"] = config.PortSpec{Range: config.PortRange{Min: 1, Max: 1}, Main: newPort}
	if _, err := SyncMain(ctx, st, cfg, repoID, mainID); err != nil {
		t.Fatal(err)
	}
	rows, err := st.LoadWorktreePorts(ctx, mainID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows["web"] != newPort {
		t.Fatalf("main port rows after change = %v, want web=%d", rows, newPort)
	}
	held, err := st.ListHeldPorts(ctx, oldPort, oldPort)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 0 {
		t.Fatalf("old main port %d is still held: %v", oldPort, held)
	}
	cfg.Ports["web"] = config.PortSpec{Range: config.PortRange{Min: 1, Max: 1}}
	if _, err := SyncMain(ctx, st, cfg, repoID, mainID); err != nil {
		t.Fatal(err)
	}
	rows, err = st.LoadWorktreePorts(ctx, mainID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows after removing main = %v, want none", rows)
	}
}
