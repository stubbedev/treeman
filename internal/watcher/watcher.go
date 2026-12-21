// Package watcher tails filesystem events under a repo's main
// checkout and dispatches `prepare` reruns for every active worktree
// of that repo whenever a migration directory, seed dump, or
// lockfile changes.
//
// One `Watcher` per repo. Globs from `watcher.paths` decide which
// events the watcher cares about; each match resolves to a
// dispatch mode (`auto` | `delta` | `rebuild`). Events are debounced
// per (worktree, mode) pair so a `git pull` that drops 40 migration
// files at once collapses into one prepare run per worktree.
package watcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/stubbedev/fsd"

	"github.com/stubbedev/treeman/internal/config"
)

// Event is one debounced filesystem event ready for dispatch.
// The cache-hit / cold-build decision is derived from the input
// fingerprint downstream — there's no per-event mode override.
type Event struct {
	RepoPath string
	Path     string
	// Matches names every store whose inputs cover Path, one entry
	// per store in StoreIDs order; never empty. Two stores often
	// share their inputs (a test template and the per-branch dev
	// store both migrate from the same files), and each must
	// re-prepare.
	Matches []Match
}

// Match is one store whose inputs cover an event's path.
type Match struct {
	// Store is the id of the store.
	Store string
	// Label is the optional label on the store's first matching
	// Input, referenced by `hooks.change[].match:`.
	Label string
}

// Dispatcher is the callback invoked once per debounced event. The
// daemon implements this with the prepare orchestrator.
type Dispatcher func(ctx context.Context, ev Event) error

// Watcher tails one repo. Call Start in a goroutine; Stop to cancel.
type Watcher struct {
	repoPath string
	paths    []config.WatcherPath
	dispatch Dispatcher
	debounce time.Duration

	fw *fsd.Watcher

	// Pending events keyed by (path, mode) so duplicates inside the
	// debounce window collapse.
	mu      sync.Mutex
	pending map[string]Event
}

// New constructs a Watcher. `paths` is the aggregated list of
// WatcherPath entries (each one carries its store id + optional
// Label) the daemon collected by walking every store's
// `inputs:` block. `debounceMs` is the coalesce window in ms (0 →
// 500 ms default).
func New(repoPath string, paths []config.WatcherPath, debounceMs uint64, dispatch Dispatcher) (*Watcher, error) {
	if dispatch == nil {
		return nil, errors.New("watcher: nil dispatcher")
	}
	// Clamp before the int64 conversion so a pathological config value
	// can't wrap time.Duration. maxDebounceMs is the largest ms window
	// that still multiplies cleanly into an int64 nanosecond duration.
	const maxDebounceMs = uint64(math.MaxInt64 / int64(time.Millisecond))
	if debounceMs > maxDebounceMs {
		debounceMs = maxDebounceMs
	}
	debounce := time.Duration(debounceMs) * time.Millisecond
	if debounce == 0 {
		debounce = 500 * time.Millisecond
	}
	w := &Watcher{
		repoPath: repoPath,
		paths:    paths,
		dispatch: dispatch,
		debounce: debounce,
		pending:  map[string]Event{},
	}
	if len(paths) == 0 {
		return w, nil
	}
	fw, err := fsd.New(watcherOptions(repoPath, paths)...)
	if err != nil {
		return nil, fmt.Errorf("fsd new: %w", err)
	}
	w.fw = fw
	return w, nil
}

func watcherOptions(repoPath string, paths []config.WatcherPath) []fsd.Option {
	root := fsd.Literal(repoPath)
	globs := make([]string, 0, len(paths))
	for _, p := range paths {
		globs = append(globs, path.Join(root, p.Glob))
	}
	opts := []fsd.Option{
		fsd.WithBaseDir(repoPath),
		fsd.WithPaths(globs...),
	}
	if excludes := noiseExcludePatterns(paths); len(excludes) > 0 {
		for i, ex := range excludes {
			excludes[i] = path.Join(root, ex)
		}
		opts = append(opts, fsd.WithExclude(excludes...))
	}
	return opts
}

// noiseExcludePatterns turns noiseDirNames into fsd exclude globs while
// leaving any noise directory named explicitly by a configured glob
// reachable.
func noiseExcludePatterns(paths []config.WatcherPath) []string {
	explicit := map[string]bool{}
	for _, p := range paths {
		for seg := range strings.SplitSeq(filepath.ToSlash(staticPrefix(p.Glob)), "/") {
			if _, noisy := noiseDirNames[seg]; noisy {
				explicit[seg] = true
			}
		}
	}
	excludes := make([]string, 0, len(noiseDirNames))
	for name := range noiseDirNames {
		if !explicit[name] {
			excludes = append(excludes, "**/"+name+"/**")
		}
	}
	slices.Sort(excludes)
	return excludes
}

