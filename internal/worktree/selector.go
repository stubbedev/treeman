package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/fs_path"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/suggest"
)

// The selector words that do not name a worktree by its branch, slug
// or directory.
const (
	SelectorCwd      = "."
	SelectorPrevious = "-"
	SelectorMain     = "main"
	selectorIDPrefix = "#"
)

// maxNearest is how many close names a no-match error suggests.
const maxNearest = 5

// rankOrder is the precedence among name matches: a branch beats a
// slug, a slug beats a directory basename.
var rankOrder = [...]store.MatchKind{store.MatchBranch, store.MatchSlug, store.MatchBasename}

// Scope is where a selector is resolved from: the working directory and
// the repo that contains it.
type Scope struct {
	Cwd string
	// RepoRoot is the main checkout of the repo containing Cwd, "" when
	// Cwd is in no repo.
	RepoRoot string
	// RepoID is RepoRoot's registry id, 0 when it is not registered or
	// Cwd is in no repo.
	RepoID int64
}

// ScopeAt builds the Scope of the working directory cwd.
func ScopeAt(ctx context.Context, st *store.Store, cwd string) (Scope, error) {
	scope := Scope{Cwd: fs_path.Canonical(cwd)}
	root, err := git_env.MainRoot(ctx, scope.Cwd)
	if errors.Is(err, git_env.ErrNoMainRoot) {
		return scope, nil
	}
	if err != nil {
		return Scope{}, err
	}
	repoID, err := st.LookupRepoID(ctx, root)
	if err != nil {
		return Scope{}, fmt.Errorf("look up repo %s: %w", root, err)
	}
	scope.RepoRoot, scope.RepoID = root, repoID
	return scope, nil
}

// selectorKind is the form a selector takes; see ParseSelector.
type selectorKind uint8

const (
	byCwd selectorKind = iota
	byPrevious
	byMain
	byID
	byPath
	byName
)

// selector is a parsed worktree selector.
type selector struct {
	raw  string
	kind selectorKind
	id   int64
	path string
}

// parseSelector classifies s:
//
//	"" or "."                     the worktree containing the cwd
//	"-"                           the previously visited worktree of the repo
//	"main"                        the repo's main worktree, unless a worktree has branch main
//	"#<id>"                       the registry id
//	"/…", "./…", "../…", "~/…"    the worktree at that directory
//	anything else                 a branch, slug or directory basename
func parseSelector(s, cwd string) (selector, error) {
	sel := selector{raw: s}
	switch {
	case s == "" || s == SelectorCwd:
		sel.raw, sel.kind, sel.path = SelectorCwd, byCwd, cwd
	case s == SelectorPrevious:
		sel.kind = byPrevious
	case s == SelectorMain:
		sel.kind = byMain
	case strings.HasPrefix(s, selectorIDPrefix):
		id, err := strconv.ParseInt(strings.TrimPrefix(s, selectorIDPrefix), 10, 64)
		if err != nil || id <= 0 {
			return selector{}, cli_err.Usagef("invalid worktree id %q: expected #<positive number>, as `treeman worktree list` shows", s)
		}
		sel.kind, sel.id = byID, id
	case s == "~" || strings.HasPrefix(s, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return selector{}, fmt.Errorf("expand %q: %w", s, err)
		}
		sel.kind, sel.path = byPath, filepath.Join(home, strings.TrimPrefix(s, "~"))
	case filepath.IsAbs(s):
		sel.kind, sel.path = byPath, s
	case s == ".." || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../"):
		sel.kind, sel.path = byPath, filepath.Join(cwd, s)
	default:
		sel.kind = byName
	}
	if sel.path != "" {
		sel.path = fs_path.Canonical(sel.path)
	}
	return sel, nil
}

// IsNameSelector reports whether s is parsed as a worktree name (branch,
// slug or directory basename), not one of the special words, an id or a path.
func IsNameSelector(s string) bool {
	sel, err := parseSelector(s, "")
	return err == nil && sel.kind == byName
}

// NoMatchError is a selector that names no registered worktree.
type NoMatchError struct {
	Selector string
	// Reason says why nothing matched when that is not simply an
	// unknown name: a directory outside every registered worktree, an
	// unregistered repo.
	Reason string
	// Nearest are the closest registered names, best first.
	Nearest []string
}

func (e *NoMatchError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "no worktree matches %q", e.Selector)
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	}
	if len(e.Nearest) > 0 {
		fmt.Fprintf(&b, " (did you mean: %s?)", strings.Join(e.Nearest, ", "))
	}
	b.WriteString("; see `treeman worktree list`")
	return b.String()
}

func noMatch(sel selector, reason string) error {
	return cli_err.Classify(cli_err.KindNotFound, &NoMatchError{Selector: sel.raw, Reason: reason})
}

// AmbiguousError is a name that matches several worktrees at the same
// rank.
type AmbiguousError struct {
	Selector   string
	Candidates []store.WorktreeRow
}

