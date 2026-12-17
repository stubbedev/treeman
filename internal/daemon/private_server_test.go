package daemon

import (
	"context"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/activation"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/store"
)

const testSourceDB = "app_testing_x"

type fakePrivateServer struct {
	target privateServerTarget

	mu          sync.Mutex
	fingerprint string
	ln          net.Listener
	served      store.EphemeralServer
	starts      int
	stops       int
}

func (f *fakePrivateServer) Start(ctx context.Context) (string, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(c, c)
				_ = c.Close()
			}()
		}
	}()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ln = ln
	f.starts++
	f.served = store.EphemeralServer{DBKey: testSourceDB, Container: "c" + strconv.Itoa(f.starts), Fingerprint: f.fingerprint}
	return ln.Addr().String(), nil
}

func (f *fakePrivateServer) Stop(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ln != nil {
		_ = f.ln.Close()
		f.ln = nil
		f.stops++
	}
	f.served = store.EphemeralServer{}
	return nil
}

func (f *fakePrivateServer) Served() store.EphemeralServer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.served
}

func (f *fakePrivateServer) counts() (starts, stops int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts, f.stops
}

type privateFixture struct {
	st       *State
	w        privateWorktree
	cfg      *config.Config
	port     uint16
	mu       sync.Mutex
	backends []*fakePrivateServer
}

func newPrivateFixture(t *testing.T) *privateFixture {
	t.Helper()
	st, cleanup := setup(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	repoID, err := st.Store.EnsureRepo(ctx, "/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, repoID, "/repo/.worktrees/x", "x", "x")
	if err != nil {
		t.Fatal(err)
	}
	port, err := activation.FreePort(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Store.AllocateWorktreePort(ctx, repoID, wtID, "mysql_test", port); err != nil {
		t.Fatal(err)
	}
	f := &privateFixture{
		st:   st,
		w:    privateWorktree{repoPath: "/repo", wtPath: "/repo/.worktrees/x", repoID: repoID, wtID: wtID},
		port: port,
		cfg: &config.Config{
			Ports: map[string]config.PortSpec{"mysql_test": {Range: config.PortRange{Min: port, Max: port}}},
			Stores: map[string]config.StoreConfig{
				"app":  {Engine: "mysql", Name: "app_{slug}"},
				"test": {Engine: "mysql", Name: "app_testing_{slug}", Server: config.ServerPrivate, Port: "mysql_test"},
			},
		},
	}
	st.privateServers = newPrivateServers(ctx, st.Store, f.newBackend, st.IsTeardownInFlight)
	t.Cleanup(func() {
		if err := st.ClosePrivateServers(context.Background()); err != nil {
			t.Errorf("close private servers: %v", err)
		}
	})
	return f
}

func (f *privateFixture) newBackend(_ context.Context, target privateServerTarget) privateBackend {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := &fakePrivateServer{target: target, fingerprint: "fp1"}
	f.backends = append(f.backends, b)
	return b
}

func (f *privateFixture) backend(t *testing.T, i int) *fakePrivateServer {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.backends) {
		t.Fatalf("backend %d was never built; %d were", i, len(f.backends))
	}
	return f.backends[i]
}

func (f *privateFixture) built() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.backends)
}

func (f *privateFixture) addr() string {
	return net.JoinHostPort(prepare.PrivateServerHost, strconv.Itoa(int(f.port)))
}

func dialEcho(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	msg := []byte("ping")
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read the echo through the private server's port: %v", err)
	}
	return c
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func portClosed(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return true
	}
	_ = c.Close()
	return false
}

func TestALinkedWorktreesPrivateServerStartsOnTheFirstConnectionToItsPort(t *testing.T) {
	f := newPrivateFixture(t)
	f.st.privateServers.reconcile(t.Context(), f.w, f.cfg)
	if f.built() != 1 {
		t.Fatalf("built %d backends; want one for the one server: private store", f.built())
	}
	if starts, _ := f.backend(t, 0).counts(); starts != 0 {
		t.Fatalf("the server started %d times before any connection; want 0", starts)
	}
	_ = dialEcho(t, f.addr()).Close()
	if starts, _ := f.backend(t, 0).counts(); starts != 1 {
		t.Fatalf("starts = %d after the first connection; want 1", starts)
	}
	f.st.privateServers.reconcile(t.Context(), f.w, f.cfg)
	if f.built() != 1 {
		t.Fatal("a reconcile with an unchanged config replaced the running server")
	}
}

func TestTheMainCheckoutHasNoPrivateServer(t *testing.T) {
	f := newPrivateFixture(t)
	f.st.privateServers.reconcile(t.Context(), f.w, f.cfg)
	main := f.w
	main.isMain = true
	f.st.privateServers.reconcile(t.Context(), main, f.cfg)
	if !portClosed(f.addr()) {
		t.Fatal("the port still accepts connections after the worktree became the main checkout")
	}
}

