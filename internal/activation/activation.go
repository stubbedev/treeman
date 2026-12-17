package activation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Backend is started behind the listeners. The ctx passed to Start stays
// live until the matching Stop has returned; it is cancelled early only
// when Start and the first dial overrun ReadyTimeout. Stop is called after
// every successful Start, and again before the next Start while it fails.
type Backend interface {
	Start(ctx context.Context) (addr string, err error)
	Stop(ctx context.Context) error
}

// DeferredReadyBackend is a Backend whose Start calls ArmReadyTimeout
// once the work that must outlive ReadyTimeout has finished.
type DeferredReadyBackend interface {
	ArmsReadyTimeout()
}

type readyClockKey struct{}

type readyClock struct {
	mu      sync.Mutex
	timeout time.Duration
	cancel  context.CancelFunc
	timer   *time.Timer
	armed   bool
}

func (c *readyClock) arm() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.armed {
		return
	}
	c.armed = true
	c.timer = time.AfterFunc(c.timeout, c.cancel)
}

func (c *readyClock) stop() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.armed {
		return true
	}
	return c.timer.Stop()
}

// ArmReadyTimeout starts the ready timeout clock of the activation
// running the backend of ctx.
func ArmReadyTimeout(ctx context.Context) {
	if clock, ok := ctx.Value(readyClockKey{}).(*readyClock); ok {
		clock.arm()
	}
}

type Options struct {
	Listen       []string
	Idle         time.Duration
	ReadyTimeout time.Duration
	OnEvent      func(Event)
	Busy         func(context.Context) bool
}

type State int

const (
	Stopped State = iota
	Starting
	Running
	Stopping
)

var stateNames = [...]string{Stopped: "stopped", Starting: "starting", Running: "running", Stopping: "stopping"}

func (s State) String() string {
	if s < 0 || int(s) >= len(stateNames) {
		return fmt.Sprintf("state(%d)", int(s))
	}
	return stateNames[s]
}

type Event struct {
	From, To State
	Err      error
}

var (
	ErrClosed                = errors.New("activator closed")
	ErrAlreadyRunning        = errors.New("activator already running")
	ErrExitedWhileStarting   = errors.New("activation: the backend exited while it was starting")
	errStartOverranReadiness = errors.New("activation: the backend did not become ready within the ready timeout")
)

const readyRetry = 50 * time.Millisecond

type instance struct {
	addr   string
	cancel context.CancelFunc
}

type attempt struct {
	done   chan struct{}
	exited bool
	inst   *instance
	err    error
}

type link struct {
	client  *net.TCPConn
	backend *net.TCPConn
}

func (l *link) close() {
	_ = l.client.Close()
	if l.backend != nil {
		_ = l.backend.Close()
	}
}

type Activator struct {
	opts      Options
	backend   Backend
	listeners []*net.TCPListener
	life      context.Context
	endLife   context.CancelFunc
	checks    context.Context
	endChecks context.CancelFunc

	mu       sync.Mutex
	state    State
	inst     *instance
	starting *attempt
	stopDone chan struct{}
	stopErr  error
	links    map[*link]struct{}
	idle     *time.Timer
	idleAt   time.Time
	idleSeq  uint64
	retiring bool
	running  bool
	closed   bool
	events   []Event
	emitting bool

	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

func New(ctx context.Context, opts Options, b Backend) (*Activator, error) {
	if len(opts.Listen) == 0 {
		return nil, errors.New("activation: no listen address")
	}
	if opts.ReadyTimeout <= 0 {
		return nil, fmt.Errorf("activation: ready timeout must be positive, got %s", opts.ReadyTimeout)
	}
	if opts.Idle < 0 {
		return nil, fmt.Errorf("activation: idle timeout must not be negative, got %s", opts.Idle)
	}
	if opts.OnEvent == nil {
		opts.OnEvent = func(Event) {}
	}
	a := &Activator{opts: opts, backend: b, links: map[*link]struct{}{}}
	for _, addr := range opts.Listen {
		ln, err := listenTCP(ctx, addr)
		if err != nil {
			a.closeListeners()
			return nil, err
		}
		a.listeners = append(a.listeners, ln)
	}
	a.life, a.endLife = context.WithCancel(context.WithoutCancel(ctx))
	a.checks, a.endChecks = context.WithCancel(a.life)
	return a, nil
}

func listenTCP(ctx context.Context, addr string) (*net.TCPListener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("activation: listen on %s: %w", addr, err)
	}
	tcp, ok := ln.(*net.TCPListener)
	if !ok {
		_ = ln.Close()
		return nil, fmt.Errorf("activation: listen on %s: got a %T, not a TCP listener", addr, ln)
	}
	return tcp, nil
}

