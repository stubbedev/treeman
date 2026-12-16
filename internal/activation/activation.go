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

type Backend interface {
	Start(ctx context.Context) (addr string, err error)
	Stop(ctx context.Context) error
}

type Options struct {
	Listen       []string
	Idle         time.Duration
	ReadyTimeout time.Duration
	OnEvent      func(Event)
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
	ErrClosed         = errors.New("activator closed")
	ErrAlreadyRunning = errors.New("activator already running")
)

const readyRetry = 50 * time.Millisecond

type attempt struct {
	done chan struct{}
	err  error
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

	mu       sync.Mutex
	state    State
	addr     string
	gen      uint64
	starting *attempt
	stopDone chan struct{}
	links    map[*link]struct{}
	idle     *time.Timer
	idleSeq  uint64
	running  bool
	closed   bool
	events   []Event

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

func (a *Activator) EnsureStarted(ctx context.Context) error {
	_, _, err := a.acquire(ctx)
	return err
}

func (a *Activator) StopBackend(ctx context.Context) error {
	for {
		a.mu.Lock()
		switch a.state {
		case Stopped:
			a.mu.Unlock()
			return nil
		case Running:
			done := a.beginStopLocked()
			a.unlockEmit()
			return a.finishStop(ctx, done)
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

func (a *Activator) BackendExited() {
	a.mu.Lock()
	if a.state != Running || a.closed {
		a.mu.Unlock()
		return
	}
	done := a.beginStopLocked()
	a.wg.Add(1)
	a.unlockEmit()
	go func() {
		defer a.wg.Done()
		_ = a.finishStop(context.Background(), done)
	}()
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
		a.closeListeners()
		a.closeErr = a.StopBackend(ctx)
		a.wg.Wait()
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

func (a *Activator) serve(ctx context.Context, l *link) {
	defer a.wg.Done()
	defer a.untrack(l)
	dialer := net.Dialer{Timeout: a.opts.ReadyTimeout}
	for {
		addr, gen, err := a.acquire(ctx)
		if err != nil {
			return
		}
		backend, err := dialTCP(ctx, &dialer, addr)
		if err != nil {
			a.report(err)
			return
		}
		if !a.attach(l, backend, gen) {
			_ = backend.Close()
			continue
		}
		pipe(l.client, backend)
		return
	}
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

func (a *Activator) attach(l *link, backend *net.TCPConn, gen uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.state != Running || a.gen != gen {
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

func (a *Activator) acquire(ctx context.Context) (string, uint64, error) {
	a.mu.Lock()
	for {
		if a.closed {
			a.mu.Unlock()
			return "", 0, ErrClosed
		}
		switch a.state {
		case Running:
			addr, gen := a.addr, a.gen
			a.mu.Unlock()
			return addr, gen, nil
		case Stopped:
			at := &attempt{done: make(chan struct{})}
			a.starting = at
			a.setStateLocked(Starting, nil)
			a.unlockEmit()
			a.runStart(ctx, at)
			if at.err != nil {
				return "", 0, at.err
			}
		case Starting:
			at := a.starting
			a.mu.Unlock()
			if err := wait(ctx, at.done); err != nil {
				return "", 0, err
			}
			if at.err != nil {
				return "", 0, at.err
			}
		case Stopping:
			done := a.stopDone
			a.mu.Unlock()
			if err := wait(ctx, done); err != nil {
				return "", 0, err
			}
		}
		a.mu.Lock()
	}
}

func (a *Activator) runStart(ctx context.Context, at *attempt) {
	startCtx, cancel := context.WithTimeout(ctx, a.opts.ReadyTimeout)
	defer cancel()
	addr, err := a.backend.Start(startCtx)
	if err != nil {
		err = fmt.Errorf("activation: start the backend: %w", err)
	} else if err = awaitReady(startCtx, addr); err != nil {
		if stopErr := a.backend.Stop(context.WithoutCancel(ctx)); stopErr != nil {
			err = errors.Join(err, fmt.Errorf("activation: stop the backend that never became ready: %w", stopErr))
		}
	}
	a.mu.Lock()
	at.err = err
	a.starting = nil
	if err != nil {
		a.setStateLocked(Stopped, err)
	} else {
		a.addr = addr
		a.gen++
		a.setStateLocked(Running, nil)
		a.armIdleLocked()
	}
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

func (a *Activator) beginStopLocked() chan struct{} {
	a.cancelIdleLocked()
	for l := range a.links {
		if l.backend != nil {
			l.close()
		}
	}
	a.stopDone = make(chan struct{})
	a.setStateLocked(Stopping, nil)
	return a.stopDone
}

func (a *Activator) finishStop(ctx context.Context, done chan struct{}) error {
	err := a.backend.Stop(ctx)
	if err != nil {
		err = fmt.Errorf("activation: stop the backend: %w", err)
	}
	a.mu.Lock()
	a.addr = ""
	a.stopDone = nil
	a.setStateLocked(Stopped, err)
	close(done)
	a.unlockEmit()
	return err
}

func (a *Activator) armIdleLocked() {
	if a.opts.Idle == 0 || a.state != Running || len(a.links) > 0 || a.idle != nil || a.closed {
		return
	}
	a.idleSeq++
	seq := a.idleSeq
	a.idle = time.AfterFunc(a.opts.Idle, func() { a.idleFired(seq) })
}

func (a *Activator) cancelIdleLocked() {
	if a.idle == nil {
		return
	}
	a.idle.Stop()
	a.idle = nil
}

func (a *Activator) idleFired(seq uint64) {
	a.mu.Lock()
	if a.idle == nil || a.idleSeq != seq || a.closed {
		a.mu.Unlock()
		return
	}
	a.idle = nil
	if a.state != Running || len(a.links) > 0 {
		a.mu.Unlock()
		return
	}
	done := a.beginStopLocked()
	a.wg.Add(1)
	a.unlockEmit()
	defer a.wg.Done()
	_ = a.finishStop(context.Background(), done)
}

func (a *Activator) setStateLocked(to State, err error) {
	a.events = append(a.events, Event{From: a.state, To: to, Err: err})
	a.state = to
}

func (a *Activator) unlockEmit() {
	events := a.events
	a.events = nil
	a.mu.Unlock()
	for _, e := range events {
		a.opts.OnEvent(e)
	}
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
