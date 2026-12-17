package cmd

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
)

func listGoldenRows(now time.Time) []wtRow {
	return []wtRow{
		{
			ID: 1, Slug: "main_develop_43d264f7", Branch: "develop",
			Path: "/src/app", DisplayPath: ".", RepoPath: "/src/app", IsMain: true,
			CreatedAtMs: now.Add(-6*time.Hour - 10*time.Minute).UnixMilli(),
			State:       store.StateReady, StateLabel: "ready",
			Ports: map[string]uint16{"web": 8000},
		},
		{
			ID: 2, Slug: "wt_2a24b326", Branch: "master",
			Path: "/src/app/.worktrees/master", DisplayPath: ".worktrees/master", RepoPath: "/src/app",
			CreatedAtMs: now.Add(-3*time.Hour - 10*time.Minute).UnixMilli(),
			State:       store.StateReady, StateLabel: "ready",
			Ports: map[string]uint16{"web": 8077, "ws": 6078},
		},
		{
			ID: 3, Slug: "wt_2a24b327", Branch: "feature/checkout-redesign",
			Path: "/src/app/.worktrees/feature/checkout-redesign", DisplayPath: ".worktrees/feature/checkout-redesign",
			RepoPath:    "/src/app",
			CreatedAtMs: now.Add(-5*time.Minute - 10*time.Second).UnixMilli(),
			State:       store.StateDormant, StateLabel: "dormant",
			Ports: map[string]uint16{"web": 8001, "ws": 6002},
		},
	}
}

func trimLineEnds(s string) string {
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " ")
	}
	return strings.Join(lines, "\n")
}

func TestRenderWtListGolden(t *testing.T) {
	_ = ui.SetColorMode("never")
	defer func() { _ = ui.SetColorMode("auto") }()
	t.Setenv("COLUMNS", "200")
	now := time.Now()
	rows := listGoldenRows(now)

	cases := []struct {
		name string
		mode ui.Mode
		cols string
		want string
	}{
		{
			name: "default human",
			mode: ui.ModeHuman,
			cols: wtListDefaultColumns,
			want: "" +
				"BRANCH                     STATE    PORTS             AGE  PATH\n" +
				"─────────────────────────  ───────  ────────────────  ───  ────────────────────────────────────\n" +
				"develop *                  ready    web:8000          6h   .\n" +
				"master                     ready    web:8077 ws:6078  3h   .worktrees/master\n" +
				"feature/checkout-redesign  dormant  web:8001 ws:6002  5m   .worktrees/feature/checkout-redesign\n",
		},
		{
			name: "columns human",
			mode: ui.ModeHuman,
			cols: "path,branch,state",
			want: "" +
				"PATH                                  BRANCH                     STATE\n" +
				"────────────────────────────────────  ─────────────────────────  ───────\n" +
				".                                     develop *                  ready\n" +
				".worktrees/master                     master                     ready\n" +
				".worktrees/feature/checkout-redesign  feature/checkout-redesign  dormant\n",
		},
		{
			name: "default plain",
			mode: ui.ModePlain,
			cols: wtListDefaultColumns,
			want: "" +
				"develop *\tready\tweb:8000\t6h\t.\n" +
				"master\tready\tweb:8077 ws:6078\t3h\t.worktrees/master\n" +
				"feature/checkout-redesign\tdormant\tweb:8001 ws:6002\t5m\t.worktrees/feature/checkout-redesign\n",
		},
		{
			name: "columns plain",
			mode: ui.ModePlain,
			cols: "path,branch",
			want: "" +
				".\tdevelop *\n" +
				".worktrees/master\tmaster\n" +
				".worktrees/feature/checkout-redesign\tfeature/checkout-redesign\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cols, err := selectWtListColumns(tc.cols)
			if err != nil {
				t.Fatal(err)
			}
			c := newCapturedOutput(t, tc.mode)
			renderWtList(c.out, rows, cols)
			got := c.stdout.String()
			want := tc.want
			if tc.mode == ui.ModeHuman {
				got, want = trimLineEnds(got), trimLineEnds(want)
			}
			if got != want {
				t.Errorf("output mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
			}
		})
	}
}

