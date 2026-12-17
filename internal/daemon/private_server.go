package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/stubbedev/treeman/internal/activation"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/store"
)

// privateServerReadyTimeout bounds one activation of a private server.
// The first connection to a dormant worktree's port runs the
// worktree's setup and the template build before the server starts, so
// it is sized for a setup, not for a container boot.
const privateServerReadyTimeout = 30 * time.Minute

// privateWorktree is a worktree whose private servers are reconciled.
type privateWorktree struct {
	repoPath, wtPath string
	repoID, wtID     int64
	isMain           bool
}

// privateServerTarget is the store of a worktree one private server
// serves.
type privateServerTarget struct {
	privateWorktree
	storeID string
}

func (t privateServerTarget) key() privateServerKey {
	return privateServerKey{wtPath: t.wtPath, storeID: t.storeID}
}

type privateServerKey struct {
	wtPath, storeID string
}

// privateServerSpec is what a private server listens on and how long
// it outlives its last client. A change replaces the server.
type privateServerSpec struct {
	listen string
	idle   time.Duration
}

// privateBackend runs one private server behind its activator.
type privateBackend interface {
	activation.Backend
	// Served is the server running now; zero when none runs.
	Served() store.EphemeralServer
}

// newPrivateBackend builds the backend of target. life ends when the
// server is closed: a start still running then is abandoned.
type newPrivateBackend func(life context.Context, target privateServerTarget) privateBackend

type privateServerHandle struct {
	target  privateServerTarget
	spec    privateServerSpec
	backend privateBackend
	act     *activation.Activator
	endLife context.CancelFunc
	stopRun context.CancelFunc
	ran     chan struct{}
}

func (h *privateServerHandle) close(ctx context.Context) error {
	h.endLife()
	err := h.act.Close(ctx)
	h.stopRun()
	<-h.ran
	if err != nil {
		return fmt.Errorf("close the private server of stores.%s in %s: %w", h.target.storeID, h.target.wtPath, err)
	}
	return nil
}

// privateServers holds the activator of every private server: one per
// `server: private` store of every linked worktree, listening on the
// worktree's port slot whether or not the worktree is set up.
type privateServers struct {
	bg          context.Context
	store       *store.Store
	newBackend  newPrivateBackend
	tearingDown func(wtPath string) bool

	reconcileMu sync.Mutex
	mu          sync.Mutex
	handles     map[privateServerKey]*privateServerHandle
}

func newPrivateServers(
	bg context.Context,
	s *store.Store,
	newBackend newPrivateBackend,
	tearingDown func(wtPath string) bool,
) *privateServers {
	return &privateServers{
		bg: bg, store: s, newBackend: newBackend, tearingDown: tearingDown,
		handles: map[privateServerKey]*privateServerHandle{},
	}
}

type privateStartKey struct{}

// startingPrivateServer reports whether ctx is a private server's
// start, which may set its worktree up: that finalize must not
// reconcile the very server waiting for it.
func startingPrivateServer(ctx context.Context) bool {
	return ctx.Value(privateStartKey{}) != nil
}

// reconcile makes the private servers of w match cfg: one listening on
// the worktree's port slot for every `server: private` store of a
// linked worktree, none for the main checkout. A server whose listen
// address or idle period changed is replaced; one whose store is gone
// is closed. Running servers that still match keep serving.
func (ps *privateServers) reconcile(ctx context.Context, w privateWorktree, cfg *config.Config) {
	if startingPrivateServer(ctx) || ps.tearingDown(w.wtPath) {
		return
	}
	ps.reconcileMu.Lock()
	defer ps.reconcileMu.Unlock()
	want, err := ps.wanted(ctx, w, cfg)
	if err != nil {
		ps.report(ctx, w, "", fmt.Errorf("reconcile the private servers of %s: %w", w.wtPath, err))
		return
	}
	var stale []*privateServerHandle
	ps.mu.Lock()
	for key, h := range ps.handles {
		if key.wtPath != w.wtPath {
			continue
		}
		if spec, ok := want[key.storeID]; ok && spec == h.spec {
			delete(want, key.storeID)
			continue
		}
		stale = append(stale, h)
		delete(ps.handles, key)
	}
	ps.mu.Unlock()
	if err := ps.closeAll(ctx, stale); err != nil {
		ps.report(ctx, w, "", err)
	}
	for _, storeID := range slices.Sorted(maps.Keys(want)) {
		target := privateServerTarget{privateWorktree: w, storeID: storeID}
		h, err := ps.open(target, want[storeID])
		if err != nil {
			ps.report(ctx, w, storeID, err)
			continue
		}
		ps.mu.Lock()
		ps.handles[target.key()] = h
		ps.mu.Unlock()
	}
}