func (e *AmbiguousError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "ambiguous worktree %q — %d candidates:", e.Selector, len(e.Candidates))
	for _, c := range e.Candidates {
		fmt.Fprintf(&b, "\n  #%d branch=%s slug=%s path=%s", c.ID, c.Branch, c.Slug, c.Path)
	}
	b.WriteString("\n(name it by its #id or path)")
	return b.String()
}

// Resolve returns the registered worktree a selector names, resolved
// from scope; see parseSelector for the forms. A selector that matches
// nothing fails with a cli_err.KindNotFound error wrapping a
// *NoMatchError; a name that matches several worktrees at the same rank
// fails with a cli_err.KindAmbiguous error wrapping an *AmbiguousError.
func Resolve(ctx context.Context, st *store.Store, scope Scope, s string) (store.WorktreeRow, error) {
	sel, err := parseSelector(s, scope.Cwd)
	if err != nil {
		return store.WorktreeRow{}, err
	}
	return resolveSelector(ctx, st, scope, sel)
}

func resolveSelector(ctx context.Context, st *store.Store, scope Scope, sel selector) (store.WorktreeRow, error) {
	switch sel.kind {
	case byCwd, byPath:
		return resolveDir(ctx, st, sel)
	case byPrevious:
		return resolvePrevious(ctx, st, scope, sel)
	case byMain:
		return resolveMain(ctx, st, scope, sel)
	case byID:
		row, err := st.ActiveWorktreeByID(ctx, sel.id)
		return oneRow(sel, row, err, "no active worktree has that id")
	case byName:
		return resolveName(ctx, st, scope, sel)
	}
	panic(fmt.Sprintf("unhandled selector kind %d", sel.kind))
}

// oneRow turns a single-row lookup that found nothing (a zero-value
// row) into a no-match error giving reason.
func oneRow(sel selector, row store.WorktreeRow, err error, reason string) (store.WorktreeRow, error) {
	if err != nil {
		return store.WorktreeRow{}, fmt.Errorf("resolve worktree %q: %w", sel.raw, err)
	}
	if row.ID == 0 {
		return store.WorktreeRow{}, noMatch(sel, reason)
	}
	return row, nil
}

