package services

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stubbedev/treeman/internal/activation"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/pkg/safe_go"
)

// ErrClosed is returned by operations on a closed Set.
var ErrClosed = errors.New("services: set closed")

// Set supervises every service of one worktree.
type Set struct {
	root         string
	worktreeID   int64
	slug         string
	logDir       string
	envFunc      func(ctx context.Context, service string) ([]string, error)
	beforeStart  func(ctx context.Context) error
	onEvent      func(Event)
	labels       Labels
	bg           context.Context
	endBg        context.CancelFunc
	ctrlMu       sync.Mutex
	closeStarted bool

	mu        sync.RWMutex
	defs      map[string]*Service
	followers map[string][]string
	closed    bool

	intents    chan followerIntent
	dispatcher chan struct{}
	closeDone  chan struct{}
	closeErr   error
}

type followerIntent struct {
	start bool
	svc   *Service
}

func buildSpecs(spec SetSpec) (map[string]serviceSpec, map[string][]string, map[string]error, error) {
	if spec.WorktreeRoot == "" {
		return nil, nil, nil, errors.New("services: empty worktree root")
	}
	if spec.LogDir == "" {
		return nil, nil, nil, errors.New("services: empty log dir")
	}
	if spec.EnvFunc == nil {
		return nil, nil, nil, errors.New("services: nil EnvFunc")
	}
	specs := make(map[string]serviceSpec, len(spec.Services))
	blocked := map[string]error{}
	for id, cfg := range spec.Services {
		if err := validateServiceConfig(id, cfg); err != nil {
			return nil, nil, nil, err
		}
		dir, err := serviceDir(spec.WorktreeRoot, id, cfg.Cwd)
		if err != nil {
			return nil, nil, nil, err
		}
		publicPort, blockedErr := publicPortOf(spec, id, cfg.Port)
		if blockedErr != nil {
			blocked[id] = blockedErr
		}
		specs[id] = serviceSpec{
			id:         id,
			cfg:        cfg,
			publicPort: publicPort,
			dir:        dir,
			anchor:     cfg.With,
			logPath:    filepath.Join(spec.LogDir, id+".log"),
			pidPath:    filepath.Join(spec.LogDir, id+".pid"),
		}
	}
	followers := map[string][]string{}
	for _, id := range slices.Sorted(maps.Keys(specs)) {
		s := specs[id]
		if s.anchor == "" {
			continue
		}
		if err := validateWithChain(id, s.anchor, specs); err != nil {
			return nil, nil, nil, err
		}
		followers[s.anchor] = append(followers[s.anchor], id)
	}
	for id := range followers {
		slices.Sort(followers[id])
	}
	return specs, followers, blocked, nil
}

func validateServiceConfig(id string, cfg config.ServiceConfig) error {
	if !config.ServiceIDPattern.MatchString(id) {
		return fmt.Errorf("services.%s: service id must match %s", id, config.ServiceIDPattern)
	}
	if strings.TrimSpace(cfg.Run) == "" {
		return fmt.Errorf("services.%s: run is required", id)
	}
	if cfg.Port == "" && cfg.With == "" {
		return fmt.Errorf("services.%s: needs port or with", id)
	}
	if cfg.Ready <= 0 {
		return fmt.Errorf("services.%s: ready must be positive", id)
	}
	if cfg.Stop <= 0 {
		return fmt.Errorf("services.%s: stop must be positive", id)
	}
	if !cfg.Idle.Never && cfg.Idle.Duration <= 0 {
		return fmt.Errorf("services.%s: idle must be a positive duration or never", id)
	}
	if cfg.Wake != nil {
		if cfg.Port != "" {
			return fmt.Errorf("services.%s: wake is only allowed on a service without a port", id)
		}
		if cfg.Wake.Redis == nil {
			return fmt.Errorf("services.%s.wake: redis is required", id)
		}
	}
	if err := cfg.ValidateBusy(); err != nil {
		return fmt.Errorf("services.%s.busy: %w", id, err)
	}
	return nil
}

func publicPortOf(spec SetSpec, id, slot string) (uint16, error) {
	if slot == "" {
		return 0, nil
	}
	p, ok := spec.PublicPorts[slot]
	if !ok || p == 0 {
		return 0, fmt.Errorf("services.%s: port slot %q has no allocated public port", id, slot)
	}
	return p, nil
}

