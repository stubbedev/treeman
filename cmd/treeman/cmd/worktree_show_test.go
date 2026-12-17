package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/fs_path"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/ports"
	"github.com/stubbedev/treeman/internal/rpc_test"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// TestTearingDownPaths asserts the picker-side filter: a worktree
// mid-teardown surfaces its path (so occupiedWorktrees drops it from
// the switch/delete pickers), and drops off the set once teardown
// ends.
func TestTearingDownPaths(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "treeman.db")
	t.Setenv("TREEMAN_DB_PATH", dbPath)
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt", "feature-x", "feature-x")

	tearing := func() map[string]bool {
		t.Helper()
		paths, err := tearingDownPaths(ctx, "/tmp/repo")
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	if paths := tearing(); len(paths) != 0 {
		t.Fatalf("no delete events yet — want empty set, got %v", paths)
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeDeleteStart, "start", repoID, wtID, "", 0, nil)
	if paths := tearing(); !paths["/tmp/repo/wt"] {
		t.Fatalf("teardown in flight — want /tmp/repo/wt in set, got %v", paths)
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeDeleteEnd, "end", repoID, wtID, "", 0, nil)
	if paths := tearing(); len(paths) != 0 {
		t.Fatalf("teardown done — want empty set, got %v", paths)
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeDeleteStart, "start2", repoID, wtID, "", 0, nil)
	_ = st.WriteEvent(ctx, store.LevelError, store.EvtWorktreeDeleteError, "boom", repoID, wtID, "", 0, nil)
	if paths := tearing(); len(paths) != 0 {
		t.Fatalf("delete:error is latest — a failed teardown must reappear, got %v", paths)
	}
}

const showTestConfig = `connections:
  mysql:
    host: 127.0.0.1
    port: 3306
    user: root
ports:
  web:
    range: [18000, 18010]
stores:
  app:
    engine: mysql
    name: app_{slug}
  test:
    engine: mysql
    name: app_testing_{slug}
    workers: 2
`

func newShowFixture(t *testing.T) (repo, wtPath string, wtID int64) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "treeman.db")
	t.Setenv("TREEMAN_DB_PATH", dbPath)
	setMissingDaemonSocket(t)
	repo = fs_path.Canonical(t.TempDir())
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(showTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	wtPath = filepath.Join(repo, ".worktrees", "feature-x")
	if err := os.MkdirAll(wtPath, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, repo, filepath.Base(repo))
	if err != nil {
		t.Fatal(err)
	}
	wtID, err = st.EnsureWorktree(ctx, repoID, wtPath, "wt_2a24b326", "feature/x")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AllocateWorktreePort(ctx, repoID, wtID, "web", 18001); err != nil {
		t.Fatal(err)
	}
	return repo, wtPath, wtID
}

type shownWorktree struct {
	repo, wtPath string
	wtID         int64
	obj          cli_out.Worktree
}

