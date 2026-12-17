package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/shell_env"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
	"github.com/stubbedev/treeman/internal/worktree"
)

type serviceWorktree struct {
	repoPath, wtPath string
	repoID, wtID     int64
	slug             slug.Slug
	isMain           bool
}

type serviceManager struct {
	st          *State
	bg          context.Context
	tearingDown func(wtPath string) bool

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	sets  map[string]*services.Set

	setupMu    sync.Mutex
	setupLocks map[string]*sync.Mutex

	wakeMu        sync.Mutex
	wakeWatchers  map[string]*redisWakeHandle
	wakeWorktrees map[string]map[string]wakeBinding
}

func newServiceManager(bg context.Context, st *State, tearingDown func(wtPath string) bool) *serviceManager {
	return &serviceManager{
		st: st, bg: bg, tearingDown: tearingDown,
		locks:         map[string]*sync.Mutex{},
		sets:          map[string]*services.Set{},
		setupLocks:    map[string]*sync.Mutex{},
		wakeWatchers:  map[string]*redisWakeHandle{},
		wakeWorktrees: map[string]map[string]wakeBinding{},
	}
}

func lockPath(mu *sync.Mutex, locks map[string]*sync.Mutex, key string) *sync.Mutex {
	mu.Lock()
	defer mu.Unlock()
	lock, ok := locks[key]
	if !ok {
		lock = &sync.Mutex{}
		locks[key] = lock
	}
	return lock
}

func (sm *serviceManager) lock(wtPath string) *sync.Mutex {
	return lockPath(&sm.mu, sm.locks, wtPath)
}

func (sm *serviceManager) setupLock(wtPath string) *sync.Mutex {
	return lockPath(&sm.setupMu, sm.setupLocks, wtPath)
}

func ServiceLogRoot() string {
	return services.LogRoot()
}

func serviceLogDir(wtID int64) string {
	return services.LogDir(wtID)
}

const serviceFinalizeWait = finalizeTimeout + watchdogInterval

func (sm *serviceManager) beforeStart(w serviceWorktree) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		lock := sm.setupLock(w.wtPath)
		lock.Lock()
		defer lock.Unlock()
		setUp, err := sm.settledSetUp(ctx, w)
		if err != nil || setUp {
			return err
		}
		env, err := sm.st.Store.LoadInheritedEnv(ctx, w.wtID)
		if err != nil {
			return fmt.Errorf("load the environment of %s before starting its service: %w", w.wtPath, err)
		}
		if err := SetUpWorktree(ctx, sm.st, w.repoPath, w.wtPath, env, false); err != nil {
			return fmt.Errorf("set up %s before starting its service: %w", w.wtPath, err)
		}
		services.MarkSetupRan(ctx)
		setUp, err = sm.settledSetUp(ctx, w)
		if err != nil {
			return err
		}
		if !setUp {
			return fmt.Errorf("worktree %s is still not set up after its setup ran", w.wtPath)
		}
		return nil
	}
}

func (sm *serviceManager) settledSetUp(ctx context.Context, w serviceWorktree) (bool, error) {
	if err := sm.st.WaitFinalizeCleared(ctx, w.wtPath, serviceFinalizeWait); err != nil {
		return false, fmt.Errorf("wait for the finalize of %s to end: %w", w.wtPath, err)
	}
	failure, failed, err := sm.st.Store.SetupFailure(ctx, w.wtID)
	if err != nil {
		return false, fmt.Errorf("read the setup failure of %s: %w", w.wtPath, err)
	}
	if failed {
		return false, fmt.Errorf("worktree %s: the last setup failed (%s); run `treeman worktree setup` before starting its service",
			w.wtPath, failure.Message)
	}
	setUp, err := sm.st.Store.WorktreeSetUp(ctx, w.wtID)
	if err != nil {
		return false, fmt.Errorf("read whether %s is set up: %w", w.wtPath, err)
	}
	return setUp, nil
}