func (a *Activator) closeListeners() {
	for _, ln := range a.listeners {
		_ = ln.Close()
	}
}

func (a *Activator) Run(ctx context.Context) error {
	a.mu.Lock()
	if a.running {
		a.mu.Unlock()
		return ErrAlreadyRunning
	}
	if a.closed {
		a.mu.Unlock()
		return ErrClosed
	}
	a.running = true
	a.wg.Add(len(a.listeners))
	a.mu.Unlock()
	for _, ln := range a.listeners {
		go a.accept(ctx, ln)
	}
	<-ctx.Done()
	return a.Close(context.WithoutCancel(ctx))
}

func (a *Activator) State() State {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state
}

func (a *Activator) Conns() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.links)
}

// IdleAt is when the running backend will stop for idleness, or the
// zero time when no idle stop is scheduled.
func (a *Activator) IdleAt() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.idleAt
}

func (a *Activator) EnsureStarted(ctx context.Context) error {
	_, err := a.acquire(ctx)
	return err
}

func (a *Activator) StopBackend(ctx context.Context) error {
	for {
		a.mu.Lock()
		switch a.state {
		case Stopped:
			if a.inst == nil {
				a.mu.Unlock()
				return nil
			}
			inst, done := a.beginStopLocked()
			a.unlockEmit()
			return a.finishStop(ctx, inst, done)
		case Running:
			inst, done := a.beginStopLocked()
			a.unlockEmit()
			return a.finishStop(ctx, inst, done)
		case Starting:
			at := a.starting
			a.mu.Unlock()
			if err := wait(ctx, at.done); err != nil {
				return fmt.Errorf("activation: wait for the backend to start before stopping it: %w", err)
			}
		case Stopping:
			done := a.stopDone
			a.mu.Unlock()
			if err := wait(ctx, done); err != nil {
				return fmt.Errorf("activation: wait for the backend to stop: %w", err)
			}
		}
	}
}

// Retire stops the running backend as soon as no connection is open:
// at once when none is, else when the last one closes, without waiting
// for the idle period. The next connection starts a new backend. It
// reports whether open connections keep the backend running for now.
func (a *Activator) Retire() bool {
	a.mu.Lock()
	held := false
	if a.state == Running && !a.closed {
		if len(a.links) == 0 {
			a.stopAsyncLocked()
		} else {
			a.retiring = true
			held = true
		}
	}
	a.unlockEmit()
	return held
}

func (a *Activator) BackendExited() {
	a.mu.Lock()
	switch a.state {
	case Starting:
		a.starting.exited = true
	case Running:
		if !a.closed {
			a.stopAsyncLocked()
		}
	case Stopped, Stopping:
	}
	a.unlockEmit()
}

func (a *Activator) Close(ctx context.Context) error {
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.closed = true
		a.cancelIdleLocked()
		for l := range a.links {
			l.close()
		}
		a.mu.Unlock()
		a.endChecks()
		a.closeListeners()
		a.closeErr = a.StopBackend(ctx)
		a.wg.Wait()
		a.endLife()
	})
	return a.closeErr
}

func (a *Activator) accept(ctx context.Context, ln *net.TCPListener) {
	defer a.wg.Done()
	for {
		c, err := ln.AcceptTCP()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			a.report(fmt.Errorf("activation: accept on %s: %w", ln.Addr(), err))
			if wait(ctx, timerChan(readyRetry)) != nil {
				return
			}
			continue
		}
		l := &link{client: c}
		if !a.track(l) {
			_ = c.Close()
			continue
		}
		go a.serve(ctx, l)
	}
}

func timerChan(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

func (a *Activator) report(err error) {
	a.mu.Lock()
	a.events = append(a.events, Event{From: a.state, To: a.state, Err: err})
	a.unlockEmit()
}

func (a *Activator) track(l *link) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	a.links[l] = struct{}{}
	a.cancelIdleLocked()
	a.wg.Add(1)
	return true
}

func (a *Activator) untrack(l *link) {
	a.mu.Lock()
	l.close()
	delete(a.links, l)
	a.armIdleLocked()
	a.unlockEmit()
}

const dialAttempts = 2

func (a *Activator) serve(ctx context.Context, l *link) {
	defer a.wg.Done()
	defer a.untrack(l)
	dialer := net.Dialer{Timeout: a.opts.ReadyTimeout}
	for failed := 0; failed < dialAttempts; {
		inst, err := a.acquire(ctx)
		if err != nil {
			return
		}
		backend, err := dialTCP(ctx, &dialer, inst.addr)
		if err != nil {
			a.report(err)
			a.backendLost(inst)
			failed++
			continue
		}
		if !a.attach(l, backend, inst) {
			_ = backend.Close()
			continue
		}
		pipe(l.client, backend)
		return
	}
}