func shownWorktreeJSONFromCwd(t *testing.T) shownWorktree {
	t.Helper()
	repo, wtPath, wtID := newShowFixture(t)
	t.Chdir(wtPath)
	c := newCapturedOutput(t, ui.ModeJSON)
	if err := showWorktree(c.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var obj cli_out.Worktree
	if err := json.Unmarshal(c.stdout.Bytes(), &obj); err != nil {
		t.Fatalf("decode show JSON: %v\n%s", err, c.stdout.String())
	}
	return shownWorktree{repo: repo, wtPath: wtPath, wtID: wtID, obj: obj}
}

func TestWorktreeShowJSONFromCwd(t *testing.T) {
	shown := shownWorktreeJSONFromCwd(t)
	obj := shown.obj
	if obj.ID != shown.wtID || obj.Slug != "wt_2a24b326" || obj.Path != shown.wtPath || obj.Repo != shown.repo {
		t.Fatalf("identity = %+v", obj)
	}
	if obj.Branch == nil || *obj.Branch != "feature/x" {
		t.Fatalf("branch = %v, want feature/x", obj.Branch)
	}
	if obj.CreatedAt == nil {
		t.Fatal("created_at is null when resolved from the cwd")
	}
}

func TestWorktreeShowJSONStoresAndPorts(t *testing.T) {
	obj := shownWorktreeJSONFromCwd(t).obj
	if obj.Ports["web"] != 18001 {
		t.Fatalf("ports = %v, want web=18001", obj.Ports)
	}
	if len(obj.Stores) != 2 {
		t.Fatalf("stores = %+v, want app and test", obj.Stores)
	}
	app := obj.Stores[0]
	if app.ID != "app" || app.Engine != "mysql" || app.Name != "app_wt_2a24b326" ||
		app.Scope != "worktree" || app.Server != "shared" ||
		app.Host == nil || *app.Host != "127.0.0.1" || app.Port == nil || *app.Port != 3306 {
		t.Fatalf("app store = %+v", app)
	}
	if obj.Stores[1].Name != "app_testing_wt_2a24b326" {
		t.Fatalf("test store = %+v", obj.Stores[1])
	}
}

func TestRenderWorktreeCardGolden(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	setupView := worktree.View{
		Worktree: cli_out.Worktree{
			ID:     12,
			Slug:   "wt_2a24b326",
			Branch: cli_out.String("feature/checkout-redesign"),
			Path:   "/src/app/.worktrees/feature/checkout-redesign",
			Repo:   "/src/app",
			State:  "ready",
			Ports:  map[string]uint16{"web": 8001, "assets": 3001},
			Stores: []cli_out.Store{
				{
					ID: "app", Engine: "mysql", Name: "app_wt_2a24b326", Scope: "branch", Server: "shared",
					Host: cli_out.String("127.0.0.1"), Port: cli_out.Int64(3306),
				},
				{
					ID: "test", Engine: "mysql", Name: "app_testing_wt_2a24b326", Scope: "worktree", Server: "private",
					Host: cli_out.String("127.0.0.1"), Port: cli_out.Int64(13306),
				},
				{ID: "search", Engine: "elasticsearch", Name: "idx_wt_2a24b326", Scope: "branch", Server: "shared"},
			},
		},
		StateLabel:  "ready",
		CreatedAtMs: now.Add(-5 * time.Hour).UnixMilli(),
		SetupAtMs:   now.Add(-2 * time.Hour).UnixMilli(),
		StoreDetails: map[string]worktree.StoreDetail{
			"app":    {ActiveBranch: "feature/checkout-redesign"},
			"test":   {Workers: 8, PrivatePort: 13306, PrivatePortSet: true},
			"search": {},
		},
	}
	dormantView := worktree.View{
		Worktree: cli_out.Worktree{
			ID:     13,
			Slug:   "wt_2a24b327",
			Branch: cli_out.String("feature/dormant"),
			Path:   "/src/app/.worktrees/feature/dormant",
			Repo:   "/src/app",
			State:  "dormant",
		},
		StateLabel:  "dormant",
		CreatedAtMs: now.Add(-5 * time.Minute).UnixMilli(),
	}
	failedView := worktree.View{
		Worktree: cli_out.Worktree{
			ID:          14,
			Slug:        "wt_2a24b328",
			Branch:      cli_out.String("feature/broken"),
			Path:        "/src/app/.worktrees/feature/broken",
			Repo:        "/src/app",
			State:       "error",
			StateDetail: cli_out.String("before-engines: hook exited 4"),
		},
		StateLabel:  "error",
		CreatedAtMs: now.Add(-3 * time.Hour).UnixMilli(),
		SetupAtMs:   now.Add(-3 * time.Hour).UnixMilli(),
	}
	mainView := worktree.View{
		Worktree: cli_out.Worktree{
			ID:     1,
			Slug:   "main_develop_43d264f7",
			Branch: cli_out.String("develop"),
			Path:   "/src/app",
			Repo:   "/src/app",
			IsMain: true,
			State:  "ready",
		},
		StateLabel:  "ready",
		CreatedAtMs: now.Add(-48 * time.Hour).UnixMilli(),
		SetupAtMs:   now.Add(-90 * time.Minute).UnixMilli(),
		MainEnabled: true,
	}
	cases := []struct {
		name string
		view worktree.View
		want string
	}{
		{
			name: "set up",
			view: setupView,
			want: "" +
				"feature/checkout-redesign                          ready\n" +
				"  path      /src/app/.worktrees/feature/checkout-redesign\n" +
				"  id        #12  (slug wt_2a24b326)\n" +
				"  setup     set up 2h ago\n" +
				"  ports     assets  3001  http://localhost:3001\n" +
				"            web     8001  http://localhost:8001\n" +
				"  stores    app     mysql          app_wt_2a24b326  per branch (feature/checkout-redesign)\n" +
				"            test    mysql          app_testing_wt_2a24b326  per worktree, 8 workers, private server :13306\n" +
				"            search  elasticsearch  idx_wt_2a24b326  per branch\n" +
				"\n" +
				"  next: treeman logs -w .    treeman db status    treeman worktree get --help\n",
		},
		{
			name: "dormant",
			view: dormantView,
			want: "" +
				"feature/dormant                                    dormant\n" +
				"  path      /src/app/.worktrees/feature/dormant\n" +
				"  id        #13  (slug wt_2a24b327)\n" +
				"  setup     dormant, created 5m ago\n" +
				"\n" +
				"  next: treeman logs -w .    treeman db status    treeman worktree get --help\n",
		},
		{
			name: "failed",
			view: failedView,
			want: "" +
				"feature/broken                                     error: before-engines: hook exited 4\n" +
				"  path      /src/app/.worktrees/feature/broken\n" +
				"  id        #14  (slug wt_2a24b328)\n" +
				"  setup     set up 3h ago\n" +
				"  logs      treeman logs -w feature/broken --level error\n" +
				"\n" +
				"  next: treeman logs -w feature/broken    treeman db status    treeman worktree get --help\n",
		},
		{
			name: "main",
			view: mainView,
			want: "" +
				"develop                                            ready\n" +
				"  path      /src/app\n" +
				"  id        #1  (slug main_develop_43d264f7, main)\n" +
				"  setup     set up 1h ago\n" +
				"  main      enabled\n" +
				"\n" +
				"  next: treeman logs -w .    treeman db status    treeman worktree get --help\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			selector := "."
			if tc.name == "failed" {
				selector = "feature/broken"
			}
			if got := renderWorktreeCard(tc.view, selector, ui.ModePlain, now); got != tc.want {
				t.Errorf("card mismatch:\n--- got ---\n%s--- want ---\n%s", got, tc.want)
			}
		})
	}
}

