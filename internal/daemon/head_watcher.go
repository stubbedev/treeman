package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stubbedev/fsd"

	"github.com/stubbedev/treeman/internal/git_env"
)

// HeadWatcher tails `.git/HEAD` (resolved through the gitlink for
// linked worktrees) and invokes `onChange` whenever the file's
// contents change. Used by the daemon to re-run finalize (patches +
// prepare) when a user switches branches inside an existing
// worktree.
//
// Implementation note: git rewrites HEAD atomically (tmp file +
// rename). fsd watches the direct entries of the parent directory
// and reports the replaced HEAD path; on every matching event we
// re-read HEAD and compare to the last seen value before dispatching.
type HeadWatcher struct {
	worktreePath string
	headPath     string // absolute path to the actual HEAD file
	headDir      string // parent dir of headPath (the dir we subscribe to)
	headName     string // basename of headPath
	onChange     func(ctx context.Context, newRef string)
	onIndex      func(ctx context.Context)

	debounce     time.Duration
	mu           sync.Mutex
	lastSeen     string
	lastOp       string // last observed in-progress git op (merge/rebase/…), "" when clean
	pending      *time.Timer
	pendingIndex *time.Timer
	fw           *fsd.Watcher
}

const indexName = "index"

// resolveHeadPath returns the absolute path of the HEAD file for
// `worktreePath` — the shared fork-free gitenv resolver (handles the
// gitlink case where `.git` is a regular file pointing at
// `<common-dir>/worktrees/<name>/`).
func resolveHeadPath(worktreePath string) (string, error) {
	return git_env.HeadPath(worktreePath)
}

// NewHeadWatcher constructs a HeadWatcher. onIndex, when non-nil, runs
// (debounced like onChange) whenever git rewrites the worktree's index.
// Returns an error when the HEAD path can't be resolved (corrupt .git
// pointer) or when the fsd watcher fails to start.
func NewHeadWatcher(
	worktreePath string,
	debounce time.Duration,
	onChange func(ctx context.Context, newRef string),
	onIndex func(ctx context.Context),
) (*HeadWatcher, error) {
	headPath, err := resolveHeadPath(worktreePath)
	if err != nil {
		return nil, err
	}
	if debounce <= 0 {
		debounce = 500 * time.Millisecond
	}
	headDir := filepath.Dir(headPath)
	fw, err := fsd.New(headWatcherOptions(headDir, headPath, onIndex != nil)...)
	if err != nil {
		return nil, fmt.Errorf("fsd new: %w", err)
	}
	return &HeadWatcher{
		worktreePath: worktreePath,
		headPath:     headPath,
		headDir:      headDir,
		headName:     filepath.Base(headPath),
		onChange:     onChange,
		onIndex:      onIndex,
		debounce:     debounce,
		fw:           fw,
	}, nil
}

func fsdPattern(dir, rel string) string {
	return path.Join(fsd.Literal(dir), rel)
}

func headWatcherOptions(headDir, headPath string, watchIndex bool) []fsd.Option {
	names := []string{filepath.Base(headPath)}
	if watchIndex {
		names = append(names, indexName)
	}
	for name := range gitOpMarkers {
		names = append(names, name)
	}
	slices.Sort(names)
	for i, name := range names {
		names[i] = fsdPattern(headDir, fsd.Literal(name))
	}
	return []fsd.Option{
		fsd.WithBaseDir(headDir),
		fsd.WithPaths(fsdPattern(headDir, "*")),
		fsd.WithInclude(names...),
	}
}

