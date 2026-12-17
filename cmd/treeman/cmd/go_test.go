package cmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/fs_path"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
)

type goCmdFixture struct {
	st         *store.Store
	repo       string
	existing   string
	repoID     int64
	existingID int64
}

func newGoCmdFixture(t *testing.T) goCmdFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "treeman.db"))
	raw, _ := newGitRepo(t)
	f := goCmdFixture{repo: fs_path.Canonical(raw)}
	goRunGit(t, f.repo, "worktree", "add", "-q", "-b", "feature/existing", filepath.Join(f.repo, ".worktrees", "existing"))
	f.existing = filepath.Join(f.repo, ".worktrees", "existing")
	ctx := context.Background()
	st, err := openSharedStore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.st = st
	if f.repoID, err = st.EnsureRepo(ctx, f.repo, "repo"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.EnsureMainWorktree(ctx, f.repoID, f.repo, "main_main", "main"); err != nil {
		t.Fatal(err)
	}
	if f.existingID, err = st.EnsureWorktree(ctx, f.repoID, f.existing, "existing", "feature/existing"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeSetUp(ctx, f.existingID); err != nil {
		t.Fatal(err)
	}
	return f
}

func goRunGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func runGoCommand(t *testing.T, mode ui.Mode, args ...string) (capturedOutput, error) {
	t.Helper()
	c := newCapturedOutput(t, mode)
	err := GoCmd().Run(c.ctx, append([]string{"go"}, args...))
	return c, err
}

func assertGoHeaderUnchanged(t *testing.T, repo, before string) {
	t.Helper()
	if got := goRunGit(t, repo, "rev-parse", "HEAD"); got != before {
		t.Errorf("main HEAD moved from %s to %s", before, got)
	}
	if got := goRunGit(t, repo, "branch", "--show-current"); got != "main" {
		t.Errorf("main checkout moved to branch %q, want main", got)
	}
}

func TestGoPrintsOnePath(t *testing.T) {
	cases := []struct {
		name string
		args func(f goCmdFixture) []string
		want func(f goCmdFixture) string
	}{
		{
			"existing worktree",
			func(f goCmdFixture) []string { return []string{"feature/existing"} },
			func(f goCmdFixture) string { return f.existing },
		},
		{"slug", func(f goCmdFixture) []string { return []string{"existing"} }, func(f goCmdFixture) string { return f.existing }},
		{"path", func(f goCmdFixture) []string { return []string{f.existing} }, func(f goCmdFixture) string { return f.existing }},
		{"main", func(f goCmdFixture) []string { return []string{"main"} }, func(f goCmdFixture) string { return f.repo }},
		{
			"previous",
			func(f goCmdFixture) []string { return []string{"-"} },
			func(f goCmdFixture) string { return f.existing },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newGoCmdFixture(t)
			t.Chdir(f.repo)
			before := goRunGit(t, f.repo, "rev-parse", "HEAD")
			if tc.name == "previous" {
				first, err := runGoCommand(t, ui.ModePlain, "feature/existing")
				if err != nil {
					t.Fatalf("visit existing worktree: %v", err)
				}
				if first.stdout.String() != f.existing+"\n" {
					t.Fatalf("visit stdout = %q, want %q", first.stdout.String(), f.existing+"\n")
				}
			}
			c, err := runGoCommand(t, ui.ModePlain, tc.args(f)...)
			if err != nil {
				t.Fatalf("go %v: %v", tc.args(f), err)
			}
			want := tc.want(f)
			if c.stdout.String() != want+"\n" {
				t.Errorf("stdout = %q, want exactly one line %q", c.stdout.String(), want)
			}
			assertGoHeaderUnchanged(t, f.repo, before)
		})
	}
}

