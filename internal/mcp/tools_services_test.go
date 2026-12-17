package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/fs_path"
	"github.com/stubbedev/treeman/internal/rpc_test"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func newServiceMCPFixture(t *testing.T) (repo, wtPath string, wtID int64) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "treeman.db")
	t.Setenv("TREEMAN_DB_PATH", dbPath)
	repo = fs_path.Canonical(t.TempDir())
	wtPath = filepath.Join(repo, ".worktrees", "feat")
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
	wtID, err = st.EnsureWorktree(ctx, repoID, wtPath, "feat", "feature")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(wtPath)
	return repo, wtPath, wtID
}

func TestServiceListToolRelaysToDaemon(t *testing.T) {
	_, wtPath, wtID := newServiceMCPFixture(t)
	logPath := filepath.Join(t.TempDir(), "web.log")
	if err := os.WriteFile(logPath, []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status := rpc.ServiceStatus{
		Worktree: wtPath, Slug: "feat", Name: "web", State: "running",
		Port: 8001, PID: 42, StartedAtMs: time.Now().UnixMilli(), LogPath: logPath,
	}
	_ = wtID
	daemon := rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindServices, Services: []rpc.ServiceStatus{status}})
	_, out, err := serviceListTool(context.Background(), nil, serviceListIn{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Services) != 1 || out.Services[0].Name != "web" || out.Services[0].State != "running" {
		t.Fatalf("service_list output = %+v", out)
	}
	reqs := daemon.Requests()
	if len(reqs) != 1 || reqs[0].Method != rpc.MethodServiceList {
		t.Fatalf("requests = %+v", reqs)
	}

	daemon2 := rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindServices, Services: []rpc.ServiceStatus{status}})
	_, logs, err := serviceLogsTool(context.Background(), nil, serviceLogsIn{Service: "web", Lines: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs.Lines) != 2 || logs.Lines[0] != "b" || logs.Lines[1] != "c" {
		t.Fatalf("service_logs lines = %+v", logs.Lines)
	}
	if reqs := daemon2.Requests(); len(reqs) != 1 || reqs[0].Method != rpc.MethodServiceList || reqs[0].ServiceList.WorktreePath != wtPath {
		t.Fatalf("service_logs requests = %+v", reqs)
	}

	daemon3 := rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindServices, Services: []rpc.ServiceStatus{status}})
	_, up, err := serviceUpTool(context.Background(), nil, serviceActionIn{Names: []string{"web"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(up.Services) != 1 {
		t.Fatalf("service_up output = %+v", up)
	}
	if reqs := daemon3.Requests(); len(reqs) != 1 || reqs[0].Method != rpc.MethodServiceUp || reqs[0].ServiceUp.WorktreePath != wtPath {
		t.Fatalf("service_up requests = %+v", reqs)
	}
}
