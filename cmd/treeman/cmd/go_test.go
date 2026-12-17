package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/fs_path"
	"github.com/stubbedev/treeman/internal/rpc_test"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/rpc"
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

func TestGoPickerOutcomes(t *testing.T) {
	targets := []string{"feature/a", "feature/b"}
	for _, tc := range []struct {
		name string
		res  tui.Result
		want goPick
	}{
		{"enter goes to the highlighted target", tui.Result{Outcome: tui.OutcomeAccept, Index: 1, Indices: []int{1}, Query: "b"}, goPick{kind: goPickExisting, target: "feature/b"}},
		{"the secondary action creates from the query", tui.Result{Outcome: tui.OutcomeSecondary, Index: -1, Query: "KON-9"}, goPick{kind: goPickCreate, target: "KON-9"}},
		{"quit quits", tui.Result{Outcome: tui.OutcomeQuit, Index: -1, Query: "a"}, goPick{kind: goPickQuit}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := goPickOf(targets, tc.res); got != tc.want {
				t.Fatalf("goPickOf = %+v; want %+v", got, tc.want)
			}
		})
	}
}

const goPartialBranch = "feature/KON-14779-open-portal-cf-values-under-thumbnail"

func (f goCmdFixture) addWorktree(t *testing.T, branch, dir string) string {
	t.Helper()
	path := filepath.Join(f.repo, ".worktrees", dir)
	goRunGit(t, f.repo, "worktree", "add", "-q", "-b", branch, path)
	return path
}

func goCreatedPathDaemon(t *testing.T, path string) *rpc_test.RecordingDaemon {
	t.Helper()
	return rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindPlanResult, TaskResults: []rpc.TaskResult{
		{Type: rpc.TaskWorktreeCreate, OK: true, PayloadJSON: `{"wt_path":"` + filepath.ToSlash(path) + `"}`},
	}})
}

func goCreateArgs(d *rpc_test.RecordingDaemon) []rpc.WorktreeCreateArgs {
	var out []rpc.WorktreeCreateArgs
	for _, task := range d.QueuedTasks() {
		if task.Type == rpc.TaskWorktreeCreate {
			out = append(out, rpc.WorktreeCreateArgsOf(task))
		}
	}
	return out
}

func TestGoPartialLandsOnTheOnlyMatchingWorktree(t *testing.T) {
	f := newGoCmdFixture(t)
	t.Chdir(f.repo)
	want := f.addWorktree(t, goPartialBranch, "kon")
	f.addWorktree(t, "feature/KON-147790-other", "other")
	d := rpc_test.Serve(t)
	for _, selector := range []string{"KON-14779", "kon-14779", "open-portal"} {
		c, err := runGoCommand(t, ui.ModePlain, "--no-create", selector)
		if err != nil {
			t.Fatalf("go %s: %v", selector, err)
		}
		if c.stdout.String() != want+"\n" {
			t.Errorf("go %s stdout = %q, want %q", selector, c.stdout.String(), want+"\n")
		}
	}
	if args := goCreateArgs(d); len(args) != 0 {
		t.Errorf("landing on an existing worktree queued creates %+v", args)
	}
}

func TestGoPartialCreatesTheWorktreeOfTheOnlyMatchingBranch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		branch   string
		ref      string
		wantFrom string
	}{
		{"local branch", "feature/KON-2-thing", "refs/heads/feature/KON-2-thing", ""},
		{"remote branch tracks it", "feature/KON-2-remote", "refs/remotes/origin/feature/KON-2-remote", "feature/KON-2-remote"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGoCmdFixture(t)
			t.Chdir(f.repo)
			goRunGit(t, f.repo, "update-ref", tc.ref, "HEAD")
			created := filepath.Join(f.repo, ".worktrees", "created")
			d := goCreatedPathDaemon(t, created)
			c, err := runGoCommand(t, ui.ModePlain, "KON-2")
			if err != nil {
				t.Fatalf("go KON-2: %v", err)
			}
			if c.stdout.String() != created+"\n" {
				t.Errorf("stdout = %q, want %q", c.stdout.String(), created+"\n")
			}
			args := goCreateArgs(d)
			if len(args) != 1 || args[0].Branch != tc.branch || args[0].From != tc.wantFrom {
				t.Fatalf("queued creates %+v, want one of %s from %q", args, tc.branch, tc.wantFrom)
			}
		})
	}
}