func serviceDir(root, id, cwd string) (string, error) {
	if cwd == "" {
		return root, nil
	}
	if filepath.IsAbs(cwd) || strings.HasPrefix(cwd, "/") || strings.HasPrefix(cwd, "\\") {
		return "", fmt.Errorf("services.%s.cwd: %q must be a relative path inside the worktree", id, cwd)
	}
	clean := filepath.Clean(cwd)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("services.%s.cwd: %q must stay inside the worktree", id, cwd)
	}
	return filepath.Join(root, clean), nil
}

func validateWithChain(id, with string, specs map[string]serviceSpec) error {
	seen := map[string]bool{id: true}
	cur := with
	for {
		if seen[cur] {
			return fmt.Errorf("services.%s: with forms a cycle through %q", id, cur)
		}
		seen[cur] = true
		target, ok := specs[cur]
		if !ok {
			return fmt.Errorf("services.%s: with names unknown service %q", id, cur)
		}
		if target.cfg.Port != "" && target.anchor == "" {
			return nil
		}
		if target.anchor == "" {
			return fmt.Errorf("services.%s: with %q has no port in its chain", id, with)
		}
		cur = target.anchor
	}
}

// NewSet validates spec, builds the with graph and starts listening on
// every public port. A service whose port cannot be bound is recorded
// as blocked and reported through OnEvent.
func NewSet(spec SetSpec) (*Set, error) {
	specs, followers, blocked, err := buildSpecs(spec)
	if err != nil {
		return nil, err
	}
	bg, endBg := context.WithCancel(context.Background())
	s := &Set{
		root:        spec.WorktreeRoot,
		worktreeID:  spec.WorktreeID,
		slug:        spec.Slug,
		logDir:      spec.LogDir,
		envFunc:     spec.EnvFunc,
		beforeStart: spec.BeforeStart,
		onEvent:     spec.OnEvent,
		bg:          bg,
		endBg:       endBg,
		defs:        make(map[string]*Service, len(specs)),
		followers:   followers,
		intents:     make(chan followerIntent, 256),
		dispatcher:  make(chan struct{}),
		closeDone:   make(chan struct{}),
	}
	for id, ns := range specs {
		svc := &Service{id: id, set: s, spec: ns, state: StateStopped}
		if ns.cfg.Port != "" {
			if be, isBlocked := blocked[id]; isBlocked {
				svc.blockedErr = be
				svc.state = StateBlocked
			}
		}
		s.defs[id] = svc
	}
	safe_go.Go(s.labels.Follower, "dispatcher", s.dispatch)
	for _, id := range slices.Sorted(maps.Keys(s.defs)) {
		svc := s.defs[id]
		if !svc.hasPort() {
			continue
		}
		if be := svc.blockedErr; be != nil {
			s.emit(Event{Kind: EventError, Service: id, Err: be})
			continue
		}
		if err := s.createActivator(svc); err != nil {
			svc.mu.Lock()
			svc.blockedErr = err
			svc.state = StateBlocked
			svc.mu.Unlock()
			s.emit(Event{Kind: EventError, Service: id, Err: err})
		}
	}
	return s, nil
}

func setLabels(l Labels) Labels {
	if l.Activator == "" {
		l.Activator = GoLabelActivator
	}
	if l.Exit == "" {
		l.Exit = GoLabelExit
	}
	if l.Follower == "" {
		l.Follower = GoLabelFollower
	}
	return l
}

func (s *Set) dispatch() {
	defer close(s.dispatcher)
	for {
		select {
		case <-s.bg.Done():
			return
		case in := <-s.intents:
			if s.isClosed() {
				continue
			}
			if in.start {
				s.startFollower(in.svc)
			} else {
				s.stopFollower(in.svc)
			}
		}
	}
}

func (s *Set) sendIntent(in followerIntent) {
	select {
	case s.intents <- in:
	case <-s.bg.Done():
	case <-s.dispatcher:
	}
}

func (s *Set) getEnvFunc() func(ctx context.Context, service string) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.envFunc
}

func (s *Set) getBeforeStart() func(ctx context.Context) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.beforeStart
}

func (s *Set) getOnEvent() func(Event) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.onEvent
}

func (s *Set) getLabels() Labels {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.labels
}

