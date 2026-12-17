package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sync/errgroup"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/store"
)

const globalConfigScope = ""

// ConfigReloader watches the YAML files that feed `resolve.LoadResolved`
// and reacts to edits by invalidating the resolved-config cache and
// restarting the per-repo watchers that snapshotted their config at
// boot (worktree fsnotify watchers, lifecycle
// watcher).
//
// Two reload entry points:
//
//   - fsnotify events on the watched directories (debounced 500ms).
//   - explicit `ReloadAll` / `ReloadRepo` calls — invoked by SIGHUP and
//     by the `config_reload` RPC.
//
// Directories — not individual files — are added to the fsnotify
// watcher. Most editors (vim's atomic rename, `yamlpatch.AtomicWrite`)
// replace `.treeman.yaml` via rename, which breaks file-level watches
// because the new inode isn't the one being watched. Watching the
// parent and filtering by basename catches every write pattern.
type ConfigReloader struct {
	st       *State
	fsw      *fsnotify.Watcher
	debounce time.Duration

	mu         sync.Mutex
	dirRefs    map[string]int                 // dir → refcount across watched files
	fileScopes map[string]map[string]struct{} // config file → scopes watching it
	scopeFiles map[string]map[string]struct{} // scope (global "" or repo path) → config files
	repos      map[string]struct{}            // repos currently tracked

	timersMu sync.Mutex
	timers   map[string]*time.Timer // debounce keyed by globalConfigScope or repoPath

	// reloadLksMu guards reloadLks. Per-repo mutexes serialise
	// concurrent reloadOne goroutines against the same repo so a
	// SIGHUP + RPC + fsnotify burst can't fire three overlapping
	// EnrollMainWorktree / unregister / re-spawn sequences on the
	// same target. Without serialisation the watcher restart can
	// race the worktrees row teardown and leak goroutines.
	reloadLksMu sync.Mutex
	reloadLks   map[string]*sync.Mutex
}

// NewConfigReloader creates the watcher and pre-registers the
// directories of the global config files LoadGlobal reads. Repo
// config files are added later via `AddRepo`. Returns a non-nil error
// only when fsnotify itself fails to start.
func NewConfigReloader(st *State) (*ConfigReloader, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	cr := &ConfigReloader{
		st:         st,
		fsw:        fsw,
		debounce:   500 * time.Millisecond,
		dirRefs:    map[string]int{},
		fileScopes: map[string]map[string]struct{}{},
		scopeFiles: map[string]map[string]struct{}{},
		repos:      map[string]struct{}{},
		timers:     map[string]*time.Timer{},
		reloadLks:  map[string]*sync.Mutex{},
	}
	if gp, ok := config.GlobalConfigPath(); ok {
		_ = os.MkdirAll(filepath.Dir(gp), 0o755)
		_, files, _ := config.LoadGlobalFiles()
		if len(files) == 0 {
			files = []string{gp}
		}
		cr.mu.Lock()
		cr.setScopeFilesLocked(globalConfigScope, files)
		cr.mu.Unlock()
	}
	return cr, nil
}

// Start spawns the fsnotify drain loop. The loop exits when ctx is
// cancelled — that closes the underlying watcher.
func (cr *ConfigReloader) Start(ctx context.Context) {
	safeGo(lblConfigReload, "", func() { cr.loop(ctx) })
}

// AddRepo begins watching every config file feeding `repoPath`,
// including its included fragments and hierarchical worktree
// fragments. Idempotent — a repo already tracked is a no-op. Called
// both from boot (for every row in `repos`) and from
// `startRepoWatcher` so newly-enrolled repos pick up live edits.
func (cr *ConfigReloader) AddRepo(repoPath string) {
	if cr == nil || repoPath == "" {
		return
	}
	cr.mu.Lock()
	if _, ok := cr.repos[repoPath]; ok {
		cr.mu.Unlock()
		return
	}
	cr.repos[repoPath] = struct{}{}
	cr.mu.Unlock()
	cr.refreshRepoScope(repoPath)
}

// RemoveRepo stops watching `repoPath`'s config files. Idempotent.
func (cr *ConfigReloader) RemoveRepo(repoPath string) {
	if cr == nil || repoPath == "" {
		return
	}
	cr.mu.Lock()
	defer cr.mu.Unlock()
	if _, ok := cr.repos[repoPath]; !ok {
		return
	}
	delete(cr.repos, repoPath)
	cr.setScopeFilesLocked(repoPath, nil)
}

