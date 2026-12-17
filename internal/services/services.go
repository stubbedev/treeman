package services

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stubbedev/treeman/internal/activation"
	"github.com/stubbedev/treeman/internal/atomic_file"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/proc_group"
	"github.com/stubbedev/treeman/pkg/safe_go"
)

const (
	GoLabelActivator = "service:activator"
	GoLabelExit      = "service:exit"
	GoLabelFollower  = "service:follower"
	GoLabelWake      = "service:wake"

	logMaxBytes       = 10 << 20
	failureWindow     = time.Minute
	maxFailures       = 5
	restartBackoff    = time.Second
	maxRestartBackoff = 30 * time.Second
	orphanGrace       = config.DefaultServiceStop
	orphanPoll        = 20 * time.Millisecond
)

const (
	ReasonIdle      = "idle"
	ReasonRequested = "requested"
	ReasonTeardown  = "teardown"
	ReasonReload    = "reload"
	ReasonAnchor    = "anchor"
	ReasonWake      = "wake"
)

// EventKind identifies one service lifecycle event.
type EventKind int

const (
	EventStart EventKind = iota
	EventReady
	EventStop
	EventExit
	EventError
)

// Labels are the goroutine labels for the set's background work.
type Labels struct {
	Activator string
	Exit      string
	Follower  string
}

// Event is one lifecycle notification a Set delivers to SetSpec.OnEvent.
type Event struct {
	Kind       EventKind
	Service    string
	Reason     string
	ExitCode   int
	Duration   time.Duration
	Unexpected bool
	Setup      bool
	Err        error
}

// State is the runtime state of one service.
type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateBlocked  State = "blocked"
	StateFailed   State = "failed"
)

// Status is a point-in-time view of one service.
type Status struct {
	Worktree     string
	Slug         string
	Name         string
	State        State
	PublicPort   uint16
	InternalPort uint16
	PID          int
	Conns        int
	StartedAt    time.Time
	IdleAt       time.Time
	Anchor       string
	Restarts     int
	Error        string
	LogPath      string
}

// SetSpec is the resolved description of one worktree's services.
type SetSpec struct {
	WorktreeRoot string
	WorktreeID   int64
	Slug         string
	Services     map[string]config.ServiceConfig
	PublicPorts  map[string]uint16
	EnvFunc      func(ctx context.Context, service string) ([]string, error)
	BeforeStart  func(ctx context.Context) error
	LogDir       string
	OnEvent      func(Event)
	Labels       Labels
}

type setupMarker struct {
	ran bool
}

type setupMarkerKey struct{}

// MarkSetupRan records on ctx, the context passed to SetSpec.BeforeStart,
// that the start ran the worktree's setup.
func MarkSetupRan(ctx context.Context) {
	if m, ok := ctx.Value(setupMarkerKey{}).(*setupMarker); ok {
		m.ran = true
	}
}

type serviceSpec struct {
	id         string
	cfg        config.ServiceConfig
	publicPort uint16
	dir        string
	anchor     string
	logPath    string
	pidPath    string
}

// Service is one service of one worktree. It is the activation.Backend
// of a service with a port; a service without a port is started and
// stopped by its anchor.
type Service struct {
	id   string
	set  *Set
	spec serviceSpec

	opMu sync.Mutex
	mu   sync.Mutex

	act        *activation.Activator
	runCancel  context.CancelFunc
	ran        chan struct{}
	blockedErr error
	removed    bool

	state             State
	group             *proc_group.Group
	internalPort      uint16
	gen               uint64
	exitDone          chan struct{}
	startedAt         time.Time
	pendingStopReason string
	stopping          bool
	exited            bool
	crashed           bool
	backoff           *time.Timer
	exitTimes         []time.Time
	restarts          int

	beforeDone    chan struct{}
	beforePending bool
	beforeErr     error
	beforeSetup   bool

	wakeTimer *time.Timer
	wakeGen   uint64
	lastWake  time.Time

	busyErr error
}

func (s *Service) hasPort() bool {
	return s.spec.cfg.Port != ""
}

func (s *Service) isRemoved() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removed
}

func (s *Service) Start(ctx context.Context) (string, error) {
	setup, err := s.prepareBeforeStart(ctx)
	if err != nil {
		return "", err
	}
	activation.ArmReadyTimeout(ctx)
	port, err := activation.FreePort(ctx)
	if err != nil {
		return "", fmt.Errorf("service %s: %w", s.id, err)
	}
	if err := s.set.launchProcess(ctx, s, port, setup, ""); err != nil {
		return "", err
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))), nil
}