func (s *Set) createActivator(svc *Service) error {
	port := svc.spec.publicPort
	if port == 0 {
		return fmt.Errorf("services.%s: no allocated public port", svc.id)
	}
	var idle time.Duration
	if !svc.spec.cfg.Idle.Never {
		idle = svc.spec.cfg.Idle.Duration
	}
	listen := []string{
		net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))),
		net.JoinHostPort("::1", strconv.Itoa(int(port))),
	}
	opts := activation.Options{
		Listen:       listen,
		Idle:         idle,
		ReadyTimeout: time.Duration(svc.spec.cfg.Ready),
		OnEvent:      func(e activation.Event) { s.onActivationEvent(svc, e) },
	}
	if svc.spec.cfg.Busy != "" {
		opts.Busy = func(ctx context.Context) bool { return s.busy(ctx, svc) }
	}
	act, err := activation.New(s.bg, opts, svc)
	if err != nil {
		return fmt.Errorf("services.%s: listen on port %d: %w", svc.id, port, err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	svc.mu.Lock()
	svc.act = act
	svc.runCancel = cancel
	svc.ran = ran
	svc.blockedErr = nil
	svc.state = StateStopped
	svc.mu.Unlock()
	safe_go.Go(s.labels.Activator, svc.id, func() {
		defer close(ran)
		if err := act.Run(runCtx); err != nil && !errors.Is(err, activation.ErrClosed) {
			s.emit(Event{Kind: EventError, Service: svc.id, Err: err})
		}
	})
	return nil
}

func (s *Set) closeActivator(ctx context.Context, svc *Service) error {
	svc.mu.Lock()
	act := svc.act
	cancel := svc.runCancel
	ran := svc.ran
	svc.act = nil
	svc.runCancel = nil
	svc.ran = nil
	svc.mu.Unlock()
	if act == nil {
		return nil
	}
	err := act.Close(ctx)
	if cancel != nil {
		cancel()
	}
	if ran != nil {
		<-ran
	}
	if err != nil {
		return fmt.Errorf("close the activator of service %s: %w", svc.id, err)
	}
	return nil
}

func sameServiceSpec(a, b serviceSpec) bool {
	return a.cfg.Run == b.cfg.Run &&
		a.cfg.Cwd == b.cfg.Cwd &&
		maps.Equal(a.cfg.Env, b.cfg.Env) &&
		a.cfg.Port == b.cfg.Port &&
		a.cfg.With == b.cfg.With &&
		a.cfg.Idle == b.cfg.Idle &&
		a.cfg.Ready == b.cfg.Ready &&
		a.cfg.Stop == b.cfg.Stop &&
		sameWake(a.cfg.Wake, b.cfg.Wake) &&
		a.cfg.Busy == b.cfg.Busy &&
		a.publicPort == b.publicPort &&
		a.dir == b.dir &&
		a.logPath == b.logPath &&
		a.pidPath == b.pidPath
}

func sameWake(a, b *config.WakeConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Redis == nil || b.Redis == nil {
		return a.Redis == b.Redis
	}
	return *a.Redis == *b.Redis
}

func serviceActive(svc *Service) bool {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	return svc.group != nil || svc.state == StateRunning || svc.state == StateStarting ||
		svc.state == StateStopping || svc.state == StateFailed
}

// Reconcile makes the set match newSpec: removed and changed services
// are stopped, changed ones that were running are started again, and
// new listeners are created.
func (s *Set) Reconcile(newSpec SetSpec) error {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.isClosed() {
		return ErrClosed
	}
	specs, followers, blocked, err := buildSpecs(newSpec)
	if err != nil {
		return fmt.Errorf("reconcile services of %s: %w", s.root, err)
	}
	old := s.snapshotDefs()
	restart := s.retireChanged(old, specs)
	newDefs := s.installDefs(old, specs, followers, newSpec)
	s.activateChanged(newDefs, old, specs, blocked)
	s.startChanged(newDefs, old, specs, restart)
	return nil
}

func (s *Set) snapshotDefs() map[string]*Service {
	old := map[string]*Service{}
	s.mu.RLock()
	maps.Copy(old, s.defs)
	s.mu.RUnlock()
	return old
}

func (s *Set) retireChanged(old map[string]*Service, specs map[string]serviceSpec) map[string]bool {
	restart := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(old)) {
		oldSvc := old[id]
		ns, present := specs[id]
		if present && sameServiceSpec(oldSvc.spec, ns) {
			continue
		}
		if present && serviceActive(oldSvc) {
			restart[id] = true
		}
		if err := s.stopService(s.bg, oldSvc, ReasonReload); err != nil {
			s.emit(Event{Kind: EventError, Service: id, Err: err})
		}
		if err := s.closeActivator(s.bg, oldSvc); err != nil {
			s.emit(Event{Kind: EventError, Service: id, Err: err})
		}
	}
	return restart
}

