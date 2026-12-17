package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/shellenv"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
	"github.com/stubbedev/treeman/internal/wt"
)

type serviceWorktree struct {
	repoPath, wtPath string
	repoID, wtID     int64
	slug             slug.Slug
	isMain           bool
}

type serviceManager struct {
	bg          context.Context
	store       *store.Store
	tearingDown func(wtPath string) bool

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	sets  map[string]*services.Set
}

func newServiceManager(bg context.Context, s *store.Store, tearingDown func(wtPath string) bool) *serviceManager {
	return &serviceManager{
		bg: bg, store: s, tearingDown: tearingDown,
		locks: map[string]*sync.Mutex{},
		sets:  map[string]*services.Set{},
	}
}

func (sm *serviceManager) lock(wtPath string) *sync.Mutex {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	mu, ok := sm.locks[wtPath]
	if !ok {
		mu = &sync.Mutex{}
		sm.locks[wtPath] = mu
	}
	return mu
}

func ServiceLogRoot() string {
	return filepath.Join(hooks.StateDir(), "treeman", "services")
}

func serviceLogDir(wtID int64) string {
	return filepath.Join(ServiceLogRoot(), strconv.FormatInt(wtID, 10))
}

func (sm *serviceManager) Ensure(ctx context.Context, w serviceWorktree, cfg *config.Config) error {
	lock := sm.lock(w.wtPath)
	lock.Lock()
	defer lock.Unlock()
	if sm.tearingDown(w.wtPath) {
		return nil
	}
	ports, err := sm.store.LoadWorktreePorts(ctx, w.wtID)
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
			return nil
		}
		if err := set.Reconcile(spec); err != nil {
			return fmt.Errorf("reconcile the services of %s: %w", w.wtPath, err)
		}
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
		return nil
	}
	if err := set.Reconcile(spec); err != nil {
		err = fmt.Errorf("reconcile the services of %s: %w", w.wtPath, err)
		sm.report(w, "", err)
		return err
	}
	return nil
}

func (sm *serviceManager) envFunc(w serviceWorktree, cfg *config.Config) func(ctx context.Context, service string) ([]string, error) {
	return func(ctx context.Context, service string) ([]string, error) {
		inherited, err := sm.store.LoadInheritedEnv(ctx, w.wtID)
		if err != nil {
			return nil, fmt.Errorf("load the saved environment of %s: %w", w.wtPath, err)
		}
		hw, err := wt.HookWorktree(ctx, sm.store, cfg, w.repoPath, w.wtPath, wt.Identity{
			Slug: w.slug, WtID: w.wtID, IsMain: w.isMain,
		})
		if err != nil {
			return nil, err
		}
		merged, err := shellenv.CommandEnv(ctx, inherited, w.wtPath)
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
		return shellenv.Flatten(merged), nil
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
			message = "service error"
			if ev.Err != nil {
				payload["error"] = ev.Err.Error()
				message = ev.Err.Error()
			}
		default:
			return
		}
		_ = sm.store.WriteEvent(ctx, level, eventType, message, w.repoID, w.wtID, "", durationMs, payload)
	}
}

func (sm *serviceManager) report(w serviceWorktree, service string, err error) {
	payload := map[string]any{"worktree_id": w.wtID, "service": service, "error": err.Error()}
	_ = sm.store.WriteEvent(context.WithoutCancel(sm.bg), store.LevelError, store.EvtServiceError,
		err.Error(), w.repoID, w.wtID, "", 0, payload)
}

func (sm *serviceManager) closeWorktree(ctx context.Context, wtPath string) error {
	lock := sm.lock(wtPath)
	lock.Lock()
	defer lock.Unlock()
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

func (st *State) restartServices(ctx context.Context, wtRoot string) {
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
	if err := set.Restart(ctx, names...); err != nil {
		slog.Warn("services: restart after setup", "wt", wtRoot, "err", err)
	}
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

func (st *State) ensureServicesForActive(ctx context.Context, wt store.ActiveWorktree, cfg *config.Config) error {
	row, err := st.Store.ActiveWorktreeByID(ctx, wt.ID)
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
		repoPath: wt.RepoPath, wtPath: wt.WorktreePath,
		repoID: row.RepoID, wtID: row.ID,
		slug: slug.Slug{Value: row.Slug}, isMain: row.IsMain,
	}
	return st.services.Ensure(ctx, w, &effective)
}