// Start runs the watch loop until ctx is cancelled or fsd closes.
func (w *Watcher) Start(ctx context.Context) error {
	if w.fw == nil {
		// No globs declared — nothing to watch. Sleep until ctx
		// cancels so the WatcherEntry tracking stays alive (caller
		// uses our presence to count active watchers).
		<-ctx.Done()
		return nil
	}
	defer func() { _ = w.fw.Close() }()

	// Debounce timer, armed only on the first event of a burst and
	// disarmed after each flush. This coalesces a burst (e.g. a `git
	// pull` dropping 40 migration files) into one flush ~debounceMs
	// after the first event — the same bounded latency the previous
	// always-on ticker gave, minus a wakeup every debounceMs while the
	// repo sits idle (which, across many watched worktrees, was pure
	// scheduler churn). Start the timer disarmed.
	timer := time.NewTimer(w.debounce)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	armed := false

	for {
		queued := false
		select {
		case <-ctx.Done():
			return nil

		case ev, ok := <-w.fw.Events():
			if !ok {
				return nil
			}
			queued = w.enqueue(ev.Path)

		case err, ok := <-w.fw.Errors():
			if !ok {
				return nil
			}
			queued = w.onError(err)

		case <-timer.C:
			armed = false
			w.flush(ctx)
		}
		// Arm the debounce window on the first event of a burst.
		// Subsequent events ride the same window (no reset) so a
		// steady stream can't starve the flush past debounceMs.
		// Resetting only when disarmed keeps the timer channel
		// drained, so Reset never races a pending tick.
		if queued && !armed {
			timer.Reset(w.debounce)
			armed = true
		}
	}
}

func (w *Watcher) onError(err error) bool {
	slog.Warn("fsd error", "repo", w.repoPath, "err", err)
	if !errors.Is(err, fsd.ErrOverflow) {
		return false
	}
	var matches []Match
	for _, p := range w.paths {
		if !hasStore(matches, p.Store) {
			matches = append(matches, Match{Store: p.Store, Label: p.Label})
		}
	}
	w.put(w.repoPath, matches)
	return len(matches) > 0
}

// Stop closes the underlying fsd.Watcher; Start unblocks.
func (w *Watcher) Stop() {
	if w.fw != nil {
		_ = w.fw.Close()
	}
}

// enqueue records path as pending when it matches an input, reporting
// whether it did.
func (w *Watcher) enqueue(evPath string) bool {
	return w.put(evPath, w.classify(evPath))
}

func (w *Watcher) put(evPath string, matches []Match) bool {
	if len(matches) == 0 {
		return false
	}
	w.mu.Lock()
	w.pending[evPath] = Event{RepoPath: w.repoPath, Path: evPath, Matches: matches}
	w.mu.Unlock()
	return true
}

// noiseDirNames is the set of directory basenames we refuse to
// descend into. Even one watch on a deep node_modules generates
// wakeups every time webpack or composer touches it, and storage/ is
// treeman's own per-worktree dump dir (~3G). storage/ is excluded the
// same way.
var noiseDirNames = map[string]struct{}{
	".git":         {},
	"node_modules": {},
	"vendor":       {},
	".idea":        {},
	".vscode":      {},
	"dist":         {},
	"build":        {},
	"target":       {},
	".next":        {},
	".turbo":       {},
	".cache":       {},
	".direnv":      {},
	"storage":      {},
	"var":          {},
	"tmp":          {},
	"coverage":     {},
	"venv":         {},
	".venv":        {},
}

// classify resolves an event path against the configured globs and
// returns one Match per store with a matching glob, in StoreIDs
// order, labelled by that store's first matching glob. Unmatched
// paths drop on the floor (the user explicitly listed which paths
// matter via inputs:; everything else is noise).
func (w *Watcher) classify(evPath string) []Match {
	rel, err := filepath.Rel(w.repoPath, evPath)
	if err != nil {
		return nil
	}
	rel = filepath.ToSlash(rel)
	var matches []Match
	for _, p := range w.paths {
		if hasStore(matches, p.Store) {
			continue
		}
		if ok, _ := doublestar.PathMatch(p.Glob, rel); ok {
			matches = append(matches, Match{Store: p.Store, Label: p.Label})
		}
	}
	return matches
}

func hasStore(matches []Match, store string) bool {
	return slices.ContainsFunc(matches, func(m Match) bool { return m.Store == store })
}

// flush dispatches every pending event then clears the buffer.
// Runs sequentially: dispatch is expected to be fast (it enqueues
// work to background goroutines, not blocking).
func (w *Watcher) flush(ctx context.Context) {
	w.mu.Lock()
	if len(w.pending) == 0 {
		w.mu.Unlock()
		return
	}
	events := slices.SortedFunc(maps.Values(w.pending), func(a, b Event) int { return strings.Compare(a.Path, b.Path) })
	w.pending = map[string]Event{}
	w.mu.Unlock()

	for _, e := range events {
		if err := w.dispatch(ctx, e); err != nil {
			slog.Warn("watcher dispatch", "path", e.Path, "err", err)
		}
	}
}

// staticPrefix returns the longest leading directory prefix of
// `glob` that contains no glob meta-characters.
func staticPrefix(glob string) string {
	for i, c := range glob {
		switch c {
		case '*', '?', '[', '{':
			// Trim back to the last separator before this char.
			cut := glob[:i]
			if idx := lastSep(cut); idx >= 0 {
				return cut[:idx]
			}
			return ""
		}
	}
	return glob
}

func lastSep(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' || s[i] == filepath.Separator {
			return i
		}
	}
	return -1
}