func (s *Set) installDefs(
	old map[string]*Service,
	specs map[string]serviceSpec,
	followers map[string][]string,
	newSpec SetSpec,
) map[string]*Service {
	newDefs := make(map[string]*Service, len(specs))
	for id, ns := range specs {
		if oldSvc := old[id]; oldSvc != nil && sameServiceSpec(oldSvc.spec, ns) {
			newDefs[id] = oldSvc
			continue
		}
		newDefs[id] = &Service{id: id, set: s, spec: ns, state: StateStopped}
	}
	s.mu.Lock()
	s.envFunc = newSpec.EnvFunc
	s.beforeStart = newSpec.BeforeStart
	s.onEvent = newSpec.OnEvent
	s.labels = setLabels(newSpec.Labels)
	s.logDir = newSpec.LogDir
	for id, oldSvc := range old {
		if newDefs[id] != oldSvc {
			oldSvc.mu.Lock()
			oldSvc.removed = true
			oldSvc.mu.Unlock()
		}
	}
	s.defs = newDefs
	s.followers = followers
	s.mu.Unlock()
	return newDefs
}

func (s *Set) activateChanged(
	newDefs map[string]*Service,
	old map[string]*Service,
	specs map[string]serviceSpec,
	blocked map[string]error,
) {
	for _, id := range slices.Sorted(maps.Keys(specs)) {
		svc := newDefs[id]
		if old[id] == svc {
			svc.mu.Lock()
			blockedErr := svc.blockedErr
			svc.mu.Unlock()
			if svc.hasPort() && blockedErr != nil {
				_ = s.rebind(svc)
			}
			continue
		}
		if !svc.hasPort() {
			continue
		}
		if be := blocked[id]; be != nil {
			s.markBlocked(svc, be)
			continue
		}
		if err := s.createActivator(svc); err != nil {
			s.markBlocked(svc, err)
		}
	}
}

func (s *Set) markBlocked(svc *Service, err error) {
	svc.mu.Lock()
	svc.blockedErr = err
	svc.state = StateBlocked
	svc.mu.Unlock()
	s.emit(Event{Kind: EventError, Service: svc.id, Err: err})
}

func (s *Set) startChanged(
	newDefs map[string]*Service,
	old map[string]*Service,
	specs map[string]serviceSpec,
	restart map[string]bool,
) {
	for _, id := range slices.Sorted(maps.Keys(specs)) {
		svc := newDefs[id]
		if old[id] == svc {
			continue
		}
		wasOld := old[id] != nil
		if wasOld && restart[id] || !wasOld && svc.spec.anchor != "" && s.anchorRunning(svc.spec.anchor) {
			if err := s.startService(s.bg, svc); err != nil {
				s.emit(Event{Kind: EventError, Service: id, Err: err})
			}
		}
	}
}

func (s *Set) startService(ctx context.Context, svc *Service) error {
	if svc.hasPort() {
		svc.mu.Lock()
		act := svc.act
		svc.mu.Unlock()
		if act == nil {
			return fmt.Errorf("service %s: no listener is bound for its public port", svc.id)
		}
		if err := act.EnsureStarted(ctx); err != nil {
			return fmt.Errorf("start service %s: %w", svc.id, err)
		}
		return nil
	}
	return s.startPortless(ctx, svc)
}

func (s *Set) stopService(ctx context.Context, svc *Service, reason string) error {
	if svc.hasPort() {
		return s.stopPorted(ctx, svc, reason)
	}
	return s.stopPortless(ctx, svc, reason)
}

func (s *Set) rebind(svc *Service) error {
	svc.mu.Lock()
	if svc.act != nil {
		svc.mu.Unlock()
		return nil
	}
	svc.mu.Unlock()
	if err := s.createActivator(svc); err != nil {
		svc.mu.Lock()
		svc.blockedErr = err
		svc.state = StateBlocked
		svc.mu.Unlock()
		s.emit(Event{Kind: EventError, Service: svc.id, Err: err})
		return err
	}
	return nil
}

// Up starts the named services, retrying a blocked public port first.
// An empty names list targets every service.
func (s *Set) Up(ctx context.Context, names ...string) error {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.isClosed() {
		return ErrClosed
	}
	targets, err := s.targets(names)
	if err != nil {
		return err
	}
	for _, svc := range targets {
		if err := s.upWithAnchors(ctx, svc); err != nil {
			return err
		}
	}
	return nil
}