func (ps *privateServers) wanted(ctx context.Context, w privateWorktree, cfg *config.Config) (map[string]privateServerSpec, error) {
	want := map[string]privateServerSpec{}
	if w.isMain {
		return want, nil
	}
	var ports map[string]uint16
	for _, id := range cfg.StoreIDs() {
		d := cfg.Stores[id]
		if d.Server != config.ServerPrivate {
			continue
		}
		if ports == nil {
			var err error
			if ports, err = ps.store.LoadWorktreePorts(ctx, w.wtID); err != nil {
				return nil, fmt.Errorf("read the ports of worktree %d: %w", w.wtID, err)
			}
		}
		port, ok := ports[d.Port]
		if !ok {
			ps.report(ctx, w, id, fmt.Errorf(
				"stores.%s: the port slot %q is not allocated for %s, so it has no private server", id, d.Port, w.wtPath))
			continue
		}
		want[id] = privateServerSpec{
			listen: net.JoinHostPort(prepare.PrivateServerHost, strconv.Itoa(int(port))),
			idle:   d.PrivateServerIdle(),
		}
	}
	return want, nil
}

func (ps *privateServers) open(target privateServerTarget, spec privateServerSpec) (*privateServerHandle, error) {
	life, endLife := context.WithCancel(ps.bg)
	backend := ps.newBackend(life, target)
	act, err := activation.New(life, activation.Options{
		Listen:       []string{spec.listen},
		Idle:         spec.idle,
		ReadyTimeout: privateServerReadyTimeout,
		OnEvent:      func(e activation.Event) { ps.onEvent(target, e) },
	}, backend)
	if err != nil {
		endLife()
		return nil, fmt.Errorf("stores.%s: listen for the private server of %s: %w", target.storeID, target.wtPath, err)
	}
	runCtx, stopRun := context.WithCancel(context.Background())
	h := &privateServerHandle{
		target: target, spec: spec, backend: backend, act: act,
		endLife: endLife, stopRun: stopRun, ran: make(chan struct{}),
	}
	safeGo(lblPrivateServer, target.wtPath, func() {
		defer close(h.ran)
		if err := act.Run(runCtx); err != nil && !errors.Is(err, activation.ErrClosed) {
			slog.Warn("private server stopped with an error", "wt", target.wtPath, "store", target.storeID, "err", err)
		}
	})
	slog.Info("private server listening", "wt", target.wtPath, "store", target.storeID, "addr", spec.listen, "idle", spec.idle)
	return h, nil
}

func (ps *privateServers) onEvent(target privateServerTarget, e activation.Event) {
	if e.Err != nil {
		ps.report(context.WithoutCancel(ps.bg), target.privateWorktree, target.storeID, e.Err)
		return
	}
	slog.Info("private server", "wt", target.wtPath, "store", target.storeID, "from", e.From, "to", e.To)
}

func (ps *privateServers) report(ctx context.Context, w privateWorktree, storeID string, err error) {
	slog.Warn("private server", "wt", w.wtPath, "store", storeID, "err", err)
	_ = ps.store.WriteEvent(ctx, store.LevelError, store.EvtEphemeralError, err.Error(),
		w.repoID, w.wtID, "", 0, map[string]string{"store": storeID, "error": err.Error()})
}

// closeWorktree closes every private server of wtPath and removes the
// containers and datadirs they run, before a teardown removes the
// worktree.
func (ps *privateServers) closeWorktree(ctx context.Context, wtPath string) error {
	ps.reconcileMu.Lock()
	defer ps.reconcileMu.Unlock()
	return ps.closeAll(ctx, ps.take(func(key privateServerKey) bool { return key.wtPath == wtPath }))
}

// closeEvery closes every private server, at daemon shutdown.
func (ps *privateServers) closeEvery(ctx context.Context) error {
	return ps.closeAll(ctx, ps.take(func(privateServerKey) bool { return true }))
}

func (ps *privateServers) take(match func(privateServerKey) bool) []*privateServerHandle {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	var out []*privateServerHandle
	for key, h := range ps.handles {
		if match(key) {
			out = append(out, h)
			delete(ps.handles, key)
		}
	}
	return out
}