// Start loops over fsd events for the HEAD directory until ctx is
// cancelled. The first read seeds `lastSeen`, so the initial HEAD
// state never fires `onChange` — only subsequent edits do.
func (h *HeadWatcher) Start(ctx context.Context) error {
	defer func() { _ = h.fw.Close() }()

	// Seed lastSeen with the initial HEAD so the first real edit is
	// the first dispatched change. Seed lastOp too (h.headDir IS the
	// per-worktree git dir, where the op markers live) so a merge
	// already in progress at boot is recognised as the "busy" baseline
	// — its later clear then dispatches the recovery re-run.
	if v, err := os.ReadFile(h.headPath); err == nil {
		h.mu.Lock()
		h.lastSeen = strings.TrimSpace(string(v))
		h.mu.Unlock()
	}
	h.mu.Lock()
	h.lastOp = gitOpInProgress(h.headDir)
	h.mu.Unlock()

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-h.fw.Events():
			if !ok {
				return nil
			}
			// HEAD edits AND git-op markers (MERGE_HEAD, rebase-*/,
			// CHERRY_PICK_HEAD, REVERT_HEAD) are interesting — the
			// markers live in this same dir and signal the start/clear
			// of a merge/rebase. fsd reports the post-rename name when
			// git does its tmp + rename dance, so basename matching is
			// reliable in practice.
			base := filepath.Base(ev.Path)
			if base == indexName && h.onIndex != nil {
				if ev.Kind != fsd.Delete {
					h.scheduleIndex(ctx)
				}
				continue
			}
			if base != h.headName && !isGitOpMarker(base) {
				continue
			}
			// Delete matters here: a `git merge --abort` (or the commit
			// that finishes a merge) deletes MERGE_HEAD, and that clear
			// is the trigger for the recovery re-run.
			h.schedule(ctx)
		case err, ok := <-h.fw.Errors():
			if !ok {
				return nil
			}
			h.onError(ctx, err)
		}
	}
}

func (h *HeadWatcher) onError(ctx context.Context, err error) {
	slog.Warn("head watcher fsd error", "wt", h.worktreePath, "err", err)
	if !errors.Is(err, fsd.ErrOverflow) {
		return
	}
	h.schedule(ctx)
	if h.onIndex != nil {
		h.scheduleIndex(ctx)
	}
}

// Stop closes the underlying fsd watcher; Start unblocks.
func (h *HeadWatcher) Stop() { _ = h.fw.Close() }

// schedule resets the debounce timer. On expiry, fire() reads HEAD
// and dispatches `onChange` if the value moved.
func (h *HeadWatcher) schedule(ctx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pending != nil {
		h.pending.Stop()
	}
	h.pending = time.AfterFunc(h.debounce, func() { h.fire(ctx) })
}

func (h *HeadWatcher) scheduleIndex(ctx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pendingIndex != nil {
		h.pendingIndex.Stop()
	}
	h.pendingIndex = time.AfterFunc(h.debounce, func() { h.onIndex(ctx) })
}

func (h *HeadWatcher) fire(ctx context.Context) {
	cur := ""
	if v, err := os.ReadFile(h.headPath); err == nil {
		cur = strings.TrimSpace(string(v))
	}
	curOp := gitOpInProgress(h.headDir)

	h.mu.Lock()
	prev, prevOp := h.lastSeen, h.lastOp
	headChanged := cur != "" && cur != prev
	if cur != "" {
		h.lastSeen = cur
	}
	h.lastOp = curOp
	h.mu.Unlock()

	switch {
	case curOp != "":
		// A merge/rebase is now in progress. Suppress the dispatch —
		// finalize would defer against the conflicted tree anyway, and
		// the recovery comes when the op clears. Tracking lastOp here is
		// what makes that later clear observable.
		slog.Info("head watcher: git op in progress, deferring re-run",
			"wt", h.worktreePath, "op", curOp)
	case prevOp != "":
		// Op just cleared (curOp == "" here). `git merge --abort`
		// restores the original commit so HEAD never moves — without
		// this branch a deferred/failed worktree would stay stuck. A
		// resolve+commit moves HEAD too, but firing once on the clear
		// is correct either way (finalize is idempotent).
		slog.Info("head watcher: git op cleared, re-running finalize",
			"wt", h.worktreePath, "from_op", prevOp, "head", cur)
		h.onChange(ctx, cur)
	case headChanged:
		slog.Info("head changed", "wt", h.worktreePath, "from", prev, "to", cur)
		h.onChange(ctx, cur)
	}
}