func (sm *serviceManager) Ensure(ctx context.Context, w serviceWorktree, cfg *config.Config) error {
	lock := sm.lock(w.wtPath)
	lock.Lock()
	defer lock.Unlock()
	if sm.tearingDown(w.wtPath) {
		return nil
	}
	ports, err := sm.st.Store.LoadWorktreePorts(ctx, w.wtID)
	if err != nil {
		err = fmt.Errorf("read the allocated ports of %s: %w", w.wtPath, err)
		sm.report(w, "", err)
		return err
	}
	spec := services.SetSpec{
		WorktreeRoot: w.wtPath,
		WorktreeID:   w.wtID,
		Slug:         w.slug.Value,
		Services:     cfg.Services,
		PublicPorts:  ports,
		EnvFunc:      sm.envFunc(w, cfg),
		BeforeStart:  sm.beforeStart(w),
		LogDir:       serviceLogDir(w.wtID),
		OnEvent:      sm.onEvent(w),
		Labels: services.Labels{
			Activator: lblServiceActivator,
			Exit:      lblServiceExit,
			Follower:  lblServiceFollower,
		},
	}
	sm.mu.Lock()
	set := sm.sets[w.wtPath]
	if len(cfg.Services) == 0 && set != nil {
		delete(sm.sets, w.wtPath)
	}
	sm.mu.Unlock()
	if len(cfg.Services) == 0 {
		if set == nil {
			sm.reconcileWake(w, cfg)
			return nil
		}
		if err := set.Reconcile(spec); err != nil {
			return fmt.Errorf("reconcile the services of %s: %w", w.wtPath, err)
		}
		sm.reconcileWake(w, cfg)
		return set.Close(ctx)
	}
	if set == nil {
		set, err = services.NewSet(spec)
		if err != nil {
			err = fmt.Errorf("create the services of %s: %w", w.wtPath, err)
			sm.report(w, "", err)
			return err
		}
		sm.mu.Lock()
		sm.sets[w.wtPath] = set
		sm.mu.Unlock()
		sm.reconcileWake(w, cfg)
		return nil
	}
	if err := set.Reconcile(spec); err != nil {
		err = fmt.Errorf("reconcile the services of %s: %w", w.wtPath, err)
		sm.report(w, "", err)
		return err
	}
	sm.reconcileWake(w, cfg)
	return nil
}

func (sm *serviceManager) envFunc(w serviceWorktree, cfg *config.Config) func(ctx context.Context, service string) ([]string, error) {
	return func(ctx context.Context, service string) ([]string, error) {
		inherited, err := sm.st.Store.LoadInheritedEnv(ctx, w.wtID)
		if err != nil {
			return nil, fmt.Errorf("load the saved environment of %s: %w", w.wtPath, err)
		}
		hw, err := worktree.HookWorktree(ctx, sm.st.Store, cfg, w.repoPath, w.wtPath, worktree.Identity{
			Slug: w.slug, WtID: w.wtID, IsMain: w.isMain,
		})
		if err != nil {
			return nil, err
		}
		merged, err := shell_env.CommandEnv(ctx, inherited, w.wtPath)
		if err != nil {
			return nil, fmt.Errorf("service environment of %s: %w", w.wtPath, err)
		}
		maps.Copy(merged, hooks.WorktreeEnv(hw))
		svc, ok := cfg.Services[service]
		if !ok {
			return nil, fmt.Errorf("service %q is not declared for %s", service, w.wtPath)
		}
		for _, key := range slices.Sorted(maps.Keys(svc.Env)) {
			value, err := template.Render(svc.Env[key], hw.Context)
			if err != nil {
				return nil, fmt.Errorf("services.%s.env[%s]: %w", service, key, err)
			}
			merged[key] = value
		}
		return shell_env.Flatten(merged), nil
	}
}

func (sm *serviceManager) onEvent(w serviceWorktree) func(services.Event) {
	return func(ev services.Event) {
		ctx := context.WithoutCancel(sm.bg)
		payload := map[string]any{"worktree_id": w.wtID, "service": ev.Service}
		var level, eventType, message string
		var durationMs int64
		switch ev.Kind {
		case services.EventStart:
			level, eventType = store.LevelInfo, store.EvtServiceStart
			if ev.Setup {
				payload["setup"] = true
			}
			if ev.Reason != "" {
				payload["reason"] = ev.Reason
			}
			message = fmt.Sprintf("service %s started", ev.Service)
		case services.EventReady:
			level, eventType = store.LevelInfo, store.EvtServiceReady
			durationMs = ev.Duration.Milliseconds()
			payload["duration_ms"] = durationMs
			message = fmt.Sprintf("service %s ready in %s", ev.Service, ev.Duration.Round(time.Millisecond))
		case services.EventStop:
			level, eventType = store.LevelInfo, store.EvtServiceStop
			payload["reason"] = ev.Reason
			message = fmt.Sprintf("service %s stopped (%s)", ev.Service, ev.Reason)
		case services.EventExit:
			level, eventType = store.LevelInfo, store.EvtServiceExit
			if ev.Unexpected {
				level = store.LevelWarn
			}
			payload["exit_code"] = ev.ExitCode
			if ev.Err != nil {
				payload["error"] = ev.Err.Error()
			}
			message = fmt.Sprintf("service %s exited with code %d", ev.Service, ev.ExitCode)
		case services.EventError:
			level, eventType = store.LevelError, store.EvtServiceError
			if ev.Reason == services.ReasonWake {
				eventType = store.EvtServiceWakeError
			}
			message = "service error"
			if ev.Err != nil {
				payload["error"] = ev.Err.Error()
				message = ev.Err.Error()
			}
		default:
			return
		}
		_ = sm.st.Store.WriteEvent(ctx, level, eventType, message, w.repoID, w.wtID, "", durationMs, payload)
	}
}