// resolveDir finds the registered worktree containing a directory: the
// nearest registered path at or above it. The walk stops at the top of
// the git working tree the directory is in, so a directory inside an
// unregistered linked worktree never resolves to the main worktree
// around it. The directory need not exist (a stale registry entry).
func resolveDir(ctx context.Context, st *store.Store, sel selector) (store.WorktreeRow, error) {
	for dir := sel.path; ; {
		row, err := st.LookupActiveWorktreeByPath(ctx, dir)
		if err != nil {
			return store.WorktreeRow{}, fmt.Errorf("resolve worktree %q: %w", sel.raw, err)
		}
		if row.ID != 0 {
			return row, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir || git_env.IsGitWorktree(dir) {
			return store.WorktreeRow{}, noMatch(sel, sel.path+" is not inside a registered worktree")
		}
		dir = parent
	}
}

func resolvePrevious(ctx context.Context, st *store.Store, scope Scope, sel selector) (store.WorktreeRow, error) {
	if err := requireRepo(scope, sel); err != nil {
		return store.WorktreeRow{}, err
	}
	current, err := resolveDir(ctx, st, selector{raw: SelectorCwd, kind: byCwd, path: scope.Cwd})
	if kind, ok := cli_err.KindOf(err); err != nil && (!ok || kind != cli_err.KindNotFound) {
		return store.WorktreeRow{}, err
	}
	row, err := st.PrevVisitedWorktree(ctx, scope.RepoID, current.Path)
	return oneRow(sel, row, err, "no other worktree of "+scope.RepoRoot+" has been visited")
}

func resolveMain(ctx context.Context, st *store.Store, scope Scope, sel selector) (store.WorktreeRow, error) {
	if err := requireRepo(scope, sel); err != nil {
		return store.WorktreeRow{}, err
	}
	matches, err := st.LookupWorktreeMatches(ctx, scope.RepoID, sel.raw)
	if err != nil {
		return store.WorktreeRow{}, fmt.Errorf("resolve worktree %q: %w", sel.raw, err)
	}
	if winners := topRanked(matches); len(winners) > 0 && winners[0].Kind == store.MatchBranch {
		return single(sel, winners)
	}
	row, err := st.LookupMainWorktree(ctx, scope.RepoID)
	return oneRow(sel, row, err, "the main worktree of "+scope.RepoRoot+" is not enrolled (see `treeman main enable`)")
}

// requireRepo fails for a selector that only means something inside a
// registered repo.
func requireRepo(scope Scope, sel selector) error {
	switch {
	case scope.RepoRoot == "":
		return noMatch(sel, scope.Cwd+" is not inside a git repository (run inside one, or pass -C <dir>)")
	case scope.RepoID == 0:
		return noMatch(sel, "repo "+scope.RepoRoot+" is not registered with treeman")
	}
	return nil
}

func resolveName(ctx context.Context, st *store.Store, scope Scope, sel selector) (store.WorktreeRow, error) {
	if scope.RepoRoot != "" && scope.RepoID == 0 {
		return store.WorktreeRow{}, noMatch(sel, "repo "+scope.RepoRoot+" is not registered with treeman")
	}
	matches, err := st.LookupWorktreeMatches(ctx, scope.RepoID, sel.raw)
	if err != nil {
		return store.WorktreeRow{}, fmt.Errorf("resolve worktree %q: %w", sel.raw, err)
	}
	winners := topRanked(matches)
	if len(winners) == 0 {
		return store.WorktreeRow{}, nameNotFound(ctx, st, scope, sel)
	}
	return single(sel, winners)
}

// topRanked returns the matches at the best rank present.
func topRanked(matches []store.WorktreeMatch) []store.WorktreeMatch {
	for _, kind := range rankOrder {
		var hit []store.WorktreeMatch
		for _, m := range matches {
			if m.Kind == kind {
				hit = append(hit, m)
			}
		}
		if len(hit) > 0 {
			return hit
		}
	}
	return nil
}

func single(sel selector, winners []store.WorktreeMatch) (store.WorktreeRow, error) {
	if len(winners) == 1 {
		return winners[0].Row, nil
	}
	rows := make([]store.WorktreeRow, len(winners))
	for i, w := range winners {
		rows[i] = w.Row
	}
	return store.WorktreeRow{}, cli_err.Classify(cli_err.KindAmbiguous, &AmbiguousError{Selector: sel.raw, Candidates: rows})
}

func nameNotFound(ctx context.Context, st *store.Store, scope Scope, sel selector) error {
	names, err := Names(ctx, st, scope)
	if err != nil {
		return fmt.Errorf("resolve worktree %q: %w", sel.raw, err)
	}
	return cli_err.Classify(cli_err.KindNotFound, &NoMatchError{Selector: sel.raw, Nearest: suggest.Nearest(sel.raw, names, maxNearest)})
}

// Names lists the names a worktree in scope can be selected by:
// every branch, then every slug, each once.
func Names(ctx context.Context, st *store.Store, scope Scope) ([]string, error) {
	if scope.RepoRoot != "" && scope.RepoID == 0 {
		return nil, nil
	}
	rows, err := st.ActiveWorktreeNames(ctx, scope.RepoID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, 2*len(rows))
	out := make([]string, 0, 2*len(rows))
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, r := range rows {
		add(r.Branch)
	}
	for _, r := range rows {
		add(r.Slug)
	}
	return out, nil
}

// Checkout is a git working tree a command acts on, with the repo it
// belongs to.
type Checkout struct {
	Path     string
	RepoRoot string
}

// ResolveCheckout is Resolve for commands that act on a checkout
// whether or not it is registered yet (prepare registers it): a
// directory selector, or "main", may name a git working tree the
// registry does not know. Every other form must match a registered
// worktree.
func ResolveCheckout(ctx context.Context, st *store.Store, scope Scope, s string) (Checkout, error) {
	sel, err := parseSelector(s, scope.Cwd)
	if err != nil {
		return Checkout{}, err
	}
	row, err := resolveSelector(ctx, st, scope, sel)
	if err == nil {
		repoRoot, err := st.RepoPath(ctx, row.RepoID)
		if err != nil {
			return Checkout{}, fmt.Errorf("resolve worktree %q: %w", s, err)
		}
		return Checkout{Path: row.Path, RepoRoot: repoRoot}, nil
	}
	if _, unmatched := errors.AsType[*NoMatchError](err); !unmatched {
		return Checkout{}, err
	}
	if sel.kind == byCwd || sel.kind == byPath {
		return unregisteredCheckout(ctx, sel.path, err)
	}
	if sel.kind == byMain && scope.RepoRoot != "" {
		return Checkout{Path: scope.RepoRoot, RepoRoot: scope.RepoRoot}, nil
	}
	return Checkout{}, err
}

// unregisteredCheckout is the git working tree containing dir, which
// the registry does not know; notRegistered is returned when dir is in
// no working tree at all.
func unregisteredCheckout(ctx context.Context, dir string, notRegistered error) (Checkout, error) {
	if _, err := os.Stat(dir); err != nil {
		return Checkout{}, notRegistered
	}
	top, err := git_env.WorktreeTop(ctx, dir)
	if err != nil {
		return Checkout{}, cli_err.Classify(cli_err.KindNotFound, fmt.Errorf("%s is not inside a git worktree: %w", dir, err))
	}
	root, err := git_env.MainRoot(ctx, top)
	if err != nil {
		return Checkout{}, err
	}
	return Checkout{Path: fs_path.Canonical(top), RepoRoot: root}, nil
}