func TestWorktreeCardMainEnrollment(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	view := worktree.View{
		Worktree: cli_out.Worktree{
			ID:     1,
			Slug:   "main_main",
			Branch: cli_out.String("main"),
			Path:   "/src/app",
			Repo:   "/src/app",
			IsMain: true,
			State:  "ready",
		},
		StateLabel: "ready",
	}
	if got := renderWorktreeCard(view, "main", ui.ModePlain, now); !strings.Contains(got, "  main      disabled\n") {
		t.Errorf("main card without enrollment should say disabled:\n%s", got)
	}
	view.MainEnabled = true
	if got := renderWorktreeCard(view, "main", ui.ModePlain, now); !strings.Contains(got, "  main      enabled\n") {
		t.Errorf("enrolled main card should say enabled:\n%s", got)
	}
}

func TestWorktreeGetFields(t *testing.T) {
	view := worktree.View{
		Worktree: cli_out.Worktree{
			ID:     12,
			Slug:   "wt_2a24b326",
			Branch: cli_out.String("feature/x"),
			Path:   "/src/app/.worktrees/feature-x",
			Repo:   "/src/app",
			State:  "ready",
			Ports:  map[string]uint16{"web": 8001, "assets": 3001},
			Stores: []cli_out.Store{
				{
					ID: "app", Engine: "mysql", Name: "app_wt_2a24b326", Scope: "worktree", Server: "shared",
					Host: cli_out.String("127.0.0.1"), Port: cli_out.Int64(3306),
				},
				{ID: "cache", Engine: "redis", Name: "cache:wt_2a24b326:", Scope: "worktree", Server: "shared"},
			},
		},
	}
	want := map[string]string{
		"path":             "/src/app/.worktrees/feature-x",
		"branch":           "feature/x",
		"slug":             "wt_2a24b326",
		"id":               "12",
		"state":            "ready",
		"repo":             "/src/app",
		"port.web":         "8001",
		"port.assets":      "3001",
		"url.web":          "http://localhost:8001",
		"url.assets":       "http://localhost:3001",
		"store.app.name":   "app_wt_2a24b326",
		"store.app.host":   "127.0.0.1",
		"store.app.port":   "3306",
		"store.cache.name": "cache:wt_2a24b326:",
	}
	names := worktreeFieldNames(view)
	for field, expected := range want {
		access, ok := worktreeFieldAccessorFor(field)
		if !ok {
			t.Fatalf("field %q is not in the table", field)
		}
		got, ok := access(view, field)
		if !ok || got != expected {
			t.Errorf("field %q = %q, %v; want %q", field, got, ok, expected)
		}
		if !slices.Contains(names, field) {
			t.Errorf("valid fields list lacks %q: %v", field, names)
		}
	}
	for _, absent := range []string{"port.missing", "url.missing", "store.missing.name", "store.cache.host", "store.cache.port"} {
		if access, ok := worktreeFieldAccessorFor(absent); ok {
			if _, ok := access(view, absent); ok {
				t.Errorf("field %q must not exist", absent)
			}
		}
	}
	err := unknownFieldError(view, "nonsense")
	if code := cli_err.ExitCode(err); code != cli_err.KindNotFound.ExitCode() {
		t.Fatalf("unknown field exit = %d, want 4", code)
	}
	for _, wantPart := range []string{"valid fields", "path", "port.web", "store.app.name"} {
		if !strings.Contains(err.Error(), wantPart) {
			t.Errorf("unknown field error lacks %q: %v", wantPart, err)
		}
	}
}