func (s *Service) ArmsReadyTimeout() {}

func (s *Service) rootAnchor() *Service {
	cur := s
	for cur.spec.anchor != "" {
		next := s.set.service(cur.spec.anchor)
		if next == nil {
			return nil
		}
		cur = next
	}
	return cur
}

func (s *Service) prepareBeforeStart(ctx context.Context) (bool, error) {
	if root := s.rootAnchor(); root != nil && root != s {
		if done, waiting, setup, err := root.followerBeforeStart(); waiting {
			if done != nil {
				select {
				case <-done:
				case <-ctx.Done():
					return false, fmt.Errorf("service %s: wait for the anchor's setup: %w", s.id, ctx.Err())
				}
				setup, err = root.completedBeforeStart()
			}
			return setup, err
		}
	}
	before := s.set.getBeforeStart()
	if before == nil {
		if s.spec.anchor == "" {
			s.finishRootBeforeStart(false, nil)
		}
		return false, nil
	}
	return s.runBeforeStart(ctx, before)
}

func (s *Service) runBeforeStart(ctx context.Context, before func(context.Context) error) (bool, error) {
	marker := &setupMarker{}
	err := before(context.WithValue(ctx, setupMarkerKey{}, marker))
	if err != nil {
		err = fmt.Errorf("service %s before start: %w", s.id, err)
	}
	if s.spec.anchor == "" {
		s.finishRootBeforeStart(marker.ran, err)
	}
	return marker.ran, err
}

func (s *Service) followerBeforeStart() (done <-chan struct{}, waiting bool, setup bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateStarting && s.state != StateRunning {
		return nil, false, false, nil
	}
	if s.beforeDone == nil {
		return nil, false, false, nil
	}
	if s.beforePending {
		return s.beforeDone, true, false, nil
	}
	return nil, true, s.beforeSetup, s.beforeErr
}

func (s *Service) completedBeforeStart() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beforeSetup, s.beforeErr
}

func (s *Service) beginRootBeforeStartLocked() {
	s.beforeDone = make(chan struct{})
	s.beforePending = true
	s.beforeErr = nil
	s.beforeSetup = false
}

func (s *Service) finishRootBeforeStart(setup bool, err error) {
	s.mu.Lock()
	done := s.beforeDone
	s.beforePending = false
	s.beforeErr = err
	s.beforeSetup = setup
	if done == nil {
		done = make(chan struct{})
		s.beforeDone = done
	}
	s.mu.Unlock()
	select {
	case <-done:
	default:
		close(done)
	}
}

func (s *Service) Stop(ctx context.Context) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	g := s.group
	done := s.exitDone
	s.stopping = true
	s.mu.Unlock()
	var err error
	if g != nil {
		err = g.Stop(ctx, time.Duration(s.spec.cfg.Stop))
	}
	if removeErr := os.Remove(s.spec.pidPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		err = errors.Join(err, fmt.Errorf("remove pidfile %s: %w", s.spec.pidPath, removeErr))
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			err = errors.Join(err, ctx.Err())
		}
	}
	s.mu.Lock()
	s.group = nil
	s.stopping = false
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("stop service %s: %w", s.id, err)
	}
	return nil
}

func (s *Set) launchProcess(ctx context.Context, svc *Service, port uint16, setup bool, reason string) error {
	env, err := s.getEnvFunc()(ctx, svc.id)
	if err != nil {
		return fmt.Errorf("service %s: %w", svc.id, err)
	}
	if port != 0 {
		env = appendEnv(env, "PORT", strconv.Itoa(int(port)))
	}
	logFile, err := svc.openLog()
	if err != nil {
		return err
	}
	g, err := proc_group.Start(proc_group.Spec{
		Shell:  svc.spec.cfg.Run,
		Dir:    svc.spec.dir,
		Env:    env,
		Stdout: logFile,
		Stderr: logFile,
	})
	_ = logFile.Close()
	if err != nil {
		return fmt.Errorf("service %s: %w", svc.id, err)
	}
	startTime, probeErr := proc_group.StartTime(g.PID())
	if probeErr != nil && !proc_group.ProcessGone(probeErr) {
		s.abortLaunch(svc, g)
		return fmt.Errorf("service %s: record its pidfile: %w", svc.id, probeErr)
	}
	if probeErr == nil {
		if err := writePidfile(svc.spec.pidPath, g.PID(), startTime); err != nil {
			s.abortLaunch(svc, g)
			return fmt.Errorf("service %s: %w", svc.id, err)
		}
	}
	done := make(chan struct{})
	svc.mu.Lock()
	svc.gen++
	gen := svc.gen
	svc.group = g
	svc.internalPort = port
	svc.exitDone = done
	svc.exited = false
	svc.crashed = false
	svc.busyErr = nil
	svc.mu.Unlock()
	s.emit(Event{Kind: EventStart, Service: svc.id, Reason: reason, Setup: setup})
	safe_go.Go(s.getLabels().Exit, svc.id, func() { s.waitExit(svc, g, gen, done) })
	return nil
}