func TestGoJSONPrintsDestination(t *testing.T) {
	f := newGoCmdFixture(t)
	t.Chdir(f.repo)
	c, err := runGoCommand(t, ui.ModeJSON, "feature/existing")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"path":"` + filepath.ToSlash(f.existing) + `"}` + "\n"
	if c.stdout.String() != want {
		t.Errorf("stdout = %q, want %q", c.stdout.String(), want)
	}
}

func TestGoNoCreateUnknownExitsNotFoundAndCreatesNothing(t *testing.T) {
	f := newGoCmdFixture(t)
	t.Chdir(f.repo)
	beforeWorktrees := goRunGit(t, f.repo, "worktree", "list", "--porcelain")
	beforeBranches := goRunGit(t, f.repo, "branch", "--list")
	beforeRows := countWorktreeRows(t, f.st)

	c, err := runGoCommand(t, ui.ModePlain, "--no-create", "feature/ghost")
	if code := cli_err.ExitCode(err); code != cli_err.KindNotFound.ExitCode() {
		t.Fatalf("exit = %d, want %d (err %v)", code, cli_err.KindNotFound.ExitCode(), err)
	}
	if c.stdout.String() != "" {
		t.Errorf("stdout = %q, want empty on failure", c.stdout.String())
	}
	if after := goRunGit(t, f.repo, "worktree", "list", "--porcelain"); after != beforeWorktrees {
		t.Errorf("--no-create changed git worktrees:\nbefore:\n%s\nafter:\n%s", beforeWorktrees, after)
	}
	if after := goRunGit(t, f.repo, "branch", "--list"); after != beforeBranches {
		t.Errorf("--no-create changed branches:\nbefore:\n%s\nafter:\n%s", beforeBranches, after)
	}
	if after := countWorktreeRows(t, f.st); after != beforeRows {
		t.Errorf("--no-create changed registry rows from %d to %d", beforeRows, after)
	}
	if _, err := os.Stat(filepath.Join(f.repo, ".worktrees", "feature", "ghost")); err == nil {
		t.Error("--no-create created the worktree directory")
	}
}

func TestGoRejectsExtraArgument(t *testing.T) {
	f := newGoCmdFixture(t)
	t.Chdir(f.repo)
	_, err := runGoCommand(t, ui.ModePlain, "feature/existing", "extra")
	if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
		t.Fatalf("err = %v (exit %d), want a usage error", err, cli_err.ExitCode(err))
	}
}

func countWorktreeRows(t *testing.T, st *store.Store) int {
	t.Helper()
	var n int
	if err := st.DB.QueryRowContext(context.Background(), `SELECT count(*) FROM worktrees`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestGoPickerCtrlCCreatesFromTheQuery(t *testing.T) {
	got, err := goPickOf([]string{"feature/KON-12345-other"}, tui.Result{Index: 0, Query: "KON-1234", Canceled: true}, tui.ErrCanceled)
	if err != nil || got != (goPick{kind: goPickCreate, target: "KON-1234"}) {
		t.Fatalf("ctrl+c pick = %+v, %v; want create from the query KON-1234", got, err)
	}
}

func TestGoPickerOutcomes(t *testing.T) {
	targets := []string{"feature/a", "feature/b"}
	failure := errors.New("no tty")
	for _, tc := range []struct {
		name    string
		res     tui.Result
		err     error
		want    goPick
		wantErr error
	}{
		{"enter goes to the highlighted target", tui.Result{Index: 1, Query: "b"}, nil, goPick{kind: goPickExisting, target: "feature/b"}, nil},
		{"enter on an unmatched query creates", tui.Result{Index: -1, Query: "KON-9"}, nil, goPick{kind: goPickCreate, target: "KON-9"}, nil},
		{"esc quits", tui.Result{Index: 0, Query: "a", Canceled: true}, tui.ErrAborted, goPick{kind: goPickQuit}, nil},
		{"a picker failure surfaces", tui.Result{}, failure, goPick{}, failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := goPickOf(targets, tc.res, tc.err)
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("goPickOf = %+v, %v; want %+v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