func TestWorktreeGetArgSplitting(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		fields   []string
		selector string
	}{
		{[]string{"path"}, []string{"path"}, ""},
		{[]string{"path", "port.web"}, []string{"path", "port.web"}, ""},
		{[]string{"path", "port.web", "feature/x"}, []string{"path", "port.web"}, "feature/x"},
		{[]string{"path", "main"}, []string{"path"}, "main"},
		{[]string{"path", "bogus"}, []string{"path"}, "bogus"},
	} {
		fields, selector := splitGetArgs(tc.args)
		if strings.Join(fields, ",") != strings.Join(tc.fields, ",") || selector != tc.selector {
			t.Errorf("splitGetArgs(%v) = %v, %q; want %v, %q", tc.args, fields, selector, tc.fields, tc.selector)
		}
	}
}

func TestWorktreeEnvRendersAndEvaluates(t *testing.T) {
	hw := hooks.Worktree{
		RepoRoot: "/src/app",
		Path:     "/src/app/it's a worktree",
		Context: template.Context{
			Slug:  "wt_2a24b326",
			Ports: map[string]uint16{"web": 8001},
			Stores: map[string]template.StoreRef{
				"app": {Name: "app wt_2a24b326"},
			},
		},
	}
	vars := hooks.WorktreeEnv(hw)
	var plain bytes.Buffer
	writeWorktreeEnv(&plain, vars, false)
	if !strings.Contains(plain.String(), "TREEMAN_PORT_WEB=8001\n") {
		t.Fatalf("simple value is not plain: %s", plain.String())
	}
	if !strings.Contains(plain.String(), "TREEMAN_WORKTREE='/src/app/it'\\''s a worktree'\n") {
		t.Fatalf("value with a quote is not shell-quoted:\n%s", plain.String())
	}
	var exported bytes.Buffer
	writeWorktreeEnv(&exported, vars, true)
	for line := range strings.SplitSeq(strings.TrimSpace(exported.String()), "\n") {
		if !strings.HasPrefix(line, "export ") {
			t.Fatalf("--export line lacks export: %q", line)
		}
	}
	cmd := exec.Command(
		"sh",
		"-c",
		`eval "$1"; printf '%s|%s|%s|%s' "$TREEMAN_WORKTREE" "$TREEMAN_SLUG" "$TREEMAN_PORT_WEB" "$TREEMAN_STORE_APP_NAME"`,
		"sh",
		exported.String(),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("eval env: %v\n%s", err, out)
	}
	want := "/src/app/it's a worktree|wt_2a24b326|8001|app wt_2a24b326"
	if string(out) != want {
		t.Fatalf("eval produced %q, want %q", out, want)
	}
}