func (sm *serviceManager) report(w serviceWorktree, service string, err error) {
	payload := map[string]any{"worktree_id": w.wtID, "service": service, "error": err.Error()}
	_ = sm.st.Store.WriteEvent(context.WithoutCancel(sm.bg), store.LevelError, store.EvtServiceError,
		err.Error(), w.repoID, w.wtID, "", 0, payload)
}

func (sm *serviceManager) get(wtPath string) *services.Set {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.sets[wtPath]
}

func (sm *serviceManager) list(ctx context.Context, repoPath, worktreePath string) ([]services.Status, error) {
	if worktreePath != "" {
		if set := sm.get(worktreePath); set != nil {
			return set.Snapshot(), nil
		}
		row, err := sm.st.Store.LookupActiveWorktreeByPath(ctx, worktreePath)
		if err != nil {
			return nil, fmt.Errorf("look up worktree %s: %w", worktreePath, err)
		}
		if row.ID == 0 {
			return nil, cli_err.Classify(cli_err.KindNotFound, fmt.Errorf("no active worktree at %s", worktreePath))
		}
		return []services.Status{}, nil
	}
	sm.mu.Lock()
	paths := slices.Sorted(maps.Keys(sm.sets))
	sets := make(map[string]*services.Set, len(paths))
	for _, path := range paths {
		sets[path] = sm.sets[path]
	}
	sm.mu.Unlock()
	repoByPath := map[string]string{}
	if repoPath != "" {
		active, err := sm.st.Store.ListActiveWorktrees(ctx)
		if err != nil {
			return nil, fmt.Errorf("list active worktrees to filter services by repo %s: %w", repoPath, err)
		}
		for _, w := range active {
			repoByPath[w.WorktreePath] = w.RepoPath
		}
	}
	out := []services.Status{}
	for _, path := range paths {
		statuses := sets[path].Snapshot()
		if repoPath != "" {
			repo, ok := repoByPath[path]
			if !ok || !strings.EqualFold(filepath.Clean(repo), filepath.Clean(repoPath)) {
				continue
			}
		}
		out = append(out, statuses...)
	}
	return out, nil
}

func (sm *serviceManager) requireSet(ctx context.Context, worktreePath string) (*services.Set, error) {
	if worktreePath == "" {
		return nil, errors.New("worktree_path is required")
	}
	if set := sm.get(worktreePath); set != nil {
		return set, nil
	}
	row, err := sm.st.Store.LookupActiveWorktreeByPath(ctx, worktreePath)
	if err != nil {
		return nil, fmt.Errorf("look up worktree %s: %w", worktreePath, err)
	}
	if row.ID == 0 {
		return nil, cli_err.Classify(cli_err.KindNotFound, fmt.Errorf("no active worktree at %s", worktreePath))
	}
	return nil, fmt.Errorf("worktree %s has no services declared", worktreePath)
}

func (sm *serviceManager) up(ctx context.Context, worktreePath string, names []string) ([]services.Status, error) {
	set, err := sm.requireSet(ctx, worktreePath)
	if err != nil {
		return nil, err
	}
	if err := set.Up(ctx, names...); err != nil {
		return nil, fmt.Errorf("start services of %s: %w", worktreePath, err)
	}
	return set.Snapshot(), nil
}

func (sm *serviceManager) down(ctx context.Context, worktreePath string, names []string) ([]services.Status, error) {
	set, err := sm.requireSet(ctx, worktreePath)
	if err != nil {
		return nil, err
	}
	if err := set.Stop(ctx, names...); err != nil {
		return nil, fmt.Errorf("stop services of %s: %w", worktreePath, err)
	}
	return set.Snapshot(), nil
}

func (sm *serviceManager) restart(ctx context.Context, worktreePath string, names []string) ([]services.Status, error) {
	set, err := sm.requireSet(ctx, worktreePath)
	if err != nil {
		return nil, err
	}
	if err := set.Restart(ctx, names...); err != nil {
		return nil, fmt.Errorf("restart services of %s: %w", worktreePath, err)
	}
	return set.Snapshot(), nil
}

func (sm *serviceManager) runningCounts() map[string]uint32 {
	sm.mu.Lock()
	sets := make(map[string]*services.Set, len(sm.sets))
	maps.Copy(sets, sm.sets)
	sm.mu.Unlock()
	if len(sets) == 0 {
		return nil
	}
	out := make(map[string]uint32, len(sets))
	for path, set := range sets {
		var n uint32
		for _, st := range set.Snapshot() {
			if st.State == services.StateRunning {
				n++
			}
		}
		out[path] = n
	}
	return out
}