func (a *Activator) backendLost(inst *instance) {
	a.mu.Lock()
	if a.state == Running && a.inst == inst {
		a.stopAsyncLocked()
	}
	a.unlockEmit()
}

func dialTCP(ctx context.Context, dialer *net.Dialer, addr string) (*net.TCPConn, error) {
	c, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("activation: dial the backend at %s: %w", addr, err)
	}
	tcp, ok := c.(*net.TCPConn)
	if !ok {
		_ = c.Close()
		return nil, fmt.Errorf("activation: dial the backend at %s: got a %T, not a TCP connection", addr, c)
	}
	return tcp, nil
}

func (a *Activator) attach(l *link, backend *net.TCPConn, inst *instance) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.state != Running || a.inst != inst {
		return false
	}
	if _, open := a.links[l]; !open {
		return false
	}
	l.backend = backend
	return true
}

func pipe(client, backend *net.TCPConn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		copyHalf(backend, client)
	}()
	copyHalf(client, backend)
	<-done
}

func copyHalf(dst, src *net.TCPConn) {
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = src.Close()
		return
	}
	_ = dst.CloseWrite()
}

func (a *Activator) acquire(ctx context.Context) (*instance, error) {
	a.mu.Lock()
	for {
		if a.closed {
			a.mu.Unlock()
			return nil, ErrClosed
		}
		switch a.state {
		case Running:
			inst := a.inst
			a.mu.Unlock()
			return inst, nil
		case Stopped:
			if a.inst != nil {
				if err := a.retryStop(ctx); err != nil {
					return nil, err
				}
				continue
			}
			at := &attempt{done: make(chan struct{})}
			a.starting = at
			a.setStateLocked(Starting, nil)
			a.wg.Add(1)
			a.unlockEmit()
			go a.runStart(at)
			return awaitAttempt(ctx, at)
		case Starting:
			at := a.starting
			a.mu.Unlock()
			return awaitAttempt(ctx, at)
		case Stopping:
			done := a.stopDone
			a.mu.Unlock()
			if err := wait(ctx, done); err != nil {
				return nil, err
			}
			a.mu.Lock()
		}
	}
}

func (a *Activator) retryStop(ctx context.Context) error {
	done := a.stopAsyncLocked()
	a.unlockEmit()
	if err := wait(ctx, done); err != nil {
		return err
	}
	a.mu.Lock()
	if a.state == Stopped && a.inst != nil {
		err := a.stopErr
		a.mu.Unlock()
		return err
	}
	return nil
}

func awaitAttempt(ctx context.Context, at *attempt) (*instance, error) {
	if err := wait(ctx, at.done); err != nil {
		return nil, err
	}
	return at.inst, at.err
}

func (a *Activator) runStart(at *attempt) {
	defer a.wg.Done()
	instCtx, cancel := context.WithCancel(a.life)
	clock := &readyClock{timeout: a.opts.ReadyTimeout, cancel: cancel}
	if _, ok := a.backend.(DeferredReadyBackend); ok {
		instCtx = context.WithValue(instCtx, readyClockKey{}, clock)
	} else {
		clock.arm()
	}
	addr, err := a.backend.Start(instCtx)
	if err != nil {
		clock.stop()
		cancel()
		a.finishStart(at, nil, fmt.Errorf("activation: start the backend: %w", err))
		return
	}
	clock.arm()
	err = awaitReady(instCtx, addr)
	if err == nil && !clock.stop() {
		err = errStartOverranReadiness
	}
	if err == nil {
		a.finishStart(at, &instance{addr: addr, cancel: cancel}, nil)
		return
	}
	clock.stop()
	inst := &instance{addr: addr, cancel: cancel}
	if stopErr := a.backend.Stop(a.life); stopErr != nil {
		a.finishStart(at, inst, errors.Join(err, fmt.Errorf("activation: stop the backend that never became ready: %w", stopErr)))
		return
	}
	cancel()
	a.finishStart(at, nil, err)
}

func (a *Activator) finishStart(at *attempt, inst *instance, err error) {
	a.mu.Lock()
	a.starting = nil
	if err != nil {
		a.inst = inst
		a.stopErr = err
		at.err = err
		a.setStateLocked(Stopped, err)
		close(at.done)
		a.unlockEmit()
		return
	}
	a.inst = inst
	a.setStateLocked(Running, nil)
	if at.exited {
		at.err = ErrExitedWhileStarting
		done := a.beginStopLockedWithErr(ErrExitedWhileStarting)
		close(at.done)
		a.unlockEmit()
		_ = a.finishStop(a.life, inst, done)
		return
	}
	at.inst = inst
	a.armIdleLocked()
	close(at.done)
	a.unlockEmit()
}