func (ps *privateServers) closeAll(ctx context.Context, hs []*privateServerHandle) error {
	errs := make([]error, len(hs))
	var wg sync.WaitGroup
	for i, h := range hs {
		wg.Go(func() { errs[i] = h.close(ctx) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// retireStale stops every private server of wtPath that serves a
// fingerprint a prepare just replaced, as soon as no client is
// connected, so the next test run boots on the new template. One that
// connected clients keep serving the old schema is reported.
func (ps *privateServers) retireStale(ctx context.Context, wtPath string, outs []prepare.Outcome) {
	current := map[string]string{}
	for _, o := range outs {
		if o.PrivateTemplate != "" {
			current[o.SourceDB] = o.Fingerprint
		}
	}
	if len(current) == 0 {
		return
	}
	ps.mu.Lock()
	var stale []*privateServerHandle
	for key, h := range ps.handles {
		if key.wtPath != wtPath {
			continue
		}
		srv := h.backend.Served()
		if fp, ok := current[srv.DBKey]; ok && srv.Fingerprint != fp {
			stale = append(stale, h)
		}
	}
	ps.mu.Unlock()
	for _, h := range stale {
		if !h.act.Retire() {
			continue
		}
		srv := h.backend.Served()
		_ = ps.store.WriteEvent(
			ctx,
			store.LevelWarn,
			store.EvtEphemeralStale,
			fmt.Sprintf(
				"source=%s container=%s keeps serving fingerprint %s to its connected clients; it stops when the last one disconnects",
				srv.DBKey,
				srv.Container,
				srv.Fingerprint,
			),
			h.target.repoID,
			h.target.wtID,
			"",
			0,
			map[string]string{
				"store": h.target.storeID, "container": srv.Container, "fingerprint": srv.Fingerprint,
				"current": current[srv.DBKey],
			},
		)
	}
}

// privateServer is the backend of one store's private server: Start
// sets the worktree up when it is dormant, then boots a mysqld on a
// copy of the template datadir; Stop removes it and its data.
type privateServer struct {
	st     *State
	life   context.Context
	target privateServerTarget

	mu  sync.Mutex
	srv store.EphemeralServer
}

func (st *State) newPrivateServer(life context.Context, target privateServerTarget) privateBackend {
	return &privateServer{st: st, life: life, target: target}
}

func (p *privateServer) Start(ctx context.Context) (string, error) {
	ctx, cancel := context.WithCancel(context.WithValue(ctx, privateStartKey{}, p.target))
	defer cancel()
	defer context.AfterFunc(p.life, cancel)()
	if err := p.ensureSetUp(ctx); err != nil {
		return "", err
	}
	id, err := resolveTaskIdentity(ctx, p.st, p.target.repoPath, p.target.wtPath)
	if err != nil {
		return "", fmt.Errorf("resolve %s for its private server: %w", p.target.wtPath, err)
	}
	if id.isMain {
		return "", fmt.Errorf("%s is the main checkout, which the shared server serves", p.target.wtPath)
	}
	env, err := p.st.Store.LoadInheritedEnv(ctx, id.wtID)
	if err != nil {
		return "", fmt.Errorf("load the environment of %s: %w", p.target.wtPath, err)
	}
	slog.Info("private server: starting for a connection", "wt", p.target.wtPath, "store", p.target.storeID)
	srv, err := prepare.StartPrivateServer(ctx, &id.cfg, p.target.wtPath, id.sl, p.st.Store,
		id.repoID, id.wtID, p.target.storeID, env)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	p.srv = srv
	p.mu.Unlock()
	return net.JoinHostPort(srv.Host, strconv.Itoa(int(srv.Port))), nil
}

// ensureSetUp runs the setup of a dormant worktree: its dependencies
// must exist before a template can be migrated.
func (p *privateServer) ensureSetUp(ctx context.Context) error {
	setUp, err := p.st.Store.WorktreeAtPathSetUp(ctx, p.target.repoPath, p.target.wtPath)
	if err != nil || setUp {
		return err
	}
	slog.Info("private server: setting the dormant worktree up before its first start; the client waits for it",
		"wt", p.target.wtPath, "store", p.target.storeID)
	env, err := p.st.Store.LoadInheritedEnvByPath(ctx, p.target.wtPath)
	if err != nil {
		return fmt.Errorf("load the environment of %s: %w", p.target.wtPath, err)
	}
	if err := SetUpWorktree(ctx, p.st, p.target.repoPath, p.target.wtPath, env, false); err != nil {
		return fmt.Errorf("set up %s for its private server: %w", p.target.wtPath, err)
	}
	return nil
}

func (p *privateServer) Stop(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.srv.Container == "" {
		return nil
	}
	if err := prepare.RetirePrivateServer(ctx, p.st.Store, p.srv); err != nil {
		return err
	}
	_ = p.st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtEphemeralRetire,
		fmt.Sprintf("source=%s container=%s", p.srv.DBKey, p.srv.Container),
		p.target.repoID, p.target.wtID, "", 0, map[string]string{
			"store": p.target.storeID, "container": p.srv.Container, "fingerprint": p.srv.Fingerprint,
		})
	p.srv = store.EphemeralServer{}
	return nil
}

func (p *privateServer) Served() store.EphemeralServer {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.srv
}
