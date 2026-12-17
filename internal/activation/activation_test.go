package activation

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testDeadline = 5 * time.Second
	pollEvery    = 5 * time.Millisecond
)

type fakeBackend struct {
	handle func(net.Conn)

	mu         sync.Mutex
	starts     int
	stops      int
	startErr   error
	unready    bool
	startGate  chan struct{}
	stopGate   chan struct{}
	stopErr    error
	ln         net.Listener
	conns      map[net.Conn]struct{}
	serving    sync.WaitGroup
	log        []string
	startCtx   context.Context
	liveAtStop []bool
}

func echo(c net.Conn) {
	_, _ = io.Copy(c, c)
	if tcp, ok := c.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}
}

func newFake(handle func(net.Conn)) *fakeBackend {
	return &fakeBackend{handle: handle, conns: map[net.Conn]struct{}{}}
}

func (b *fakeBackend) Start(ctx context.Context) (string, error) {
	b.mu.Lock()
	gate := b.startGate
	b.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.starts++
	b.log = append(b.log, "start")
	b.startCtx = ctx
	if b.startErr != nil {
		return "", b.startErr
	}
	if b.unready {
		port, err := FreePort(ctx)
		if err != nil {
			return "", err
		}
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))), nil
	}
	ln, err := listenTCP(ctx, "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	b.ln = ln
	b.serving.Add(1)
	go b.accept(ln)
	return ln.Addr().String(), nil
}

func (b *fakeBackend) accept(ln net.Listener) {
	defer b.serving.Done()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		b.mu.Lock()
		if b.ln != ln {
			b.mu.Unlock()
			_ = c.Close()
			return
		}
		b.conns[c] = struct{}{}
		b.serving.Add(1)
		b.mu.Unlock()
		go func() {
			defer b.serving.Done()
			b.handle(c)
			_ = c.Close()
		}()
	}
}

func (b *fakeBackend) Stop(context.Context) error {
	b.mu.Lock()
	gate := b.stopGate
	b.mu.Unlock()
	if gate != nil {
		<-gate
	}
	b.mu.Lock()
	if err := b.stopErr; err != nil {
		b.stopErr = nil
		b.log = append(b.log, "stop failed")
		b.mu.Unlock()
		return err
	}
	b.stops++
	b.log = append(b.log, "stop")
	if b.startCtx != nil {
		b.liveAtStop = append(b.liveAtStop, b.startCtx.Err() == nil)
	}
	b.mu.Unlock()
	b.teardown()
	return nil
}

func (b *fakeBackend) teardown() {
	b.mu.Lock()
	if b.ln != nil {
		_ = b.ln.Close()
		b.ln = nil
	}
	for c := range b.conns {
		_ = c.Close()
	}
	clear(b.conns)
	b.mu.Unlock()
	b.serving.Wait()
}

func (b *fakeBackend) counts() (starts, stops int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.starts, b.stops
}

func (b *fakeBackend) set(f func(*fakeBackend)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(b)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testDeadline)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(pollEvery)
	}
}

type harness struct {
	a    *Activator
	addr string
}

func start(t *testing.T, b Backend, opts Options) harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	port, err := FreePort(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	opts.Listen = []string{addr}
	if opts.ReadyTimeout == 0 {
		opts.ReadyTimeout = time.Second
	}
	a, err := New(ctx, opts, b)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	ran := make(chan error, 1)
	go func() { ran <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-ran; err != nil {
			t.Errorf("run: %v", err)
		}
	})
	return harness{a: a, addr: addr}
}

func (h harness) dial(t *testing.T) *net.TCPConn {
	t.Helper()
	dialer := net.Dialer{Timeout: testDeadline}
	c, err := dialTCP(context.Background(), &dialer, h.addr)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetDeadline(time.Now().Add(testDeadline)); err != nil {
		t.Fatal(err)
	}
	return c
}

func roundTrip(c *net.TCPConn, msg string) error {
	if _, err := c.Write([]byte(msg)); err != nil {
		return err
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		return err
	}
	if string(got) != msg {
		return errors.New("echo mismatch: " + string(got))
	}
	return nil
}

func expectClosed(t *testing.T, c *net.TCPConn) {
	t.Helper()
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the client connection is still open; want it closed")
	}
}