func (s *Set) abortLaunch(svc *Service, g *proc_group.Group) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(svc.spec.cfg.Stop))
	defer cancel()
	_ = g.Stop(ctx, time.Duration(svc.spec.cfg.Stop))
	_ = os.Remove(svc.spec.pidPath)
}

func (s *Service) openLog() (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(s.spec.logPath), 0o755); err != nil {
		return nil, fmt.Errorf("service %s: create log dir: %w", s.id, err)
	}
	if fi, err := os.Stat(s.spec.logPath); err == nil && fi.Size() > logMaxBytes {
		if err := os.Rename(s.spec.logPath, s.spec.logPath+".1"); err != nil {
			return nil, fmt.Errorf("service %s: rotate log %s: %w", s.id, s.spec.logPath, err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("service %s: stat log %s: %w", s.id, s.spec.logPath, err)
	}
	f, err := os.OpenFile(s.spec.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("service %s: open log %s: %w", s.id, s.spec.logPath, err)
	}
	return f, nil
}

func appendEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+value)
}

func writePidfile(path string, pgid int, startTime uint64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create pidfile dir: %w", err)
	}
	data := []byte(strconv.Itoa(pgid) + " " + strconv.FormatUint(startTime, 10) + "\n")
	if err := atomic_file.Write(path, data, 0o644); err != nil {
		return fmt.Errorf("write pidfile %s: %w", path, err)
	}
	return nil
}

func readPidfile(path string) (pgid int, startTime uint64, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, fmt.Errorf("read pidfile %s: %w", path, err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("parse pidfile %s: want 2 fields, got %d", path, len(fields))
	}
	pgid, err = strconv.Atoi(fields[0])
	if err != nil || pgid <= 0 {
		return 0, 0, fmt.Errorf("parse pidfile %s: bad process group id %q", path, fields[0])
	}
	startTime, err = strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("parse pidfile %s: bad start time %q", path, fields[1])
	}
	return pgid, startTime, nil
}

func (s *Set) waitExit(svc *Service, g *proc_group.Group, gen uint64, done chan struct{}) {
	code, waitErr := g.Wait()
	_ = os.Remove(svc.spec.pidPath)
	svc.mu.Lock()
	current := svc.gen == gen
	var expected bool
	if current {
		svc.group = nil
		svc.internalPort = 0
		svc.exited = true
		s.cancelWakeTimerLocked(svc)
		expected = svc.stopping || svc.pendingStopReason != ""
		if svc.hasPort() {
			svc.crashed = !expected
		}
		if !svc.hasPort() {
			svc.state = StateStopped
		}
	}
	svc.mu.Unlock()
	if current {
		ev := Event{Kind: EventExit, Service: svc.id, ExitCode: code, Unexpected: !expected}
		if waitErr != nil && !expected {
			ev.Err = waitErr
		}
		s.emit(ev)
		if svc.hasPort() {
			svc.mu.Lock()
			act := svc.act
			svc.mu.Unlock()
			if act != nil {
				act.BackendExited()
			}
		} else if !expected {
			s.notifyStopped(svc)
			s.scheduleRestart(svc, gen)
		}
	}
	close(done)
}