func (cr *ConfigReloader) refreshRepoScope(repoPath string) {
	_, files, _ := config.LoadLayeredFiles(repoPath)
	if cr.st != nil && cr.st.Store != nil && cr.st.BgCtx != nil {
		if wts, err := cr.st.Store.ListActiveWorktrees(cr.st.BgCtx); err == nil {
			for _, wt := range wts {
				if wt.RepoPath != repoPath {
					continue
				}
				_, wtFiles, _ := config.LoadLayeredForWorktreeFiles(repoPath, wt.WorktreePath)
				files = append(files, wtFiles...)
			}
		}
	}
	cr.mu.Lock()
	if _, ok := cr.repos[repoPath]; ok {
		cr.setScopeFilesLocked(repoPath, files)
	}
	cr.mu.Unlock()
}

func watchPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(abs)
}

func (cr *ConfigReloader) setScopeFilesLocked(scope string, files []string) {
	want := make(map[string]struct{}, len(files))
	for _, f := range files {
		want[watchPath(f)] = struct{}{}
	}
	have := cr.scopeFiles[scope]
	for _, f := range slices.Sorted(maps.Keys(have)) {
		if _, ok := want[f]; !ok {
			cr.removeFileLocked(scope, f)
		}
	}
	next := make(map[string]struct{}, len(want))
	for f := range have {
		if _, ok := want[f]; ok {
			next[f] = struct{}{}
		}
	}
	for _, f := range slices.Sorted(maps.Keys(want)) {
		if _, ok := have[f]; ok {
			continue
		}
		if cr.addFileLocked(scope, f) {
			next[f] = struct{}{}
		}
	}
	if len(next) == 0 {
		delete(cr.scopeFiles, scope)
		return
	}
	cr.scopeFiles[scope] = next
}

func (cr *ConfigReloader) addFileLocked(scope, file string) bool {
	if _, ok := cr.fileScopes[file][scope]; ok {
		return true
	}
	dir := filepath.Dir(file)
	if cr.dirRefs[dir] == 0 {
		if err := cr.fsw.Add(dir); err != nil {
			slog.Warn("config reloader: fsnotify add failed", "dir", dir, "err", err)
			return false
		}
	}
	cr.dirRefs[dir]++
	scopes := cr.fileScopes[file]
	if scopes == nil {
		scopes = map[string]struct{}{}
		cr.fileScopes[file] = scopes
	}
	scopes[scope] = struct{}{}
	return true
}

func (cr *ConfigReloader) removeFileLocked(scope, file string) {
	scopes := cr.fileScopes[file]
	delete(scopes, scope)
	if len(scopes) == 0 {
		delete(cr.fileScopes, file)
	}
	dir := filepath.Dir(file)
	cr.dirRefs[dir]--
	if cr.dirRefs[dir] <= 0 {
		delete(cr.dirRefs, dir)
		_ = cr.fsw.Remove(dir)
	}
}

func (cr *ConfigReloader) loop(ctx context.Context) {
	defer func() { _ = cr.fsw.Close() }()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-cr.fsw.Events:
			if !ok {
				return
			}
			if !isInterestingConfigEvent(ev) {
				continue
			}
			cr.scheduleEvent(ev.Name)
		case err, ok := <-cr.fsw.Errors:
			if !ok {
				return
			}
			slog.Warn("config reloader: fsnotify error", "err", err)
		}
	}
}

// isInterestingConfigEvent filters out chmod and unrelated fsnotify
// operations. Relevance is decided by the watched file set, not by a
// hard-coded basename list.
func isInterestingConfigEvent(ev fsnotify.Event) bool {
	return ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Remove|fsnotify.Rename) != 0
}

func (cr *ConfigReloader) scheduleEvent(name string) {
	path := watchPath(name)
	cr.mu.Lock()
	var scopes []string
	hasGlobal := false
	for scope := range cr.fileScopes[path] {
		if scope == globalConfigScope {
			hasGlobal = true
			continue
		}
		if _, ok := cr.repos[scope]; ok {
			scopes = append(scopes, scope)
		}
	}
	cr.mu.Unlock()
	if hasGlobal {
		cr.scheduleReload(globalConfigScope)
		return
	}
	slices.Sort(scopes)
	for _, scope := range scopes {
		cr.scheduleReload(scope)
	}
}