func TestSimultaneousFirstConnectionsStartTheBackendOnce(t *testing.T) {
	b := newFake(echo)
	gate := make(chan struct{})
	b.startGate = gate
	h := start(t, b, Options{})
	const n = 10
	conns := make([]*net.TCPConn, n)
	for i := range conns {
		conns[i] = h.dial(t)
	}
	eventually(t, "every client to wait for the start", func() bool { return h.a.Conns() == n && h.a.State() == Starting })
	close(gate)
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i, c := range conns {
		wg.Go(func() {
			defer func() { _ = c.Close() }()
			errs[i] = roundTrip(c, "ping-"+strconv.Itoa(i))
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if starts, _ := b.counts(); starts != 1 {
		t.Fatalf("starts = %d; want 1", starts)
	}
}

func TestRelayCarriesLargeTransfersAndHalfClose(t *testing.T) {
	h := start(t, newFake(echo), Options{})
	c := h.dial(t)
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 64<<20)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() {
		_, err := c.Write(payload)
		if err == nil {
			err = c.CloseWrite()
		}
		wrote <- err
	}()
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != sha256.Sum256(payload) {
		t.Fatalf("received %d bytes that differ from the %d sent", len(got), len(payload))
	}
}

func TestServerSpeaksFirst(t *testing.T) {
	const greeting = "hello from the server"
	h := start(t, newFake(func(c net.Conn) { _, _ = c.Write([]byte(greeting)) }), Options{})
	c := h.dial(t)
	defer func() { _ = c.Close() }()
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte(greeting)) {
		t.Fatalf("greeting = %q; want %q", got, greeting)
	}
}

func TestIdleStopsTheBackendAfterTheLastConnection(t *testing.T) {
	b := newFake(echo)
	h := start(t, b, Options{Idle: 20 * time.Millisecond})
	c := h.dial(t)
	if err := roundTrip(c, "ping"); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	eventually(t, "the idle stop", func() bool { return h.a.State() == Stopped })
	if _, stops := b.counts(); stops != 1 {
		t.Fatalf("stops = %d; want 1", stops)
	}
}

func TestABusyBackendPostponesTheIdleStopUntilItIsDone(t *testing.T) {
	b := newFake(echo)
	var checks atomic.Int32
	var busy atomic.Bool
	busy.Store(true)
	h := start(t, b, Options{Idle: 20 * time.Millisecond, Busy: func(context.Context) bool {
		checks.Add(1)
		return busy.Load()
	}})
	c := h.dial(t)
	if err := roundTrip(c, "ping"); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	eventually(t, "repeated busy checks", func() bool { return checks.Load() >= 3 })
	if h.a.State() != Running {
		t.Fatalf("state = %s while busy; want running", h.a.State())
	}
	busy.Store(false)
	eventually(t, "the idle stop once not busy", func() bool { return h.a.State() == Stopped })
	if _, stops := b.counts(); stops != 1 {
		t.Fatalf("stops = %d; want 1", stops)
	}
}

func TestAConnectionDuringTheBusyCheckWinsOverItsVerdict(t *testing.T) {
	b := newFake(echo)
	checking := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h := start(t, b, Options{Idle: 20 * time.Millisecond, Busy: func(context.Context) bool {
		once.Do(func() { close(checking) })
		<-release
		return false
	}})
	first := h.dial(t)
	if err := roundTrip(first, "ping"); err != nil {
		t.Fatal(err)
	}
	_ = first.Close()
	<-checking
	second := h.dial(t)
	defer func() { _ = second.Close() }()
	if err := roundTrip(second, "ping"); err != nil {
		t.Fatal(err)
	}
	close(release)
	time.Sleep(50 * time.Millisecond)
	if h.a.State() != Running {
		t.Fatalf("state = %s with an open connection; want running", h.a.State())
	}
}

func TestAConnectionInsideTheIdleWindowCancelsTheStop(t *testing.T) {
	b := newFake(echo)
	idle := 80 * time.Millisecond
	h := start(t, b, Options{Idle: idle})
	first := h.dial(t)
	if err := roundTrip(first, "ping"); err != nil {
		t.Fatal(err)
	}
	_ = first.Close()
	eventually(t, "the first connection to close", func() bool { return h.a.Conns() == 0 })
	second := h.dial(t)
	defer func() { _ = second.Close() }()
	if err := roundTrip(second, "pong"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(idle + idle/2)
	if _, stops := b.counts(); stops != 0 || h.a.State() != Running {
		t.Fatalf("stops = %d, state = %s; want the open connection to keep the backend running", stops, h.a.State())
	}
}

func TestAConnectionDuringStoppingGetsAFreshBackend(t *testing.T) {
	b := newFake(echo)
	stopGate := make(chan struct{})
	b.stopGate = stopGate
	h := start(t, b, Options{Idle: 10 * time.Millisecond})
	c := h.dial(t)
	if err := roundTrip(c, "ping"); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	eventually(t, "the idle stop to begin", func() bool { return h.a.State() == Stopping })
	late := h.dial(t)
	defer func() { _ = late.Close() }()
	result := make(chan error, 1)
	go func() { result <- roundTrip(late, "late") }()
	b.set(func(b *fakeBackend) { b.stopGate = nil })
	close(stopGate)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if starts, stops := b.counts(); starts != 2 || stops != 1 {
		t.Fatalf("starts = %d, stops = %d; want a fresh start after the stop", starts, stops)
	}
}

func TestAFailedStartClosesWaitingClientsAndTheNextConnectionRetries(t *testing.T) {
	b := newFake(echo)
	b.startErr = errors.New("boom")
	var mu sync.Mutex
	var failures []error
	h := start(t, b, Options{OnEvent: func(e Event) {
		if e.Err != nil {
			mu.Lock()
			failures = append(failures, e.Err)
			mu.Unlock()
		}
	}})
	c := h.dial(t)
	expectClosed(t, c)
	_ = c.Close()
	eventually(t, "the state to return to stopped", func() bool { return h.a.State() == Stopped })
	mu.Lock()
	reported := len(failures)
	mu.Unlock()
	if reported == 0 {
		t.Fatal("the start error was not reported through OnEvent")
	}
	b.set(func(b *fakeBackend) { b.startErr = nil })
	retry := h.dial(t)
	defer func() { _ = retry.Close() }()
	if err := roundTrip(retry, "again"); err != nil {
		t.Fatal(err)
	}
}

func TestAReadyTimeoutStopsTheBackendAndTheNextConnectionRetries(t *testing.T) {
	b := newFake(echo)
	b.unready = true
	h := start(t, b, Options{ReadyTimeout: 120 * time.Millisecond})
	c := h.dial(t)
	expectClosed(t, c)
	_ = c.Close()
	eventually(t, "the state to return to stopped", func() bool { return h.a.State() == Stopped })
	if _, stops := b.counts(); stops != 1 {
		t.Fatalf("stops = %d; want the never-ready backend stopped once", stops)
	}
	b.set(func(b *fakeBackend) { b.unready = false })
	retry := h.dial(t)
	defer func() { _ = retry.Close() }()
	if err := roundTrip(retry, "again"); err != nil {
		t.Fatal(err)
	}
}

func TestBackendExitedClosesOpenRelays(t *testing.T) {
	b := newFake(echo)
	h := start(t, b, Options{})
	c := h.dial(t)
	if err := roundTrip(c, "ping"); err != nil {
		t.Fatal(err)
	}
	h.a.BackendExited()
	expectClosed(t, c)
	_ = c.Close()
	eventually(t, "the state to return to stopped", func() bool { return h.a.State() == Stopped })
	next := h.dial(t)
	defer func() { _ = next.Close() }()
	if err := roundTrip(next, "again"); err != nil {
		t.Fatal(err)
	}
	if starts, stops := b.counts(); starts != 2 || stops != 1 {
		t.Fatalf("starts = %d, stops = %d; want one stop for the exited backend and a fresh start", starts, stops)
	}
}

func TestEnsureStartedAndStopBackendKeepListening(t *testing.T) {
	b := newFake(echo)
	h := start(t, b, Options{})
	ctx := context.Background()
	if err := h.a.EnsureStarted(ctx); err != nil {
		t.Fatal(err)
	}
	if h.a.State() != Running {
		t.Fatalf("state = %s; want running without any connection", h.a.State())
	}
	if err := h.a.StopBackend(ctx); err != nil {
		t.Fatal(err)
	}
	c := h.dial(t)
	defer func() { _ = c.Close() }()
	if err := roundTrip(c, "ping"); err != nil {
		t.Fatal(err)
	}
	if starts, stops := b.counts(); starts != 2 || stops != 1 {
		t.Fatalf("starts = %d, stops = %d; want the listener to start it again", starts, stops)
	}
}

func TestCloseLeavesNoGoroutineBehind(t *testing.T) {
	before := runtime.NumGoroutine()
	b := newFake(echo)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	port, err := FreePort(ctx)
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	a, err := New(ctx, Options{Listen: []string{addr}, ReadyTimeout: time.Second, Idle: time.Hour}, b)
	if err != nil {
		t.Fatal(err)
	}
	ran := make(chan error, 1)
	go func() { ran <- a.Run(ctx) }()
	h := harness{a: a, addr: addr}
	conns := []*net.TCPConn{h.dial(t), h.dial(t), h.dial(t)}
	for _, c := range conns {
		if err := roundTrip(c, "ping"); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	for _, c := range conns {
		expectClosed(t, c)
		_ = c.Close()
	}
	if _, stops := b.counts(); stops != 1 {
		t.Fatalf("stops = %d; want Close to stop the backend", stops)
	}
	eventually(t, "every goroutine to exit", func() bool { return runtime.NumGoroutine() <= before })
}

func TestNewFailsWhenThePortIsTaken(t *testing.T) {
	ln, err := listenTCP(context.Background(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	opts := Options{Listen: []string{ln.Addr().String()}, ReadyTimeout: time.Second}
	if _, err := New(context.Background(), opts, newFake(echo)); err == nil {
		t.Fatal("New bound a port that is already taken")
	}
}

func (b *fakeBackend) calls() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.log)
}

func TestBackendExitedWhileStartingIsNotServedAsRunning(t *testing.T) {
	b := newFake(echo)
	gate := make(chan struct{})
	b.startGate = gate
	h := start(t, b, Options{})
	c := h.dial(t)
	eventually(t, "the start to begin", func() bool { return h.a.State() == Starting })
	h.a.BackendExited()
	close(gate)
	expectClosed(t, c)
	_ = c.Close()
	eventually(t, "the state to return to stopped", func() bool { return h.a.State() == Stopped })
	next := h.dial(t)
	defer func() { _ = next.Close() }()
	if err := roundTrip(next, "again"); err != nil {
		t.Fatal(err)
	}
	if starts, stops := b.counts(); starts != 2 || stops != 1 {
		t.Fatalf("starts = %d, stops = %d; want the exited start stopped and a fresh one", starts, stops)
	}
}

func TestADeadBackendAddressIsRestartedOnTheNextConnection(t *testing.T) {
	b := newFake(echo)
	h := start(t, b, Options{})
	first := h.dial(t)
	if err := roundTrip(first, "ping"); err != nil {
		t.Fatal(err)
	}
	_ = first.Close()
	eventually(t, "the first connection to close", func() bool { return h.a.Conns() == 0 })
	b.teardown()
	next := h.dial(t)
	defer func() { _ = next.Close() }()
	if err := roundTrip(next, "again"); err != nil {
		t.Fatal(err)
	}
	if starts, stops := b.counts(); starts != 2 || stops != 1 {
		t.Fatalf("starts = %d, stops = %d; want the unreachable backend stopped and started again", starts, stops)
	}
}

func TestACancelledCallerDoesNotCancelTheSharedStart(t *testing.T) {
	b := newFake(echo)
	gate := make(chan struct{})
	b.startGate = gate
	h := start(t, b, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	ensured := make(chan error, 1)
	go func() { ensured <- h.a.EnsureStarted(ctx) }()
	eventually(t, "the start to begin", func() bool { return h.a.State() == Starting })
	c := h.dial(t)
	defer func() { _ = c.Close() }()
	cancel()
	if err := <-ensured; !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureStarted = %v; want the caller's cancellation", err)
	}
	close(gate)
	if err := roundTrip(c, "ping"); err != nil {
		t.Fatal(err)
	}
	if starts, _ := b.counts(); starts != 1 {
		t.Fatalf("starts = %d; want the one shared start to survive its initiator", starts)
	}
}

func TestTheStartContextLivesUntilStop(t *testing.T) {
	b := newFake(echo)
	h := start(t, b, Options{ReadyTimeout: 50 * time.Millisecond})
	ctx := context.Background()
	if err := h.a.EnsureStarted(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := h.a.StopBackend(ctx); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	live, startCtx := slices.Clone(b.liveAtStop), b.startCtx
	b.mu.Unlock()
	if len(live) != 1 || !live[0] {
		t.Fatalf("start context live at Stop = %v; want it alive past the ready timeout until Stop", live)
	}
	if startCtx.Err() == nil {
		t.Fatal("the start context outlived Stop")
	}
}

func TestAFailedStopIsRetriedBeforeTheNextStart(t *testing.T) {
	b := newFake(echo)
	b.stopErr = errors.New("still running")
	h := start(t, b, Options{})
	ctx := context.Background()
	if err := h.a.EnsureStarted(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.a.StopBackend(ctx); err == nil {
		t.Fatal("StopBackend hid the backend's stop failure")
	}
	c := h.dial(t)
	defer func() { _ = c.Close() }()
	if err := roundTrip(c, "ping"); err != nil {
		t.Fatal(err)
	}
	want := []string{"start", "stop failed", "stop", "start"}
	if got := b.calls(); !slices.Equal(got, want) {
		t.Fatalf("backend calls = %v; want %v", got, want)
	}
}

func TestTheStarterReturnsItsOwnStartDespiteAConcurrentStop(t *testing.T) {
	b := newFake(echo)
	gate := make(chan struct{})
	b.startGate = gate
	h := start(t, b, Options{})
	ctx := context.Background()
	ensured := make(chan error, 1)
	go func() { ensured <- h.a.EnsureStarted(ctx) }()
	eventually(t, "the start to begin", func() bool { return h.a.State() == Starting })
	stopped := make(chan error, 1)
	go func() { stopped <- h.a.StopBackend(ctx) }()
	close(gate)
	if err := <-ensured; err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	eventually(t, "the stop to finish", func() bool { return h.a.State() == Stopped })
	if starts, stops := b.counts(); starts != 1 || stops != 1 {
		t.Fatalf("starts = %d, stops = %d; the starter must not undo the concurrent stop", starts, stops)
	}
}

func TestEventsArriveInOrderOneAtATime(t *testing.T) {
	b := newFake(echo)
	var (
		mu       sync.Mutex
		events   []Event
		inFlight atomic.Int32
		overlap  atomic.Bool
	)
	h := start(t, b, Options{Idle: 5 * time.Millisecond, OnEvent: func(e Event) {
		if inFlight.Add(1) != 1 {
			overlap.Store(true)
		}
		time.Sleep(time.Millisecond)
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
		inFlight.Add(-1)
	}})
	for round := range 5 {
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() {
				c := h.dial(t)
				defer func() { _ = c.Close() }()
				if err := roundTrip(c, "r"+strconv.Itoa(round)+strconv.Itoa(i)); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		eventually(t, "the idle stop", func() bool { return h.a.State() == Stopped })
	}
	eventually(t, "the last stop event", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) > 0 && events[len(events)-1].To == Stopped
	})
	if overlap.Load() {
		t.Fatal("OnEvent ran concurrently")
	}
	mu.Lock()
	defer mu.Unlock()
	prev := Stopped
	for i, e := range events {
		if e.From != prev {
			t.Fatalf("event %d = %+v follows state %s; events arrived out of order", i, e, prev)
		}
		prev = e.To
	}
}

func TestRetireStopsAnIdleBackendAtOnce(t *testing.T) {
	b := newFake(echo)
	h := start(t, b, Options{Idle: time.Hour})
	c := h.dial(t)
	if err := roundTrip(c, "ping"); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	eventually(t, "the connection to close", func() bool { return h.a.Conns() == 0 })
	if h.a.Retire() {
		t.Fatal("Retire reported open connections; want none")
	}
	eventually(t, "the retired backend to stop", func() bool { return h.a.State() == Stopped })
	if _, stops := b.counts(); stops != 1 {
		t.Fatalf("stops = %d; want 1", stops)
	}
}

func TestRetireWaitsForTheLastConnectionThenANewBackendServes(t *testing.T) {
	b := newFake(echo)
	h := start(t, b, Options{Idle: time.Hour})
	first, second := h.dial(t), h.dial(t)
	for _, c := range []*net.TCPConn{first, second} {
		if err := roundTrip(c, "ping"); err != nil {
			t.Fatal(err)
		}
	}
	if !h.a.Retire() {
		t.Fatal("Retire reported no open connection; want two")
	}
	_ = first.Close()
	eventually(t, "the first connection to close", func() bool { return h.a.Conns() == 1 })
	if err := roundTrip(second, "still served"); err != nil {
		t.Fatalf("the remaining connection lost its backend: %v", err)
	}
	if _, stops := b.counts(); stops != 0 {
		t.Fatalf("stops = %d while a connection is open; want 0", stops)
	}
	_ = second.Close()
	eventually(t, "the retired backend to stop", func() bool { return h.a.State() == Stopped })
	third := h.dial(t)
	defer func() { _ = third.Close() }()
	if err := roundTrip(third, "fresh"); err != nil {
		t.Fatal(err)
	}
	if starts, stops := b.counts(); starts != 2 || stops != 1 {
		t.Fatalf("starts = %d, stops = %d; want 2 and 1", starts, stops)
	}
	_ = third.Close()
	eventually(t, "the third connection to close", func() bool { return h.a.Conns() == 0 })
	if h.a.State() != Running {
		t.Fatalf("state = %s after the new backend's last connection closed; want it kept for the idle period", h.a.State())
	}
}