func (sm *serviceManager) closeWorktree(ctx context.Context, wtPath string) error {
	lock := sm.lock(wtPath)
	lock.Lock()
	defer lock.Unlock()
	sm.closeWake(wtPath)
	sm.mu.Lock()
	set := sm.sets[wtPath]
	delete(sm.sets, wtPath)
	sm.mu.Unlock()
	if set == nil {
		return nil
	}
	return set.Close(ctx)
}

func (sm *serviceManager) closeAll(ctx context.Context) error {
	sm.closeWake("")
	sm.mu.Lock()
	sets := make([]*services.Set, 0, len(sm.sets))
	paths := slices.Sorted(maps.Keys(sm.sets))
	for _, path := range paths {
		sets = append(sets, sm.sets[path])
		delete(sm.sets, path)
	}
	sm.mu.Unlock()
	errs := make([]error, len(sets))
	var wg sync.WaitGroup
	for i, set := range sets {
		wg.Go(func() { errs[i] = set.Close(ctx) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (sm *serviceManager) running(wtPath string) []string {
	sm.mu.Lock()
	set := sm.sets[wtPath]
	sm.mu.Unlock()
	if set == nil {
		return nil
	}
	var names []string
	for _, st := range set.Snapshot() {
		if st.State == services.StateRunning {
			names = append(names, st.Name)
		}
	}
	return names
}

func (st *State) restartServices(wtRoot string) {
	names := st.services.running(wtRoot)
	if len(names) == 0 {
		return
	}
	st.services.mu.Lock()
	set := st.services.sets[wtRoot]
	st.services.mu.Unlock()
	if set == nil {
		return
	}
	safeGo(lblServiceRestart, wtRoot, func() {
		if err := set.Restart(st.services.bg, names...); err != nil {
			slog.Warn("services: restart after setup", "wt", wtRoot, "err", err)
		}
	})
}

func (st *State) ensureFinalizeServices(
	ctx context.Context,
	repoRoot, wtRoot string,
	repoID, wtID int64,
	sl slug.Slug,
	isMain bool,
	cfg *config.Config,
) {
	if err := st.services.Ensure(ctx, serviceWorktree{
		repoPath: repoRoot, wtPath: wtRoot, repoID: repoID, wtID: wtID, slug: sl, isMain: isMain,
	}, cfg); err != nil {
		slog.Warn("services: ensure", "wt", wtRoot, "err", err)
	}
}

func (st *State) reconcileFinalizePrivateServers(
	ctx context.Context,
	repoRoot, wtRoot string,
	repoID, wtID int64,
	isMain bool,
	cfg *config.Config,
) {
	st.privateServers.reconcile(ctx, privateWorktree{
		repoPath: repoRoot, wtPath: wtRoot, repoID: repoID, wtID: wtID, isMain: isMain,
	}, cfg)
}

func (st *State) CloseServices(ctx context.Context) error {
	return st.services.closeAll(ctx)
}

// SweepOrphanServices kills process groups left by a daemon crash.
func SweepOrphanServices() error {
	return services.SweepOrphans(ServiceLogRoot())
}

// EnsureWorktreeServices creates or reconciles the service set of every
// active worktree, loading each repo's config once.
func EnsureWorktreeServices(ctx context.Context, st *State) error {
	wts, err := st.Store.ListActiveWorktrees(ctx)
	if err != nil {
		return fmt.Errorf("list active worktrees for their services: %w", err)
	}
	byRepo := map[string][]store.ActiveWorktree{}
	for _, w := range wts {
		byRepo[w.RepoPath] = append(byRepo[w.RepoPath], w)
	}
	var errs []error
	for _, repoPath := range slices.Sorted(maps.Keys(byRepo)) {
		cfg, err := resolve.LoadResolved(repoPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("load the config of %s for its worktree services: %w", repoPath, err))
			continue
		}
		for _, w := range byRepo[repoPath] {
			if err := st.ensureServicesForActive(ctx, w, &cfg); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (st *State) ensureServicesForActive(ctx context.Context, active store.ActiveWorktree, cfg *config.Config) error {
	row, err := st.Store.ActiveWorktreeByID(ctx, active.ID)
	if err != nil {
		return err
	}
	if row.ID == 0 {
		return nil
	}
	effective := *cfg
	if row.IsMain {
		effective = effective.ForMain()
	}
	w := serviceWorktree{
		repoPath: active.RepoPath, wtPath: active.WorktreePath,
		repoID: row.RepoID, wtID: row.ID,
		slug: slug.Slug{Value: row.Slug}, isMain: row.IsMain,
	}
	return st.services.Ensure(ctx, w, &effective)
}
