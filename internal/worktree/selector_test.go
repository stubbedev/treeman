package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/fs_path"
	"github.com/stubbedev/treeman/internal/store"
)

// selectorFixture is a registered repo with an enrolled main worktree
// and two linked worktrees whose slugs collide, plus an unregistered
// linked worktree and a soft-deleted row.
type selectorFixture struct {
	st      *store.Store
	repo    string
	repoID  int64
	mainID  int64
	alphaID int64
	betaID  int64
	alpha   string
	beta    string
	loose   string
}

func newSelectorFixture(t *testing.T) selectorFixture {
	t.Helper()
	ctx := context.Background()
	f := selectorFixture{st: withTempStore(t)}
	f.repo = fs_path.Canonical(filepath.Join(t.TempDir(), "app"))
	mkRepoOnBranch(t, f.repo, "develop")
	f.alpha = filepath.Join(f.repo, ".worktrees", "alpha")
	f.beta = filepath.Join(f.repo, ".worktrees", "beta")
	f.loose = filepath.Join(f.repo, ".worktrees", "loose")
	addLinkedWorktree(t, f.repo, f.alpha, "feature/alpha")
	addLinkedWorktree(t, f.repo, f.beta, "feature/beta")
	addLinkedWorktree(t, f.repo, f.loose, "feature/loose")

	var err error
	if f.repoID, err = f.st.EnsureRepo(ctx, f.repo, "app"); err != nil {
		t.Fatal(err)
	}
	if f.mainID, err = f.st.EnsureMainWorktree(ctx, f.repoID, f.repo, "app_main", "develop"); err != nil {
		t.Fatal(err)
	}
	if f.alphaID, err = f.st.EnsureWorktree(ctx, f.repoID, f.alpha, "shared_slug", "feature/alpha"); err != nil {
		t.Fatal(err)
	}
	if f.betaID, err = f.st.EnsureWorktree(ctx, f.repoID, f.beta, "shared_slug", "feature/beta"); err != nil {
		t.Fatal(err)
	}
	gone, err := f.st.EnsureWorktree(ctx, f.repoID, filepath.Join(f.repo, ".worktrees", "gone"), "gone_slug", "feature/gone")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.MarkWorktreeDeleted(ctx, gone); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f selectorFixture) scope(t *testing.T, cwd string) Scope {
	t.Helper()
	scope, err := ScopeAt(context.Background(), f.st, cwd)
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

func TestIsNameSelector(t *testing.T) {
	for _, tc := range []struct {
		s    string
		want bool
	}{
		{"feature/x", true},
		{"slug", true},
		{"", false},
		{".", false},
		{"-", false},
		{"main", false},
		{"#12", false},
		{"/tmp/wt", false},
		{"./wt", false},
		{"../wt", false},
		{"~/wt", false},
		{"#bad", false},
	} {
		if got := IsNameSelector(tc.s); got != tc.want {
			t.Errorf("IsNameSelector(%q) = %v, want %v", tc.s, got, tc.want)
		}
	}
}

func TestResolveSelectorTable(t *testing.T) {
	f := newSelectorFixture(t)
	ctx := context.Background()
	sub := filepath.Join(f.alpha, "src")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.st.TouchWorktreeVisited(ctx, f.betaID); err != nil {
		t.Fatal(err)
	}
	if err := f.st.TouchWorktreeVisited(ctx, f.alphaID); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	relHome, err := filepath.Rel(home, f.beta)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		cwd      string
		selector string
		want     int64
	}{
		{"empty is the worktree containing the cwd", sub, "", f.alphaID},
		{"dot is the worktree containing the cwd", sub, ".", f.alphaID},
		{"dash is the previously visited worktree, never the current one", f.alpha, "-", f.betaID},
		{"main is the main worktree", f.alpha, "main", f.mainID},
		{"#id is the registry id", f.repo, "#" + strconv.FormatInt(f.betaID, 10), f.betaID},
		{"an absolute path", f.repo, f.beta, f.betaID},
		{"a path inside a worktree", f.repo, sub, f.alphaID},
		{"a ./ path", f.repo, "./.worktrees/beta", f.betaID},
		{"a ../ path", sub, "../../beta", f.betaID},
		{"a ~/ path", f.repo, "~/" + relHome, f.betaID},
		{"a branch", f.repo, "feature/alpha", f.alphaID},
		{"a slug", f.repo, "app_main", f.mainID},
		{"a directory basename", f.repo, "beta", f.betaID},
		{"a name from inside a linked worktree is scoped to its repo", f.alpha, "feature/beta", f.betaID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row, err := Resolve(ctx, f.st, f.scope(t, tc.cwd), tc.selector)
			if err != nil {
				t.Fatalf("Resolve(%q) from %s: %v", tc.selector, tc.cwd, err)
			}
			if row.ID != tc.want {
				t.Errorf("Resolve(%q) = #%d %s, want #%d", tc.selector, row.ID, row.Path, tc.want)
			}
		})
	}
}