func (s *Set) upWithAnchors(ctx context.Context, svc *Service) error {
	if svc.spec.anchor != "" {
		if anchor := s.service(svc.spec.anchor); anchor != nil {
			if err := s.upWithAnchors(ctx, anchor); err != nil {
				return err
			}
		}
	}
	return s.upOne(ctx, svc, "")
}

func (s *Set) upOne(ctx context.Context, svc *Service, reason string) error {
	if !svc.hasPort() {
		svc.mu.Lock()
		svc.exitTimes = nil
		svc.restarts = 0
		svc.mu.Unlock()
		return s.startPortlessReason(ctx, svc, reason)
	}
	svc.mu.Lock()
	act := svc.act
	svc.mu.Unlock()
	if act == nil {
		if err := s.rebind(svc); err != nil {
			return err
		}
	}
	return s.startService(ctx, svc)
}

// Wake starts a portless wake service without starting its anchor and
// resets its idle timer for the next wake event.
func (s *Set) Wake(ctx context.Context, name string) error {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.isClosed() {
		return ErrClosed
	}
	targets, err := s.targets([]string{name})
	if err != nil {
		return err
	}
	svc := targets[0]
	if svc.hasPort() {
		return fmt.Errorf("service %s: wake requires a service without a port", svc.id)
	}
	if svc.spec.cfg.Wake == nil {
		return fmt.Errorf("service %s: wake is not declared", svc.id)
	}
	svc.mu.Lock()
	svc.lastWake = time.Now()
	svc.mu.Unlock()
	if err := s.upOne(ctx, svc, ReasonWake); err != nil {
		s.cancelWakeTimer(svc)
		return err
	}
	s.updateWakeTimer(svc)
	return nil
}

func (s *Set) updateWakeTimer(svc *Service) {
	if s.anchorRunning(svc.spec.anchor) {
		s.cancelWakeTimer(svc)
		return
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	s.cancelWakeTimerLocked(svc)
	if svc.spec.cfg.Wake == nil || svc.spec.cfg.Idle.Never || svc.removed {
		return
	}
	idle := svc.spec.cfg.Idle.Duration
	if idle <= 0 {
		return
	}
	gen := svc.wakeGen
	svc.wakeTimer = time.AfterFunc(idle, func() { s.onWakeIdle(svc, gen) })
}

func (s *Set) cancelWakeTimer(svc *Service) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	s.cancelWakeTimerLocked(svc)
}

func (s *Set) cancelWakeTimerLocked(svc *Service) {
	svc.wakeGen++
	if svc.wakeTimer != nil {
		svc.wakeTimer.Stop()
		svc.wakeTimer = nil
	}
}

func (s *Set) onWakeIdle(svc *Service, gen uint64) {
	if !s.wakeIdleDue(svc, gen) {
		return
	}
	if svc.spec.cfg.Busy != "" && s.busy(s.bg, svc) {
		s.rearmWakeTimer(svc, gen, svc.spec.cfg.Idle.Duration)
		return
	}
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.isClosed() || !svc.wakeTimerCurrent(gen) || s.anchorRunning(svc.spec.anchor) {
		return
	}
	if err := s.stopService(s.bg, svc, ReasonIdle); err != nil {
		s.emit(Event{Kind: EventError, Service: svc.id, Err: err})
	}
}

func (s *Set) wakeIdleDue(svc *Service, gen uint64) bool {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.isClosed() {
		return false
	}
	svc.mu.Lock()
	if svc.wakeGen != gen || svc.removed {
		svc.mu.Unlock()
		return false
	}
	svc.wakeTimer = nil
	idle := svc.spec.cfg.Idle.Duration
	last := svc.lastWake
	svc.mu.Unlock()
	if svc.spec.cfg.Idle.Never {
		return false
	}
	if remaining := idle - time.Since(last); remaining > 0 {
		s.rearmWakeTimer(svc, gen, remaining)
		return false
	}
	return !s.anchorRunning(svc.spec.anchor)
}

func (s *Set) rearmWakeTimer(svc *Service, gen uint64, after time.Duration) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.wakeGen == gen && !svc.removed && svc.wakeTimer == nil {
		svc.wakeTimer = time.AfterFunc(after, func() { s.onWakeIdle(svc, gen) })
	}
}

func (svc *Service) wakeTimerCurrent(gen uint64) bool {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	return svc.wakeGen == gen && !svc.removed && svc.wakeTimer == nil
}