func awaitReady(ctx context.Context, addr string) error {
	var dialer net.Dialer
	for {
		c, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			return c.Close()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("activation: the backend at %s did not accept a connection in time: %w", addr, errors.Join(err, ctx.Err()))
		case <-time.After(readyRetry):
		}
	}
}

func (a *Activator) stopAsyncLocked() chan struct{} {
	inst, done := a.beginStopLocked()
	a.wg.Go(func() { _ = a.finishStop(a.life, inst, done) })
	return done
}

func (a *Activator) beginStopLocked() (*instance, chan struct{}) {
	return a.inst, a.beginStopLockedWithErr(nil)
}

func (a *Activator) beginStopLockedWithErr(err error) chan struct{} {
	a.cancelIdleLocked()
	a.retiring = false
	for l := range a.links {
		if l.backend != nil {
			l.close()
		}
	}
	a.stopDone = make(chan struct{})
	a.setStateLocked(Stopping, err)
	return a.stopDone
}

func (a *Activator) finishStop(ctx context.Context, inst *instance, done chan struct{}) error {
	err := a.backend.Stop(ctx)
	if err != nil {
		err = fmt.Errorf("activation: stop the backend: %w", err)
	} else {
		inst.cancel()
	}
	a.mu.Lock()
	if err == nil {
		a.inst = nil
	}
	a.stopErr = err
	a.stopDone = nil
	a.setStateLocked(Stopped, err)
	close(done)
	a.unlockEmit()
	return err
}

func (a *Activator) armIdleLocked() {
	if a.retiring && a.state == Running && len(a.links) == 0 && !a.closed {
		a.stopAsyncLocked()
		return
	}
	if a.opts.Idle == 0 || a.state != Running || len(a.links) > 0 || a.idle != nil || a.closed {
		return
	}
	a.idleSeq++
	seq := a.idleSeq
	a.idleAt = time.Now().Add(a.opts.Idle)
	a.idle = time.AfterFunc(a.opts.Idle, func() { a.idleFired(seq) })
}

func (a *Activator) cancelIdleLocked() {
	if a.idle == nil {
		a.idleAt = time.Time{}
		return
	}
	a.idle.Stop()
	a.idle = nil
	a.idleAt = time.Time{}
}

func (a *Activator) idleFired(seq uint64) {
	a.mu.Lock()
	if a.idle == nil || a.idleSeq != seq || a.closed {
		a.mu.Unlock()
		return
	}
	a.idle = nil
	a.idleAt = time.Time{}
	if a.state != Running || len(a.links) > 0 {
		a.unlockEmit()
		return
	}
	if a.opts.Busy == nil {
		a.stopAsyncLocked()
		a.unlockEmit()
		return
	}
	a.idleSeq++
	check := a.idleSeq
	inst := a.inst
	a.wg.Go(func() { a.finishBusyCheck(check, inst, a.opts.Busy(a.checks)) })
	a.unlockEmit()
}

func (a *Activator) finishBusyCheck(check uint64, inst *instance, busy bool) {
	a.mu.Lock()
	if a.idleSeq != check || a.inst != inst || a.idle != nil || a.closed || a.state != Running || len(a.links) > 0 {
		a.unlockEmit()
		return
	}
	if busy {
		a.armIdleLocked()
	} else {
		a.stopAsyncLocked()
	}
	a.unlockEmit()
}

func (a *Activator) setStateLocked(to State, err error) {
	a.events = append(a.events, Event{From: a.state, To: to, Err: err})
	a.state = to
}

func (a *Activator) unlockEmit() {
	if a.emitting {
		a.mu.Unlock()
		return
	}
	a.emitting = true
	for len(a.events) > 0 {
		e := a.events[0]
		a.events = a.events[1:]
		a.mu.Unlock()
		a.opts.OnEvent(e)
		a.mu.Lock()
	}
	a.emitting = false
	a.mu.Unlock()
}

func wait(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func FreePort(ctx context.Context) (uint16, error) {
	ln, err := listenTCP(ctx, "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("activation: find a free port: %w", err)
	}
	addr, err := netip.ParseAddrPort(ln.Addr().String())
	if closeErr := ln.Close(); closeErr != nil {
		return 0, fmt.Errorf("activation: release the free port %s: %w", ln.Addr(), closeErr)
	}
	if err != nil {
		return 0, fmt.Errorf("activation: read the free port of %s: %w", ln.Addr(), err)
	}
	return addr.Port(), nil
}