func TestResolveBranchNamedMainWinsOverTheMainWorktree(t *testing.T) {
	f := newSelectorFixture(t)
	ctx := context.Background()
	mainBranch := filepath.Join(f.repo, ".worktrees", "main-branch")
	addLinkedWorktree(t, f.repo, mainBranch, "main")
	id, err := f.st.EnsureWorktree(ctx, f.repoID, mainBranch, "wt_main", "main")
	if err != nil {
		t.Fatal(err)
	}
	row, err := Resolve(ctx, f.st, f.scope(t, f.repo), SelectorMain)
	if err != nil || row.ID != id {
		t.Fatalf("Resolve(main) = #%d, %v; want the worktree of branch main #%d", row.ID, err, id)
	}
}

func TestResolveAmbiguousSlugListsTheCandidates(t *testing.T) {
	f := newSelectorFixture(t)
	_, err := Resolve(context.Background(), f.st, f.scope(t, f.repo), "shared_slug")
	if _, ok := errors.AsType[*AmbiguousError](err); !ok {
		t.Fatalf("Resolve(shared_slug) = %v; want an AmbiguousError", err)
	}
	if code := cli_err.ExitCode(err); code != cli_err.ExitFailure {
		t.Errorf("ambiguity exit code = %d, want %d", code, cli_err.ExitFailure)
	}
	for _, want := range []string{"feature/alpha", "feature/beta", f.alpha, f.beta} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("ambiguity error does not name %q:\n%v", want, err)
		}
	}
}

func TestResolveBranchBeatsSlugOfAnotherWorktree(t *testing.T) {
	f := newSelectorFixture(t)
	ctx := context.Background()
	other := filepath.Join(f.repo, ".worktrees", "other")
	addLinkedWorktree(t, f.repo, other, "other")
	if _, err := f.st.EnsureWorktree(ctx, f.repoID, other, "feature/alpha", "other"); err != nil {
		t.Fatal(err)
	}
	row, err := Resolve(ctx, f.st, f.scope(t, f.repo), "feature/alpha")
	if err != nil || row.ID != f.alphaID {
		t.Fatalf("Resolve(feature/alpha) = #%d, %v; want the branch match #%d", row.ID, err, f.alphaID)
	}
}

func TestResolveNoMatch(t *testing.T) {
	f := newSelectorFixture(t)
	ctx := context.Background()
	outside := fs_path.Canonical(t.TempDir())
	unregistered := filepath.Join(t.TempDir(), "other")
	mkRepoOnBranch(t, unregistered, "main")
	cases := []struct {
		name     string
		cwd      string
		selector string
		want     []string
	}{
		{
			"an unknown name suggests the nearest",
			f.repo,
			"feature/alpah",
			[]string{`no worktree matches "feature/alpah"`, "did you mean: feature/alpha"},
		},
		{"a deleted worktree", f.repo, "feature/gone", []string{`no worktree matches "feature/gone"`}},
		{"an unknown id", f.repo, "#999", []string{"no active worktree has that id"}},
		{"an unregistered worktree directory", f.repo, f.loose, []string{f.loose + " is not inside a registered worktree"}},
		{"the cwd outside every worktree", outside, ".", []string{outside + " is not inside a registered worktree"}},
		{"dash outside a repo", outside, "-", []string{"not inside a git repository"}},
		{"a name in an unregistered repo", unregistered, "feature/alpha", []string{"is not registered with treeman"}},
		{"dash with nothing visited", f.repo, "-", []string{"has been visited"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Resolve(ctx, f.st, f.scope(t, tc.cwd), tc.selector)
			if code := cli_err.ExitCode(err); code != cli_err.KindNotFound.ExitCode() {
				t.Fatalf("Resolve(%q) = %v (exit %d); want a not-found error", tc.selector, err, code)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error does not contain %q:\n%v", want, err)
				}
			}
		})
	}
}