// scheduleReload debounces a reload per scope. The empty scope
// reloads the global config and all repos; a repo path reloads just
// that repo.
func (cr *ConfigReloader) scheduleReload(scope string) {
	cr.timersMu.Lock()
	if t, ok := cr.timers[scope]; ok {
		t.Stop()
	}
	cr.timers[scope] = time.AfterFunc(cr.debounce, func() {
		cr.timersMu.Lock()
		delete(cr.timers, scope)
		cr.timersMu.Unlock()
		bg := cr.st.BgCtx
		if scope == globalConfigScope {
			_ = cr.ReloadAll(bg)
		} else {
			_ = cr.ReloadRepo(bg, scope)
		}
	})
	cr.timersMu.Unlock()
}

// ReloadAll invalidates the resolved-config cache and reloads watchers
// for every registered repo. Invoked by the global-dir fsnotify path
// and by SIGHUP / `config_reload` RPC with empty repo path. Repos
// reload concurrently (bounded): each one re-pays a full addAllDirs
// walk per worktree, and serialising them made a reload of a
// many-worktree setup take the sum instead of the max. A config that
// fails to load keeps the watchers it had; every such failure is
// recorded as an error event and returned.
func (cr *ConfigReloader) ReloadAll(ctx context.Context) error {
	resolve.InvalidateConfigCache()
	globalErr := cr.reloadGlobal(ctx)
	paths, err := cr.st.Store.ListRepoPaths(ctx)
	if err != nil {
		return errors.Join(globalErr, fmt.Errorf("config reload: list repos: %w", err))
	}
	errs := make([]error, len(paths), len(paths)+1)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(4)
	for i, p := range paths {
		g.Go(func() error {
			errs[i] = cr.reloadRepoOrReport(gctx, p)
			return nil
		})
	}
	_ = g.Wait()
	_ = cr.st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtConfigReload,
		"config reload restarted watchers (all repos)", 0, 0, "", 0,
		map[string]string{"scope": "all"})
	errs = append(errs, globalErr)
	return errors.Join(errs...)
}

func (cr *ConfigReloader) reloadGlobal(ctx context.Context) error {
	gcfg, files, err := config.LoadGlobalFiles()
	cr.mu.Lock()
	cr.setScopeFilesLocked(globalConfigScope, files)
	cr.mu.Unlock()
	if err != nil {
		err = fmt.Errorf("config reload kept daemon.lifecycle_slots and notifications unchanged: %w", err)
		cr.reportReloadFailure(ctx, err, map[string]string{"scope": "global"})
		return err
	}
	cr.st.lifecycleSlots.resize(gcfg.Daemon.LifecycleSlots)
	RegisterNotifier(cr.st, gcfg.Notifications)
	return nil
}

// ReloadRepo invalidates the resolved-config cache and reloads the
// per-repo watchers for one repo. A config that fails to load keeps the
// watchers it had; the failure is recorded as an error event and
// returned.
func (cr *ConfigReloader) ReloadRepo(ctx context.Context, repoPath string) error {
	resolve.InvalidateConfigCache()
	if err := cr.reloadRepoOrReport(ctx, repoPath); err != nil {
		return err
	}
	_ = cr.st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtConfigReload,
		"config reload restarted watchers", 0, 0, "", 0,
		map[string]string{"repo": repoPath})
	return nil
}

func (cr *ConfigReloader) reloadRepoOrReport(ctx context.Context, repoPath string) error {
	err := cr.reloadOne(ctx, repoPath)
	if err != nil {
		cr.reportReloadFailure(ctx, err, map[string]string{"repo": repoPath})
	}
	return err
}

// reportReloadFailure records a reload that kept the running watchers
// because a config failed to load, carrying the loader's message.
func (cr *ConfigReloader) reportReloadFailure(ctx context.Context, err error, meta map[string]string) {
	slog.Error("config reload failed, keeping the running watchers", "err", err)
	_ = cr.st.Store.WriteEvent(ctx, store.LevelError, store.EvtConfigReload,
		err.Error(), 0, 0, "", 0, meta)
}