func TestWtListUnknownColumnNamesTheValidOnes(t *testing.T) {
	_, err := selectWtListColumns("branch,nope")
	if err == nil {
		t.Fatal("unknown column must fail")
	}
	if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
		t.Errorf("exit code = %d, want %d (%v)", cli_err.ExitCode(err), cli_err.KindUsage.ExitCode(), err)
	}
	for _, want := range []string{"nope", "branch", "state", "ports", "age", "path", "slug", "id", "repo", "status", "size", "head", "visited"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestWtListProbesRunOnlyWhenSelected(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repo := t.TempDir()
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []struct{ dir, slug, branch string }{
		{"main", "main", "main"},
		{"feat", "feat", "feature/x"},
	} {
		if _, err := st.EnsureWorktree(ctx, repoID, filepath.Join(repo, w.dir), w.slug, w.branch); err != nil {
			t.Fatal(err)
		}
	}

	var statusCalls, sizeCalls, headCalls int
	probes := defaultWtListProbes()
	probes.status = func(context.Context, *wtRow) { statusCalls++ }
	probes.size = func(context.Context, string) int64 { sizeCalls++; return 1 }
	probes.head = func(context.Context, []wtRow) { headCalls++ }
	scope := wtListScope{repoPath: repo, singleRepo: true}

	run := func(cols string) {
		t.Helper()
		parsed, err := selectWtListColumns(cols)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := loadWtList(ctx, st, scope, parsed, nil, "visited", probes)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("loaded %d rows, want 2", len(rows))
		}
	}

	run(wtListDefaultColumns)
	if statusCalls != 0 || sizeCalls != 0 || headCalls != 0 {
		t.Fatalf("default columns ran probes: status=%d size=%d head=%d", statusCalls, sizeCalls, headCalls)
	}

	run("status")
	if statusCalls != 2 || sizeCalls != 0 || headCalls != 0 {
		t.Fatalf("status column ran probes: status=%d size=%d head=%d", statusCalls, sizeCalls, headCalls)
	}

	statusCalls = 0
	run("size")
	if statusCalls != 0 || sizeCalls != 2 || headCalls != 0 {
		t.Fatalf("size column ran probes: status=%d size=%d head=%d", statusCalls, sizeCalls, headCalls)
	}

	sizeCalls = 0
	run("head")
	if statusCalls != 0 || sizeCalls != 0 || headCalls != 1 {
		t.Fatalf("head column ran probes: status=%d size=%d head=%d", statusCalls, sizeCalls, headCalls)
	}
}

func TestWtListFilterSortAndPaths(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repo := t.TempDir()
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	mainID, err := st.EnsureWorktree(ctx, repoID, repo, "main", "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeSetUp(ctx, mainID); err != nil {
		t.Fatal(err)
	}
	featPath := filepath.Join(repo, ".worktrees", "feat")
	if _, err := st.EnsureWorktree(ctx, repoID, featPath, "feat", "feature/x"); err != nil {
		t.Fatal(err)
	}

	cols, err := selectWtListColumns("id,state,path")
	if err != nil {
		t.Fatal(err)
	}
	scope := wtListScope{repoPath: repo, singleRepo: true}
	rows, err := loadWtList(ctx, st, scope, cols, []string{"dormant"}, "visited", defaultWtListProbes())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Branch != "feature/x" || rows[0].State != store.StateDormant {
		t.Fatalf("dormant filter = %+v", rows)
	}
	if rows[0].DisplayPath != filepath.Join(".worktrees", "feat") {
		t.Errorf("single-repo path = %q, want relative to repo", rows[0].DisplayPath)
	}

	rows, err = loadWtList(ctx, st, wtListScope{}, cols, nil, "visited", defaultWtListProbes())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].DisplayPath != repo {
		t.Fatalf("all-repos paths = %+v", rows)
	}

	rows, err = loadWtList(ctx, st, scope, cols, nil, "branch", defaultWtListProbes())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Branch != "feature/x" || rows[1].Branch != "main" {
		t.Fatalf("branch sort = %+v", rows)
	}
	if _, err := loadWtList(ctx, st, scope, cols, nil, "mtime", defaultWtListProbes()); err == nil {
		t.Error("unknown --sort must fail")
	}
}

func TestWtListServicesColumn(t *testing.T) {
	_ = ui.SetColorMode("never")
	defer func() { _ = ui.SetColorMode("auto") }()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repo := t.TempDir()
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtPath := filepath.Join(repo, ".worktrees", "feat")
	if _, err := st.EnsureWorktree(ctx, repoID, wtPath, "feat", "feature"); err != nil {
		t.Fatal(err)
	}
	cols, err := selectWtListColumns("branch,services")
	if err != nil {
		t.Fatal(err)
	}
	probes := defaultWtListProbes()
	probes.services = func(_ context.Context, rows []wtRow) error {
		for i := range rows {
			rows[i].ServiceRunning, rows[i].ServiceTotal = 2, 4
		}
		return nil
	}
	rows, err := loadWtList(ctx, st, wtListScope{repoPath: repo, singleRepo: true}, cols, nil, "visited", probes)
	if err != nil {
		t.Fatal(err)
	}
	c := newCapturedOutput(t, ui.ModePlain)
	renderWtList(c.out, rows, cols)
	if got := c.stdout.String(); !strings.Contains(got, "\t2/4\n") {
		t.Fatalf("services column output = %q, want 2/4", got)
	}
	needs := wtListNeedsForColumns(cols)
	if needs&wtNeedServices == 0 {
		t.Fatal("selecting the services column must set wtNeedServices")
	}
}