func TestStoreStatusesUsesTheNewestBuildPerStore(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt", "slug", "feature")
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd, "old",
		repoID, wtID, "", 0, map[string]string{
			"engine": "mysql", "source_db": "app_slug",
			"fingerprint": "old-fp", "cache_hit": "false", "duration_ms": "9000",
		})
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd, "new",
		repoID, wtID, "", 0, map[string]string{
			"engine": "mysql", "source_db": "app_slug",
			"fingerprint": "new-fp", "cache_hit": "true", "duration_ms": "412",
		})
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd, "inc",
		repoID, wtID, "", 0, map[string]string{
			"engine": "mysql", "source_db": "test_slug",
			"fingerprint": "inc-fp", "cache_hit": "false", "incremental": "true", "duration_ms": "1500",
		})
	view := worktree.View{Worktree: cli_out.Worktree{Stores: []cli_out.Store{
		{ID: "app", Engine: "mysql", Name: "app_slug", Scope: "worktree", Server: "shared"},
		{ID: "test", Engine: "mysql", Name: "test_slug", Scope: "worktree", Server: "shared"},
		{ID: "empty", Engine: "mysql", Name: "empty_slug", Scope: "worktree", Server: "shared"},
	}}}
	docs, err := storeStatuses(ctx, st, wtID, view)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 3 {
		t.Fatalf("docs = %+v", docs)
	}
	if docs[0].Fingerprint == nil || *docs[0].Fingerprint != "new-fp" ||
		docs[0].How == nil || *docs[0].How != "cache_hit" ||
		docs[0].DurationMs == nil || *docs[0].DurationMs != 412 || docs[0].BuiltAt == nil {
		t.Errorf("app status = %+v", docs[0])
	}
	if docs[1].How == nil || *docs[1].How != "incremental" || *docs[1].Fingerprint != "inc-fp" {
		t.Errorf("test status = %+v", docs[1])
	}
	if docs[2].Fingerprint != nil || docs[2].How != nil || docs[2].BuiltAt != nil || docs[2].DurationMs != nil {
		t.Errorf("never-built store has build fields: %+v", docs[2])
	}
}

func TestWorktreeGetUnknownFieldExitCode(t *testing.T) {
	view := worktree.View{Worktree: cli_out.Worktree{Slug: "slug"}}
	err := unknownFieldError(view, "port.web")
	var coded cli_err.Coded
	if !errors.As(err, &coded) || coded.ErrorCode() != cli_out.CodeNotFound || cli_err.ExitCode(err) != 4 {
		t.Fatalf("unknown field error = %v, code %v", err, cli_err.ExitCode(err))
	}
}

func TestWorktreeHeaderShowsMainWorktreePorts(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, err := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	mainID, err := st.EnsureMainWorktree(ctx, repoID, "/tmp/repo", "main_main", "main")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Ports: map[string]config.PortSpec{
		"web": {Range: config.PortRange{Min: 8001, Max: 8100}, Main: 8000},
	}}
	if _, err := ports.New().Allocate(ctx, st, cfg, repoID, mainID); err != nil {
		t.Fatal(err)
	}
	view, err := worktree.ViewOf(ctx, st, mainID)
	if err != nil {
		t.Fatal(err)
	}
	out := renderWorktreeCard(view, "main", ui.ModePlain, time.Now())
	if !strings.Contains(out, "web") || !strings.Contains(out, "http://localhost:8000") {
		t.Fatalf("main worktree card missing its ports:\n%s", out)
	}
}

func TestWorktreeShowServicesBlockAndJSON(t *testing.T) {
	_, wtPath, _ := newShowFixture(t)
	t.Chdir(wtPath)
	rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindServices, Services: []rpc.ServiceStatus{{
		Worktree: wtPath, Slug: "wt_2a24b326", Name: "web", State: "running", Port: 18001,
	}}})
	c := newCapturedOutput(t, ui.ModePlain)
	if err := showWorktree(c.ctx, ""); err != nil {
		t.Fatal(err)
	}
	out := c.stdout.String()
	for _, want := range []string{"services", "web", "running", "http://localhost:18001"} {
		if !strings.Contains(out, want) {
			t.Errorf("show output lacks %q:\n%s", want, out)
		}
	}
	c2 := newCapturedOutput(t, ui.ModeJSON)
	if err := showWorktree(c2.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var obj cli_out.Worktree
	if err := json.Unmarshal(c2.stdout.Bytes(), &obj); err != nil {
		t.Fatal(err)
	}
	if len(obj.Services) != 1 || obj.Services[0].Name != "web" || obj.Services[0].Port == nil || *obj.Services[0].Port != 18001 {
		t.Fatalf("show JSON services = %+v", obj.Services)
	}
}

func TestWorktreeShowServicesUnavailableWhenDaemonDown(t *testing.T) {
	_, wtPath, _ := newShowFixture(t)
	t.Chdir(wtPath)
	c := newCapturedOutput(t, ui.ModePlain)
	if err := showWorktree(c.ctx, ""); err != nil {
		t.Fatal(err)
	}
	out := c.stdout.String()
	if !strings.Contains(out, "services") || !strings.Contains(out, "the daemon is not running") {
		t.Fatalf("show output lacks the unavailable services block:\n%s", out)
	}
	if !strings.Contains(out, wtPath) {
		t.Fatalf("show output lost the rest of the card when services were unavailable:\n%s", out)
	}
}