func TestAChangedIdlePeriodReplacesTheServerAndARemovedStoreClosesIt(t *testing.T) {
	f := newPrivateFixture(t)
	ctx := t.Context()
	f.st.privateServers.reconcile(ctx, f.w, f.cfg)
	_ = dialEcho(t, f.addr()).Close()
	d := f.cfg.Stores["test"]
	d.Idle = config.Duration(time.Minute)
	f.cfg.Stores["test"] = d
	f.st.privateServers.reconcile(ctx, f.w, f.cfg)
	if _, stops := f.backend(t, 0).counts(); stops != 1 {
		t.Fatalf("the replaced server stopped %d times; want 1", stops)
	}
	_ = dialEcho(t, f.addr()).Close()
	if starts, _ := f.backend(t, 1).counts(); starts != 1 {
		t.Fatalf("the replacement started %d times; want 1", starts)
	}
	delete(f.cfg.Stores, "test")
	f.st.privateServers.reconcile(ctx, f.w, f.cfg)
	if _, stops := f.backend(t, 1).counts(); stops != 1 || !portClosed(f.addr()) {
		t.Fatalf("stops = %d; want the removed store's server stopped and its port closed", stops)
	}
}

func TestAnUnallocatedPortSlotIsReportedAndServesNothing(t *testing.T) {
	f := newPrivateFixture(t)
	ctx := t.Context()
	if err := f.st.Store.ReleaseWorktreePorts(ctx, f.w.wtID); err != nil {
		t.Fatal(err)
	}
	f.st.privateServers.reconcile(ctx, f.w, f.cfg)
	if f.built() != 0 {
		t.Fatalf("built %d backends without a port; want 0", f.built())
	}
	events, err := f.st.Store.QueryEvents(ctx, store.EventFilter{EventTypes: []string{store.EvtEphemeralError}, WorktreeID: f.w.wtID})
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %v, err %v; want one ephemeral:error naming the slot", events, err)
	}
}

func TestTeardownClosesThePrivateServerAndReconcileLeavesATearingDownWorktreeAlone(t *testing.T) {
	f := newPrivateFixture(t)
	ctx := t.Context()
	f.st.privateServers.reconcile(ctx, f.w, f.cfg)
	_ = dialEcho(t, f.addr()).Close()
	if !f.st.MarkTeardownInFlight(f.w.wtPath) {
		t.Fatal("mark teardown")
	}
	defer f.st.UnmarkTeardownInFlight(f.w.wtPath)
	if err := f.st.privateServers.closeWorktree(ctx, f.w.wtPath); err != nil {
		t.Fatal(err)
	}
	if _, stops := f.backend(t, 0).counts(); stops != 1 || !portClosed(f.addr()) {
		t.Fatalf("stops = %d; want the server stopped and its port closed", stops)
	}
	f.st.privateServers.reconcile(ctx, f.w, f.cfg)
	if f.built() != 1 || !portClosed(f.addr()) {
		t.Fatal("a reconcile during the teardown listened on the worktree's port again")
	}
}

func TestAPrivateStartDoesNotReconcileTheServerWaitingForIt(t *testing.T) {
	f := newPrivateFixture(t)
	ctx := context.WithValue(t.Context(), privateStartKey{}, privateServerTarget{})
	f.st.privateServers.reconcile(ctx, f.w, f.cfg)
	if f.built() != 0 {
		t.Fatal("the finalize a private server's start runs reconciled the private servers")
	}
}

func staleOutcome(fingerprint string) []prepare.Outcome {
	return []prepare.Outcome{
		{Engine: "mysql", SourceDB: "app_x", Fingerprint: "other", TemplateName: "_tm_x"},
		{Engine: "mysql", SourceDB: testSourceDB, Fingerprint: fingerprint, PrivateTemplate: "/templates/" + fingerprint},
	}
}

func TestANewFingerprintRetiresAnIdleServerAtOnce(t *testing.T) {
	f := newPrivateFixture(t)
	ctx := t.Context()
	f.st.privateServers.reconcile(ctx, f.w, f.cfg)
	_ = dialEcho(t, f.addr()).Close()
	b := f.backend(t, 0)
	f.st.privateServers.retireStale(ctx, f.w.wtPath, staleOutcome("fp1"))
	time.Sleep(50 * time.Millisecond)
	if _, stops := b.counts(); stops != 0 {
		t.Fatal("a server at the current fingerprint was retired")
	}
	h := f.st.privateServers.handles[privateServerKey{f.w.wtPath, "test"}]
	waitUntil(t, "the connection to close", func() bool { return h.act.Conns() == 0 })
	f.st.privateServers.retireStale(ctx, f.w.wtPath, staleOutcome("fp2"))
	waitUntil(t, "the stale server to stop", func() bool { _, stops := b.counts(); return stops == 1 })
}

func TestAStaleServerKeepsItsConnectedClientsAndStopsAfterTheLastOne(t *testing.T) {
	f := newPrivateFixture(t)
	ctx := t.Context()
	f.st.privateServers.reconcile(ctx, f.w, f.cfg)
	c := dialEcho(t, f.addr())
	b := f.backend(t, 0)
	f.st.privateServers.retireStale(ctx, f.w.wtPath, staleOutcome("fp2"))
	events, err := f.st.Store.QueryEvents(ctx, store.EventFilter{EventTypes: []string{store.EvtEphemeralStale}, WorktreeID: f.w.wtID})
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %v, err %v; want one ephemeral:stale", events, err)
	}
	if _, stops := b.counts(); stops != 0 {
		t.Fatal("the stale server stopped under its connected client")
	}
	_ = c.Close()
	waitUntil(t, "the stale server to stop", func() bool { _, stops := b.counts(); return stops == 1 })
	b.mu.Lock()
	b.fingerprint = "fp2"
	b.mu.Unlock()
	_ = dialEcho(t, f.addr()).Close()
	if starts, _ := b.counts(); starts != 2 {
		t.Fatalf("starts = %d; want the next connection to start a fresh server", starts)
	}
}