func (s *Set) scheduleRestart(svc *Service, gen uint64) {
	if svc.isRemoved() || s.isClosed() || !s.anchorRunning(svc.spec.anchor) {
		return
	}
	now := time.Now()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.gen != gen || svc.stopping || svc.removed {
		return
	}
	cutoff := now.Add(-failureWindow)
	svc.exitTimes = slices.DeleteFunc(svc.exitTimes, func(t time.Time) bool { return t.Before(cutoff) })
	svc.exitTimes = append(svc.exitTimes, now)
	n := len(svc.exitTimes)
	if n >= maxFailures {
		svc.state = StateStopped
		err := fmt.Errorf("service %s exited %d times within a minute; not restarting it", svc.id, n)
		safe_go.Go(s.getLabels().Follower, svc.id, func() { s.emit(Event{Kind: EventError, Service: svc.id, Err: err}) })
		return
	}
	delay := min(restartBackoff<<(n-1), maxRestartBackoff)
	if svc.backoff != nil {
		svc.backoff.Stop()
	}
	svc.state = StateFailed
	svc.backoff = time.AfterFunc(delay, func() {
		safe_go.Go(s.getLabels().Follower, svc.id, func() { s.fireRestart(svc) })
	})
}

func (s *Set) fireRestart(svc *Service) {
	svc.mu.Lock()
	if svc.backoff == nil || svc.removed || svc.stopping || s.isClosed() {
		svc.mu.Unlock()
		return
	}
	svc.backoff = nil
	svc.restarts++
	svc.mu.Unlock()
	if !s.anchorRunning(svc.spec.anchor) {
		svc.mu.Lock()
		svc.state = StateStopped
		svc.mu.Unlock()
		return
	}
	_ = s.startPortless(s.bg, svc)
}

func (s *Set) cancelBackoffLocked(svc *Service) {
	if svc.backoff != nil {
		svc.backoff.Stop()
		svc.backoff = nil
	}
}

func (s *Set) startPortless(ctx context.Context, svc *Service) error {
	return s.startPortlessReason(ctx, svc, "")
}

func (s *Set) startPortlessReason(ctx context.Context, svc *Service, reason string) error {
	svc.opMu.Lock()
	defer svc.opMu.Unlock()
	svc.mu.Lock()
	if svc.removed || s.isClosed() {
		svc.mu.Unlock()
		return nil
	}
	if svc.state == StateRunning || svc.state == StateStarting {
		svc.mu.Unlock()
		return nil
	}
	s.cancelBackoffLocked(svc)
	svc.state = StateStarting
	svc.startedAt = time.Now()
	svc.mu.Unlock()
	s.notifyStarting(svc)
	setup, err := svc.prepareBeforeStart(ctx)
	if err != nil {
		s.prepareFailed(svc, err, reason)
		return err
	}
	if err := s.launchProcess(ctx, svc, 0, setup, reason); err != nil {
		s.prepareFailed(svc, err, reason)
		return err
	}
	s.markLaunched(svc)
	return nil
}

func (s *Set) markLaunched(svc *Service) {
	svc.mu.Lock()
	if svc.exited {
		svc.mu.Unlock()
		return
	}
	svc.state = StateRunning
	duration := time.Since(svc.startedAt)
	svc.mu.Unlock()
	s.emit(Event{Kind: EventReady, Service: svc.id, Duration: duration})
}

func (s *Set) prepareFailed(svc *Service, err error, reason string) {
	svc.mu.Lock()
	svc.state = StateStopped
	svc.mu.Unlock()
	s.emit(Event{Kind: EventError, Service: svc.id, Reason: reason, Err: err})
	s.notifyStopped(svc)
	if s.anchorRunning(svc.spec.anchor) {
		svc.mu.Lock()
		gen := svc.gen
		svc.mu.Unlock()
		s.scheduleRestart(svc, gen)
	}
}

func (s *Set) stopPortless(ctx context.Context, svc *Service, reason string) error {
	svc.opMu.Lock()
	defer svc.opMu.Unlock()
	svc.mu.Lock()
	s.cancelBackoffLocked(svc)
	s.cancelWakeTimerLocked(svc)
	g := svc.group
	done := svc.exitDone
	active := g != nil || svc.state == StateRunning || svc.state == StateStarting || svc.state == StateFailed
	if g != nil {
		svc.pendingStopReason = reason
		svc.stopping = true
		svc.state = StateStopping
	}
	svc.mu.Unlock()
	var err error
	if g != nil {
		err = g.Stop(ctx, time.Duration(svc.spec.cfg.Stop))
		if removeErr := os.Remove(svc.spec.pidPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove pidfile %s: %w", svc.spec.pidPath, removeErr))
		}
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				err = errors.Join(err, ctx.Err())
			}
		}
	}
	svc.mu.Lock()
	svc.pendingStopReason = ""
	svc.stopping = false
	svc.state = StateStopped
	svc.exitTimes = nil
	svc.restarts = 0
	svc.mu.Unlock()
	if active {
		s.emit(Event{Kind: EventStop, Service: svc.id, Reason: reason})
		s.notifyStopped(svc)
	}
	if err != nil {
		return fmt.Errorf("stop service %s: %w", svc.id, err)
	}
	return nil
}