func TestGoAmbiguousPartialWithoutTerminalListsTheCandidates(t *testing.T) {
	f := newGoCmdFixture(t)
	t.Chdir(f.repo)
	f.addWorktree(t, "feature/KON-5-login", "login")
	goRunGit(t, f.repo, "branch", "bugfix/KON-5-logout")
	d := rpc_test.Serve(t)
	for _, mode := range []ui.Mode{ui.ModePlain, ui.ModeJSON} {
		c, err := runGoCommand(t, mode, "KON-5")
		if code := cli_err.ExitCode(err); code != cli_err.KindAmbiguous.ExitCode() {
			t.Fatalf("exit = %d, want %d (err %v)", code, cli_err.KindAmbiguous.ExitCode(), err)
		}
		for _, want := range []string{"feature/KON-5-login", "bugfix/KON-5-logout"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not list %s", err, want)
			}
		}
		if c.stdout.String() != "" {
			t.Errorf("stdout = %q, want empty on failure", c.stdout.String())
		}
	}
	if args := goCreateArgs(d); len(args) != 0 {
		t.Errorf("an ambiguous selector queued creates %+v", args)
	}
}

func TestGoUnmatchedTicketKeyWithoutTerminalCreatesNoBareBranch(t *testing.T) {
	f := newGoCmdFixture(t)
	t.Chdir(f.repo)
	f.addWorktree(t, "feature/KON-147790-other", "other")
	beforeBranches := goRunGit(t, f.repo, "branch", "--list")
	d := rpc_test.Serve(t)
	c, err := runGoCommand(t, ui.ModePlain, "KON-14779")
	if code := cli_err.ExitCode(err); code != cli_err.KindNotFound.ExitCode() {
		t.Fatalf("exit = %d, want %d (err %v)", code, cli_err.KindNotFound.ExitCode(), err)
	}
	if !strings.Contains(err.Error(), "treeman go feature/KON-14779-<name>") {
		t.Errorf("error %q does not suggest the full branch name", err)
	}
	if c.stdout.String() != "" {
		t.Errorf("stdout = %q, want empty on failure", c.stdout.String())
	}
	if args := goCreateArgs(d); len(args) != 0 {
		t.Errorf("an unmatched ticket key queued creates %+v", args)
	}
	if after := goRunGit(t, f.repo, "branch", "--list"); after != beforeBranches {
		t.Errorf("branches changed:\nbefore:\n%s\nafter:\n%s", beforeBranches, after)
	}
}

func TestGoUnmatchedFullBranchNameWithoutTerminalCreatesIt(t *testing.T) {
	f := newGoCmdFixture(t)
	t.Chdir(f.repo)
	created := filepath.Join(f.repo, ".worktrees", "created")
	d := goCreatedPathDaemon(t, created)
	if _, err := runGoCommand(t, ui.ModePlain, "feature/KON-9-new"); err != nil {
		t.Fatalf("go feature/KON-9-new: %v", err)
	}
	if args := goCreateArgs(d); len(args) != 1 || args[0].Branch != "feature/KON-9-new" {
		t.Fatalf("queued creates %+v, want one of feature/KON-9-new", args)
	}
}

func TestGoExactMatchWinsOverPartial(t *testing.T) {
	f := newGoCmdFixture(t)
	t.Chdir(f.repo)
	exact := f.addWorktree(t, "KON-7", "kon-7")
	f.addWorktree(t, "feature/KON-7-longer", "kon-7-longer")
	d := rpc_test.Serve(t)
	c, err := runGoCommand(t, ui.ModePlain, "KON-7")
	if err != nil {
		t.Fatalf("go KON-7: %v", err)
	}
	if c.stdout.String() != exact+"\n" {
		t.Errorf("stdout = %q, want the exact match %q", c.stdout.String(), exact+"\n")
	}
	if args := goCreateArgs(d); len(args) != 0 {
		t.Errorf("an exact match queued creates %+v", args)
	}
}

func TestGoSessionFallback(t *testing.T) {
	for _, tc := range []struct {
		session  goSession
		selector string
		want     goFallback
	}{
		{goInteractive, "KON-14779", goFallbackWizard},
		{goInteractive, "experiment", goFallbackWizard},
		{goInteractive, "feature/KON-1-x", goFallbackCreate},
		{goScripted, "KON-14779", goFallbackRefuse},
		{goScripted, "kon 14779 fix login", goFallbackRefuse},
		{goScripted, "experiment", goFallbackCreate},
		{goScripted, "feature/KON-1-x", goFallbackCreate},
	} {
		if got := tc.session.fallback(tc.selector); got != tc.want {
			t.Errorf("session %d fallback(%q) = %d, want %d", tc.session, tc.selector, got, tc.want)
		}
	}
}

func TestSwitchMenuOnlyKeepsRowsAlignedWithTargets(t *testing.T) {
	menu := switchMenu{
		worktrees: []markerRow{{path: "/a"}, {path: "/b"}},
		branches:  []string{"[branch]   c", "[branch]   d"},
		targets:   []string{"a", "b", "c", "d"},
	}
	got := menu.only([]string{"b", "d"})
	if len(got.worktrees) != 1 || got.worktrees[0].path != "/b" ||
		!slices.Equal(got.branches, []string{"[branch]   d"}) || !slices.Equal(got.targets, []string{"b", "d"}) {
		t.Fatalf("only = %+v, want worktree b and branch d", got)
	}
}
