package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/rpc_test"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func serviceStatusList(at time.Time) []cli_out.ServiceStatus {
	port := int64(8001)
	internal := int64(45001)
	pid := int64(1234)
	with := "web"
	logPath := "/state/web.log"
	return []cli_out.ServiceStatus{
		{
			Worktree: "/src/app/.worktrees/feat_a", Slug: "feat_a", Name: "web", State: "running",
			Port: &port, InternalPort: &internal, PID: &pid, Conns: 2,
			StartedAt: cli_out.UnixMilli(at.Add(-3*time.Hour - 5*time.Minute).UnixMilli()),
			LogPath:   &logPath,
		},
		{
			Worktree: "/src/app/.worktrees/feat_a", Slug: "feat_a", Name: "queue", State: "stopped",
			With: &with,
		},
	}
}

func TestRenderServiceTableGolden(t *testing.T) {
	_ = ui.SetColorMode("never")
	defer func() { _ = ui.SetColorMode("auto") }()
	t.Setenv("COLUMNS", "200")
	now := time.Now()
	rows := serviceStatusList(now)
	cases := []struct {
		name string
		mode ui.Mode
		all  bool
		want string
	}{
		{
			name: "human",
			mode: ui.ModeHuman,
			want: "" +
				"SERVICE  STATE    PORT  PID   CONNS  SINCE\n" +
				"───────  ───────  ────  ────  ─────  ─────\n" +
				"web      running  8001  1234  2      3h\n" +
				"queue    stopped  —     —     0      —\n",
		},
		{
			name: "plain",
			mode: ui.ModePlain,
			want: "" +
				"web\trunning\t8001\t1234\t2\t3h\n" +
				"queue\tstopped\t—\t—\t0\t—\n",
		},
		{
			name: "all human",
			mode: ui.ModeHuman,
			all:  true,
			want: "" +
				"WORKTREE                    SERVICE  STATE    PORT  PID   CONNS  SINCE\n" +
				"──────────────────────────  ───────  ───────  ────  ────  ─────  ─────\n" +
				"/src/app/.worktrees/feat_a  web      running  8001  1234  2      3h\n" +
				"/src/app/.worktrees/feat_a  queue    stopped  —     —     0      —\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCapturedOutput(t, tc.mode)
			renderServiceTable(c.out, rows, tc.all)
			got := c.stdout.String()
			want := tc.want
			if tc.mode == ui.ModeHuman {
				got, want = trimLineEnds(got), trimLineEnds(want)
			}
			if got != want {
				t.Errorf("table mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
			}
		})
	}
}

func TestServiceListJSONGolden(t *testing.T) {
	rows := rpc.ServiceStatusesJSON([]rpc.ServiceStatus{{
		Worktree: "/src/app/.worktrees/feat_a", Slug: "feat_a", Name: "web", State: "running",
		Port: 8001, InternalPort: 45001, PID: 1234, Conns: 2,
		StartedAtMs: 1700000000000, IdleAtMs: 1700000600000,
		LogPath: "/state/web.log",
	}})
	b, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"worktree":"/src/app/.worktrees/feat_a","slug":"feat_a","name":"web","state":"running","port":8001,"internal_port":45001,"pid":1234,"conns":2,"started_at":"2023-11-14T22:13:20.000Z","idle_at":"2023-11-14T22:23:20.000Z","with":null,"error":null,"log_path":"/state/web.log"}]`
	if string(b) != want {
		t.Errorf("JSON mismatch:\n got %s\nwant %s", b, want)
	}
}

func newServiceCLIFixture(t *testing.T) (wtPath string, wtID int64) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "treeman.db")
	t.Setenv("TREEMAN_DB_PATH", dbPath)
	repo := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(`ports:
  web: [8001, 8099]
services:
  web:
    run: server
    port: web
  queue:
    run: worker
    with: web