// Stop stops the named services, leaving their listeners in place. An
// empty names list targets every service.
func (s *Set) Stop(ctx context.Context, names ...string) error {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.isClosed() {
		return ErrClosed
	}
	targets, err := s.targets(names)
	if err != nil {
		return err
	}
	var errs []error
	for _, svc := range targets {
		if err := s.stopService(ctx, svc, ReasonRequested); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Restart stops and starts the named services. An empty names list
// targets every service.
func (s *Set) Restart(ctx context.Context, names ...string) error {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.isClosed() {
		return ErrClosed
	}
	targets, err := s.targets(names)
	if err != nil {
		return err
	}
	var errs []error
	for _, svc := range targets {
		svc.mu.Lock()
		svc.exitTimes = nil
		svc.restarts = 0
		svc.mu.Unlock()
		if err := s.stopService(ctx, svc, ReasonRequested); err != nil {
			errs = append(errs, err)
		}
	}
	for _, svc := range targets {
		if err := s.upWithAnchors(ctx, svc); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Set) targets(names []string) ([]*Service, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(names) == 0 {
		out := make([]*Service, 0, len(s.defs))
		for _, id := range slices.Sorted(maps.Keys(s.defs)) {
			out = append(out, s.defs[id])
		}
		return out, nil
	}
	out := make([]*Service, 0, len(names))
	for _, name := range names {
		svc, ok := s.defs[name]
		if !ok {
			return nil, fmt.Errorf("unknown service %q", name)
		}
		out = append(out, svc)
	}
	return out, nil
}

// Snapshot returns the current status of every service, ordered by
// service name.
func (s *Set) Snapshot() []Status {
	s.mu.RLock()
	root, slug := s.root, s.slug
	defs := make([]*Service, 0, len(s.defs))
	for _, id := range slices.Sorted(maps.Keys(s.defs)) {
		defs = append(defs, s.defs[id])
	}
	s.mu.RUnlock()
	out := make([]Status, 0, len(defs))
	for _, svc := range defs {
		svc.mu.Lock()
		st := Status{
			Worktree:     root,
			Slug:         slug,
			Name:         svc.id,
			State:        svc.state,
			PublicPort:   svc.spec.publicPort,
			InternalPort: svc.internalPort,
			Anchor:       svc.spec.anchor,
			Restarts:     svc.restarts,
			LogPath:      svc.spec.logPath,
		}
		if svc.group != nil {
			st.PID = svc.group.PID()
		}
		switch {
		case svc.blockedErr != nil:
			st.Error = svc.blockedErr.Error()
		case svc.busyErr != nil:
			st.Error = svc.busyErr.Error()
		}
		if svc.state == StateStarting || svc.state == StateRunning || svc.state == StateStopping {
			st.StartedAt = svc.startedAt
		}
		act := svc.act
		svc.mu.Unlock()
		if act != nil {
			st.Conns = act.Conns()
			st.IdleAt = act.IdleAt()
		}
		out = append(out, st)
	}
	return out
}

// Close stops every service, closes every listener and waits for every
// goroutine this set started.
func (s *Set) Close(ctx context.Context) error {
	s.ctrlMu.Lock()
	if s.closeStarted {
		done := s.closeDone
		s.ctrlMu.Unlock()
		select {
		case <-done:
			s.mu.RLock()
			err := s.closeErr
			s.mu.RUnlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.closeStarted = true
	s.mu.Lock()
	s.closed = true
	defs := make([]*Service, 0, len(s.defs))
	for _, id := range slices.Sorted(maps.Keys(s.defs)) {
		defs = append(defs, s.defs[id])
	}
	s.mu.Unlock()
	s.ctrlMu.Unlock()
	s.endBg()

	var wg sync.WaitGroup
	errs := make([]error, len(defs))
	for i, svc := range defs {
		wg.Go(func() {
			errs[i] = s.closeOne(ctx, svc)
		})
	}
	wg.Wait()
	<-s.dispatcher
	err := errors.Join(errs...)
	s.mu.Lock()
	s.closeErr = err
	s.mu.Unlock()
	close(s.closeDone)
	return err
}

func (s *Set) closeOne(ctx context.Context, svc *Service) error {
	stopErr := s.stopService(ctx, svc, ReasonTeardown)
	svc.mu.Lock()
	svc.removed = true
	svc.mu.Unlock()
	closeErr := s.closeActivator(ctx, svc)
	return errors.Join(stopErr, closeErr)
}
