//go:build unix

package daemon

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/activation"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func fakeServiceSet(t *testing.T, wtPath string, wtID int64) (*services.Set, uint16) {
	t.Helper()
	port, err := activation.FreePort(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	env := serviceTestEnv(t)
	envList := make([]string, 0, len(env))
	for k, v := range env {
		envList = append(envList, k+"="+v)
	}
	set, err := services.NewSet(services.SetSpec{
		WorktreeRoot: wtPath,
		WorktreeID:   wtID,
		Slug:         "feat",
		Services: map[string]config.ServiceConfig{
			"web": {
				Run:   daemonServiceRun,
				Port:  "web",
				Idle:  config.IdleSetting{Duration: time.Hour},
				Ready: config.Duration(5 * time.Second),
				Stop:  config.Duration(time.Second),
				Env:   map[string]string{"SERVICE_BODY": "ok"},
			},
			"queue": {
				Run:   daemonServiceRun,
				With:  "web",
				Idle:  config.IdleSetting{Duration: time.Hour},
				Ready: config.Duration(5 * time.Second),
				Stop:  config.Duration(time.Second),
			},
		},
		PublicPorts: map[string]uint16{"web": port},
		EnvFunc: func(context.Context, string) ([]string, error) {
			return envList, nil
		},
		LogDir: t.TempDir(),
		Labels: services.Labels{Activator: "test:activator", Exit: "test:exit", Follower: "test:follower"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return set, port
}

func dispatchService(t *testing.T, st *State, req rpc.Request) rpc.Response {
	t.Helper()
	return Dispatch(context.Background(), st, make(chan struct{}, 1), req)
}

func newFakeServiceState(t *testing.T) (*State, string, uint16) {
	t.Helper()
	st, cleanup := setup(t)
	t.Cleanup(cleanup)
	cleanupDaemonServices(t, st)
	wtPath := filepath.Join(t.TempDir(), "wt")
	if err := os.MkdirAll(wtPath, 0o755); err != nil {
		t.Fatal(err)
	}
	set, port := fakeServiceSet(t, wtPath, 42)
	st.services.mu.Lock()
	st.services.sets[wtPath] = set
	st.services.mu.Unlock()
	return st, wtPath, port
}

func TestDispatchServiceList(t *testing.T) {
	st, wtPath, port := newFakeServiceState(t)
	resp := dispatchService(t, st, rpc.Request{
		Method:      rpc.MethodServiceList,
		ServiceList: &rpc.ServiceListArgs{WorktreePath: wtPath},
	})
	if resp.Kind != rpc.KindServices || len(resp.Services) != 2 {
		t.Fatalf("service_list = kind %q services %+v (message %q)", resp.Kind, resp.Services, resp.Message)
	}
	if resp.Services[0].Name != "queue" || resp.Services[1].Name != "web" {
		t.Fatalf("service_list order = %+v; want queue then web", resp.Services)
	}
	web := resp.Services[1]
	if web.Worktree != wtPath || web.Slug != "feat" || web.State != string(services.StateStopped) ||
		web.Port != port || web.LogPath == "" {
		t.Fatalf("web status = %+v", web)
	}
	if resp.Services[0].With != "web" {
		t.Fatalf("queue with = %q, want web", resp.Services[0].With)
	}
	all := dispatchService(t, st, rpc.Request{Method: rpc.MethodServiceList})
	if all.Kind != rpc.KindServices || len(all.Services) != 2 {
		t.Fatalf("service_list --all = kind %q services %+v", all.Kind, all.Services)
	}
}

func TestDispatchServiceUpRestartDown(t *testing.T) {
	st, wtPath, port := newFakeServiceState(t)
	upResp := dispatchService(t, st, rpc.Request{
		Method:    rpc.MethodServiceUp,
		ServiceUp: &rpc.ServiceArgs{WorktreePath: wtPath, Names: []string{"web"}},
	})
	if upResp.Kind != rpc.KindServices {
		t.Fatalf("service_up = kind %q message %q", upResp.Kind, upResp.Message)
	}
	web := findService(t, upResp.Services, "web")
	if web.State != string(services.StateRunning) || web.PID == 0 || web.InternalPort == 0 || web.StartedAtMs == 0 {
		t.Fatalf("web after up = %+v", web)
	}
	if web.Conns != 0 {
		t.Fatalf("web conns = %d, want 0 without connections", web.Conns)
	}
	waitService(t, "daemon_state to report web and its queue follower", func() bool {
		stateResp := dispatchService(t, st, rpc.Request{Method: rpc.MethodDaemonState})
		return stateResp.State != nil && stateResp.State.Services[wtPath] == 2
	})

	firstPID := web.PID
	restartResp := dispatchService(t, st, rpc.Request{
		Method:         rpc.MethodServiceRestart,
		ServiceRestart: &rpc.ServiceArgs{WorktreePath: wtPath, Names: []string{"web"}},
	})
	if restartResp.Kind != rpc.KindServices {
		t.Fatalf("service_restart = kind %q message %q", restartResp.Kind, restartResp.Message)
	}
	web = findService(t, restartResp.Services, "web")
	if web.State != string(services.StateRunning) || web.PID == 0 || web.PID == firstPID {
		t.Fatalf("web after restart = %+v; want a new PID", web)
	}
	runningPID := web.PID
	downResp := dispatchService(t, st, rpc.Request{
		Method:      rpc.MethodServiceDown,
		ServiceDown: &rpc.ServiceArgs{WorktreePath: wtPath, Names: []string{"web"}},
	})
	if downResp.Kind != rpc.KindServices {
		t.Fatalf("service_down = kind %q message %q", downResp.Kind, downResp.Message)
	}
	web = findService(t, downResp.Services, "web")
	if web.State != string(services.StateStopped) || web.PID != 0 {
		t.Fatalf("web after down = %+v", web)
	}
	waitService(t, "the stopped service process to exit", func() bool { return !serviceProcessAlive(runningPID) })
	if portClosed(net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))) {
		t.Fatal("the public port stopped listening; the next connection could not start the service")
	}
}

func findService(t *testing.T, statuses []rpc.ServiceStatus, name string) rpc.ServiceStatus {
	t.Helper()
	for _, s := range statuses {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("service %q not in %+v", name, statuses)
	return rpc.ServiceStatus{}
}

func TestDispatchServiceListUnknownWorktreeAndBadArgs(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	missing := filepath.Join(t.TempDir(), "missing")
	resp := dispatchService(t, st, rpc.Request{Method: rpc.MethodServiceList, ServiceList: &rpc.ServiceListArgs{WorktreePath: missing}})
	if resp.Kind != rpc.KindError || resp.Message == "" {
		t.Fatalf("service_list missing worktree = kind %q message %q", resp.Kind, resp.Message)
	}
	resp = dispatchService(t, st, rpc.Request{Method: rpc.MethodServiceUp, ServiceUp: &rpc.ServiceArgs{}})
	if resp.Kind != rpc.KindError || resp.Message == "" {
		t.Fatalf("service_up without worktree = kind %q message %q", resp.Kind, resp.Message)
	}
	resp = dispatchService(t, st, rpc.Request{Method: rpc.MethodServiceUp})
	if resp.Kind != rpc.KindError || resp.Message == "" {
		t.Fatalf("service_up without args = kind %q message %q", resp.Kind, resp.Message)
	}
}