// reloadOne cancels every live watcher attached to `repoPath` and then
// re-runs the boot-time spawn paths. The cancel order matters: the
// lifecycle watcher lives on the repo entry, the per-worktree HEAD and
// inputs watchers live on each worktree path. Killing them all first
// means `startRepoWatcher` / `StartWorktreeWatchers` can run their
// normal "skip when already registered" guards without leaking
// goroutines.
//
// The new config is loaded before anything is cancelled: when the
// repo's config fails to load, every watcher of the repo keeps running
// on the config it started with, and when one worktree's config fails,
// that worktree keeps its watcher. The load errors are returned.
func (cr *ConfigReloader) reloadOne(ctx context.Context, repoPath string) error {
	if repoPath == "" {
		return nil
	}
	if _, err := os.Stat(repoPath); err != nil {
		slog.Warn("config reload: repo missing", "repo", repoPath, "err", err)
		return nil
	}
	// Serialise per-repo. SIGHUP, the `config_reload` RPC, and the
	// debounced fsnotify timer all reach this function; without a
	// per-repo gate two reload goroutines can interleave their
	// EnrollMainWorktree / unregister / re-spawn sequences against
	// the same repo, leaking watchers or producing inconsistent
	// state. The mutex is cheap (one map lookup) and only blocks
	// reloads of the same repo — different repos still parallelise.
	mu := cr.lockRepo(repoPath)
	mu.Lock()
	defer mu.Unlock()

	if _, err := resolve.LoadResolved(repoPath); err != nil {
		return fmt.Errorf("config reload of %s kept the running watchers: %w", repoPath, err)
	}
	slog.Info("config reload: restarting watchers", "repo", repoPath)

	// Re-sync the main-wt row with the freshly-loaded config BEFORE
	// listing active worktrees below. Flipping `main_worktree.enabled`
	// on inserts a new row; flipping it off soft-deletes the existing
	// one. Either change is observed by the ListActiveWorktrees call
	// that follows, so per-wt watcher spawn/teardown happens through
	// the same code path linked wts use.
	if _, err := EnrollMainWorktree(ctx, cr.st, repoPath); err != nil {
		slog.Warn("config reload: main worktree enroll", "repo", repoPath, "err", err)
	}

	cr.st.UnregisterWatcher(repoPath)
	cr.st.UnregisterLifecycleWatcher(repoPath)

	wts, err := cr.st.Store.ListActiveWorktrees(ctx)
	if err != nil {
		slog.Warn("config reload: list active worktrees failed", "err", err)
	}
	var loadErrs []error
	var reload []store.ActiveWorktree
	cfgs := map[int64]config.Config{}
	for _, wt := range wts {
		if wt.RepoPath != repoPath {
			continue
		}
		cfg, err := resolve.LoadResolvedForWorktree(repoPath, wt.WorktreePath)
		if err != nil {
			loadErrs = append(loadErrs, fmt.Errorf("config reload of %s kept its running watcher: %w", wt.WorktreePath, err))
			continue
		}
		cfgs[wt.ID] = cfg
		cr.st.UnregisterWtWatcher(wt.WorktreePath)
		reload = append(reload, wt)
	}

	if err := startRepoWatcher(ctx, cr.st, repoPath); err != nil {
		slog.Warn("config reload: startRepoWatcher", "repo", repoPath, "err", err)
	}
	if err := StartWorktreeWatchers(ctx, cr.st, reload); err != nil {
		loadErrs = append(loadErrs, fmt.Errorf("config reload of %s: %w", repoPath, err))
	}
	cr.refreshRepoScope(repoPath)
	for _, wt := range reload {
		cfg := cfgs[wt.ID]
		if err := cr.st.ensureServicesForActive(ctx, wt, &cfg); err != nil {
			loadErrs = append(loadErrs, fmt.Errorf("config reload of %s: %w", wt.WorktreePath, err))
		}
	}
	return errors.Join(loadErrs...)
}

// lockRepo returns the per-repo reload mutex, lazily creating it on
// first use. Callers Lock() on entry and Unlock() on exit. Map-level
// access is guarded by reloadLksMu; the returned per-repo mutex is
// what serialises actual reload work.
func (cr *ConfigReloader) lockRepo(repoPath string) *sync.Mutex {
	cr.reloadLksMu.Lock()
	defer cr.reloadLksMu.Unlock()
	mu, ok := cr.reloadLks[repoPath]
	if !ok {
		mu = &sync.Mutex{}
		cr.reloadLks[repoPath] = mu
	}
	return mu
}