func (s *Set) stopPorted(ctx context.Context, svc *Service, reason string) error {
	svc.mu.Lock()
	act := svc.act
	if act != nil {
		svc.pendingStopReason = reason
	}
	svc.mu.Unlock()
	if act == nil {
		return nil
	}
	if err := act.StopBackend(ctx); err != nil {
		return fmt.Errorf("stop service %s: %w", svc.id, err)
	}
	return nil
}

func (s *Set) onActivationEvent(svc *Service, e activation.Event) {
	if svc.isRemoved() {
		return
	}
	if e.From == e.To && e.Err != nil {
		s.emit(Event{Kind: EventError, Service: svc.id, Err: e.Err})
		return
	}
	switch e.To {
	case activation.Starting:
		svc.mu.Lock()
		svc.state = StateStarting
		svc.startedAt = time.Now()
		svc.pendingStopReason = ""
		svc.exited = false
		if svc.spec.anchor == "" {
			svc.beginRootBeforeStartLocked()
		}
		svc.mu.Unlock()
		s.notifyStarting(svc)
	case activation.Running:
		svc.mu.Lock()
		svc.state = StateRunning
		duration := time.Since(svc.startedAt)
		svc.mu.Unlock()
		s.emit(Event{Kind: EventReady, Service: svc.id, Duration: duration})
	case activation.Stopping:
		svc.mu.Lock()
		svc.state = StateStopping
		svc.mu.Unlock()
	case activation.Stopped:
		svc.mu.Lock()
		svc.state = StateStopped
		crashed := svc.crashed
		pending := svc.pendingStopReason
		svc.pendingStopReason = ""
		svc.exited = false
		svc.crashed = false
		svc.mu.Unlock()
		switch {
		case e.Err != nil:
			s.emit(Event{Kind: EventError, Service: svc.id, Err: e.Err})
		case pending != "":
			s.emit(Event{Kind: EventStop, Service: svc.id, Reason: pending})
		case !crashed:
			s.emit(Event{Kind: EventStop, Service: svc.id, Reason: ReasonIdle})
		}
		s.notifyStopped(svc)
	}
}

func (s *Set) emit(ev Event) {
	if onEvent := s.getOnEvent(); onEvent != nil {
		onEvent(ev)
	}
}

func (s *Set) isClosed() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.closed
}

func (s *Set) service(id string) *Service {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.defs[id]
}

func (s *Set) followersOf(id string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.followers[id])
}

func (s *Set) anchorRunning(anchor string) bool {
	if anchor == "" {
		return false
	}
	a := s.service(anchor)
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state == StateRunning || a.state == StateStarting
}

func (s *Set) notifyStarting(anchor *Service) {
	for _, id := range s.followersOf(anchor.id) {
		f := s.service(id)
		if f == nil {
			continue
		}
		s.sendIntent(followerIntent{start: true, svc: f})
	}
}

func (s *Set) notifyStopped(anchor *Service) {
	for _, id := range s.followersOf(anchor.id) {
		f := s.service(id)
		if f == nil {
			continue
		}
		s.sendIntent(followerIntent{svc: f})
	}
}

func (s *Set) startFollower(f *Service) {
	if f.isRemoved() || s.isClosed() {
		return
	}
	if f.hasPort() {
		f.mu.Lock()
		act := f.act
		f.mu.Unlock()
		if act == nil {
			return
		}
		_ = act.EnsureStarted(s.bg)
		return
	}
	_ = s.startPortless(s.bg, f)
}

func (s *Set) stopFollower(f *Service) {
	if f.hasPort() {
		_ = s.stopPorted(s.bg, f, ReasonAnchor)
		return
	}
	if s.outliveAnchor(f) {
		return
	}
	_ = s.stopPortless(s.bg, f, ReasonAnchor)
}

func (s *Set) outliveAnchor(f *Service) bool {
	if f.spec.cfg.Wake == nil {
		return false
	}
	f.mu.Lock()
	active := f.state == StateRunning || f.state == StateStarting
	if active {
		f.lastWake = time.Now()
	}
	f.mu.Unlock()
	if !active {
		return false
	}
	s.updateWakeTimer(f)
	return true
}