`), 0o600); err != nil {
		t.Fatal(err)
	}
	wtPath = filepath.Join(repo, ".worktrees", "feat_a")
	if err := os.MkdirAll(wtPath, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err = st.EnsureWorktree(ctx, repoID, wtPath, "feat_a", "feature/a")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(wtPath)
	return wtPath, wtID
}

func TestServiceListCommandUsesDaemonAndResolvesWorktree(t *testing.T) {
	wtPath, _ := newServiceCLIFixture(t)
	status := rpc.ServiceStatus{
		Worktree: wtPath, Slug: "feat_a", Name: "web", State: "running",
		Port: 8001, InternalPort: 45001, PID: 1234, StartedAtMs: time.Now().Add(-time.Hour).UnixMilli(),
	}
	daemon := rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindServices, Services: []rpc.ServiceStatus{status}})
	c := newCapturedOutput(t, ui.ModeJSON)
	if err := ServiceCmd().Run(c.ctx, []string{"service", "ls"}); err != nil {
		t.Fatal(err)
	}
	reqs := daemon.Requests()
	if len(reqs) != 1 || reqs[0].Method != rpc.MethodServiceList || reqs[0].ServiceList == nil ||
		reqs[0].ServiceList.WorktreePath != wtPath {
		t.Fatalf("requests = %+v; want one service_list for %s", reqs, wtPath)
	}
	var got []cli_out.ServiceStatus
	if err := json.Unmarshal(c.stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode output: %v\n%s", err, c.stdout.String())
	}
	if len(got) != 1 || got[0].Name != "web" || got[0].Port == nil || *got[0].Port != 8001 {
		t.Fatalf("output = %+v", got)
	}
}

func TestServiceListUnreachableDaemonIsAnError(t *testing.T) {
	newServiceCLIFixture(t)
	t.Setenv("TREEMAN_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))
	c := newCapturedOutput(t, ui.ModePlain)
	err := ServiceCmd().Run(c.ctx, []string{"service", "ls"})
	if err == nil || !strings.Contains(err.Error(), "the daemon is not running; start it with `treeman daemon start`") {
		t.Fatalf("error = %v", err)
	}
	if cli_err.ExitCode(err) != cli_err.KindDaemonUnavailable.ExitCode() {
		t.Errorf("exit code = %d, want %d", cli_err.ExitCode(err), cli_err.KindDaemonUnavailable.ExitCode())
	}
}

func TestServiceUpTargetsNamesAndWorktree(t *testing.T) {
	wtPath, _ := newServiceCLIFixture(t)
	daemon := rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindServices, Services: []rpc.ServiceStatus{}})
	c := newCapturedOutput(t, ui.ModePlain)
	if err := ServiceCmd().Run(c.ctx, []string{"service", "up", "web"}); err != nil {
		t.Fatal(err)
	}
	reqs := daemon.Requests()
	if len(reqs) != 1 || reqs[0].Method != rpc.MethodServiceUp || reqs[0].ServiceUp == nil {
		t.Fatalf("requests = %+v; want one service_up", reqs)
	}
	if reqs[0].ServiceUp.WorktreePath != wtPath || len(reqs[0].ServiceUp.Names) != 1 || reqs[0].ServiceUp.Names[0] != "web" {
		t.Fatalf("service_up args = %+v", reqs[0].ServiceUp)
	}
}

func TestServiceLogsReadsTheFileWithoutADaemon(t *testing.T) {
	_, wtID := newServiceCLIFixture(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TREEMAN_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))
	logPath := services.LogPath(wtID, "web")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := newCapturedOutput(t, ui.ModePlain)
	if err := ServiceCmd().Run(c.ctx, []string{"service", "logs", "-n", "2", "web"}); err != nil {
		t.Fatal(err)
	}
	if got := c.stdout.String(); got != "two\nthree\n" {
		t.Fatalf("logs output = %q, want last two lines", got)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitOutputContains(t *testing.T, b *syncBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(b.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q in %q", want, b.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFollowServiceLogContinuesAcrossRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "web.log")
	if err := os.WriteFile(path, []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out syncBuffer
	done := make(chan error, 1)
	go func() { done <- followServiceLog(ctx, &out, path, 2) }()
	waitOutputContains(t, &out, "one\ntwo\n")

	appendFile(t, path, "three\n")
	waitOutputContains(t, &out, "three\n")

	rotated := path + ".1"
	if err := os.Rename(path, rotated); err != nil {
		t.Fatal(err)
	}
	appendFile(t, rotated, "four\n")
	waitOutputContains(t, &out, "four\n")
	if err := os.WriteFile(path, []byte("five\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitOutputContains(t, &out, "five\n")
	appendFile(t, path, "six\n")
	waitOutputContains(t, &out, "six\n")

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("follow: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow did not stop after cancel")
	}
	got := out.String()
	for _, want := range []string{"one\n", "two\n", "three\n", "four\n", "five\n", "six\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
}

func appendFile(t *testing.T, path, body string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStatusServicesTokenOffMakesNoRPC(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "treeman.db")
	t.Setenv("TREEMAN_DB_PATH", dbPath)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtPath := filepath.Join("/tmp/repo", ".worktrees", "feat")
	if _, err := st.EnsureWorktree(ctx, repoID, wtPath, "feat", "feature"); err != nil {
		t.Fatal(err)
	}
	daemon := rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindServices, Services: []rpc.ServiceStatus{{
		Worktree: wtPath, Slug: "feat", Name: "web", State: string(services.StateRunning),
	}}})
	c := newCapturedOutput(t, ui.ModePlain)
	if err := StatusCmd().Run(c.ctx, []string{"status", "--format", "icon"}); err != nil {
		t.Fatal(err)
	}
	if reqs := daemon.Requests(); len(reqs) != 0 {
		t.Fatalf("status with an unused {services} token made %d RPC(s): %+v", len(reqs), reqs)
	}
	c2 := newCapturedOutput(t, ui.ModePlain)
	if err := StatusCmd().Run(c2.ctx, []string{"status", "--format", "waybar"}); err != nil {
		t.Fatal(err)
	}
	if reqs := daemon.Requests(); len(reqs) != 0 {
		t.Fatalf("waybar without {services} made %d RPC(s): %+v", len(reqs), reqs)
	}
}

func TestStatusServicesTokenUsesOneRPCAndRendersCount(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "treeman.db")
	t.Setenv("TREEMAN_DB_PATH", dbPath)
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("TREEMAN_CONFIG", "")
	if err := os.MkdirAll(filepath.Join(cfgDir, "treeman"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(cfgDir, "treeman", "config.yaml"),
		[]byte("status:\n  formats:\n    svc: \"running {services}\"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtPath := filepath.Join("/tmp/repo", ".worktrees", "feat")
	if _, err := st.EnsureWorktree(ctx, repoID, wtPath, "feat", "feature"); err != nil {
		t.Fatal(err)
	}
	daemon := rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindServices, Services: []rpc.ServiceStatus{
		{Worktree: wtPath, Slug: "feat", Name: "web", State: string(services.StateRunning)},
		{Worktree: wtPath, Slug: "feat", Name: "queue", State: string(services.StateStopped)},
	}})
	c := newCapturedOutput(t, ui.ModePlain)
	if err := StatusCmd().Run(c.ctx, []string{"status", "--format", "svc"}); err != nil {
		t.Fatal(err)
	}
	if reqs := daemon.Requests(); len(reqs) != 1 || reqs[0].Method != rpc.MethodServiceList {
		t.Fatalf("requests = %+v; want one service_list", reqs)
	}
	if got := strings.TrimSpace(c.stdout.String()); got != "running 1" {
		t.Fatalf("status output = %q, want running 1", got)
	}
}

func TestStatusServicesTokensInHover(t *testing.T) {
	d := statusData{
		Services: 2,
		Repos: []statusRepo{{
			Repo: "repo", Total: 1,
			Worktrees: []statusWt{{Slug: "feat", State: "ready", Bucket: store.BucketStable, Services: 2}},
		}},
	}
	cfg := config.StatusConfig{}
	if got := statusTokens(d, cfg)["services"]; got != "2" {
		t.Errorf("statusTokens[services] = %q, want 2", got)
	}
	if got := wtTokens(d.Repos[0].Worktrees[0], cfg)["services"]; got != "2" {
		t.Errorf("wtTokens[services] = %q, want 2", got)
	}
	if got := repoTokens(d.Repos[0])["services"]; got != "2" {
		t.Errorf("repoTokens[services] = %q, want 2", got)
	}
}

func TestStatusNeedsServicesOnlyWhenTemplateUsesToken(t *testing.T) {
	cfg := config.StatusConfig{Formats: map[string]string{"svc": "{services}", "plain": "{total}"}}
	for _, tc := range []struct {
		format string
		want   bool
	}{
		{"icon", false},
		{"svc", true},
		{"plain", false},
		{"table", false},
	} {
		if got := statusNeedsServices(tc.format, cfg); got != tc.want {
			t.Errorf("statusNeedsServices(%q) = %v, want %v", tc.format, got, tc.want)
		}
	}
	cfg.Header = "{services}"
	if !statusNeedsServices("hover", cfg) || !statusNeedsServices("waybar", cfg) {
		t.Error("hover/waybar header using {services} must fetch services")
	}
}