func TestResolveNameOutsideARepoSearchesEveryRepo(t *testing.T) {
	f := newSelectorFixture(t)
	row, err := Resolve(context.Background(), f.st, f.scope(t, t.TempDir()), "feature/beta")
	if err != nil || row.ID != f.betaID {
		t.Fatalf("Resolve(feature/beta) outside a repo = #%d, %v; want #%d", row.ID, err, f.betaID)
	}
}

func TestResolveInvalidIDIsAUsageError(t *testing.T) {
	f := newSelectorFixture(t)
	for _, s := range []string{"#", "#0", "#-3", "#abc"} {
		_, err := Resolve(context.Background(), f.st, f.scope(t, f.repo), s)
		if code := cli_err.ExitCode(err); code != cli_err.KindUsage.ExitCode() {
			t.Errorf("Resolve(%q) = %v (exit %d); want a usage error", s, err, code)
		}
	}
}

func TestResolveStaleEntryByPath(t *testing.T) {
	f := newSelectorFixture(t)
	ctx := context.Background()
	stale := filepath.Join(f.repo, ".worktrees", "stale")
	id, err := f.st.EnsureWorktree(ctx, f.repoID, stale, "stale_slug", "feature/stale")
	if err != nil {
		t.Fatal(err)
	}
	row, err := Resolve(ctx, f.st, f.scope(t, f.repo), stale)
	if err != nil || row.ID != id {
		t.Fatalf("Resolve(%s) of a removed directory = #%d, %v; want its registry row #%d", stale, row.ID, err, id)
	}
}

func TestResolveCheckout(t *testing.T) {
	f := newSelectorFixture(t)
	ctx := context.Background()
	if _, err := f.st.DB.ExecContext(ctx, "UPDATE worktrees SET deleted_at = 1 WHERE id = ?", f.mainID); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		cwd      string
		selector string
		want     string
	}{
		{"a registered worktree", f.repo, "feature/beta", f.beta},
		{"an unregistered linked worktree from inside it", f.loose, "", f.loose},
		{"an unregistered linked worktree by path", f.repo, f.loose, f.loose},
		{"the unenrolled main checkout from its root", f.repo, ".", f.repo},
		{"main when the main worktree is not enrolled", f.alpha, "main", f.repo},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveCheckout(ctx, f.st, f.scope(t, tc.cwd), tc.selector)
			if err != nil {
				t.Fatalf("ResolveCheckout(%q): %v", tc.selector, err)
			}
			if got.Path != tc.want || got.RepoRoot != f.repo {
				t.Errorf("ResolveCheckout(%q) = %+v, want path %s in repo %s", tc.selector, got, tc.want, f.repo)
			}
		})
	}
	if _, err := ResolveCheckout(ctx, f.st, f.scope(t, f.repo), "feature/loose"); cli_err.ExitCode(err) != cli_err.KindNotFound.ExitCode() {
		t.Errorf("a name never falls back to a directory: ResolveCheckout(feature/loose) = %v", err)
	}
}

func TestNamesListsBranchesThenSlugs(t *testing.T) {
	f := newSelectorFixture(t)
	got, err := Names(context.Background(), f.st, f.scope(t, f.repo))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"develop", "feature/alpha", "feature/beta", "app_main", "shared_slug"}
	if !slices.Equal(got, want) {
		t.Errorf("Names = %q, want %q", got, want)
	}
}

func TestResolveSurfacesStoreErrors(t *testing.T) {
	f := newSelectorFixture(t)
	scope := f.scope(t, f.alpha)
	if _, err := f.st.DB.ExecContext(context.Background(), "DROP TABLE worktrees"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{".", "feature/alpha", "#1", "-", "main"} {
		_, err := Resolve(context.Background(), f.st, scope, s)
		if err == nil || cli_err.ExitCode(err) == cli_err.KindNotFound.ExitCode() {
			t.Errorf("Resolve(%q) on an unreadable registry = %v; want the query error, not \"no match\"", s, err)
		}
	}
}
