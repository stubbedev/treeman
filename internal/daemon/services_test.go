//go:build unix

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/activation"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

func TestDaemonServiceHelperProcess(t *testing.T) {
	if os.Getenv("SERVICE_HELPER") != "1" {
		return
	}
	body := os.Getenv("SERVICE_BODY")
	if body == "" {
		body = "ok"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
	addr := net.JoinHostPort("127.0.0.1", os.Getenv("PORT"))
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

const daemonServiceRun = `exec "$SERVICE_HELPER_BIN" -test.run=^TestDaemonServiceHelperProcess$`

func serviceTestEnv(t *testing.T) map[string]string {
	t.Helper()
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"PATH":               os.Getenv("PATH"),
		"SERVICE_HELPER":     "1",
		"SERVICE_HELPER_BIN": bin,
	}
}

func serviceFreePort(t *testing.T) uint16 {
	t.Helper()
	port, err := activation.FreePort(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func serviceGetBody(t *testing.T, port uint16) string {
	t.Helper()
	body, err := serviceFetchBody(port)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func serviceFetchBody(port uint16) (string, error) {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	dialer := net.Dialer{Timeout: 5 * time.Second}
	c, err := dialer.Dial("tcp", addr)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return "", err
	}
	if _, err := io.WriteString(c, "GET / HTTP/1.0\r\nHost: localhost\r\n\r\n"); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(c)
	if err != nil {
		return "", err
	}
	idx := strings.Index(string(raw), "\r\n\r\n")
	if idx < 0 {
		return "", fmt.Errorf("response lacks header terminator: %q", raw)
	}
	return string(raw[idx+4:]), nil
}

func serviceConfigYAML(port uint16, body, extra string) string {
	return serviceConfigYAMLWithSetup(port, body, "on-create", extra)
}

func serviceConfigYAMLWithSetup(port uint16, body, setup, extra string) string {
	return fmt.Sprintf(`auto_fetch:
  enabled: false
worktrees:
  setup: %s
ports:
  web:
    range: [%d, %d]
services:
  web:
    run: '%s'
    port: web
    idle: 1h
    ready: 10s
    stop: 1s
    env:
      SERVICE_BODY: %q
%s`, setup, port, port, daemonServiceRun, body, extra)
}

func cleanupDaemonServices(t *testing.T, st *State) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := st.CloseServices(ctx); err != nil {
			t.Errorf("close services: %v", err)
		}
	})
}

func serviceStatus(t *testing.T, st *State, wtPath, name string) services.Status {
	t.Helper()
	st.services.mu.Lock()
	set := st.services.sets[wtPath]
	st.services.mu.Unlock()
	if set == nil {
		t.Fatalf("no service set for %s", wtPath)
	}
	for _, status := range set.Snapshot() {
		if status.Name == name {
			return status
		}
	}
	t.Fatalf("service %q is not in the set for %s", name, wtPath)
	return services.Status{}
}

func waitService(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func serviceProcessAlive(pid int) bool {
	return pid > 0 && syscall.Kill(pid, 0) == nil
}

func TestTeardownStopsServicesBeforeDeleteHooks(t *testing.T) {
	requireGitAutofetch(t)
	port := serviceFreePort(t)
	st, repo, wt := newUnregisteredWorktreeWithConfig(t, serviceConfigYAML(port, "hello", ""))
	cleanupDaemonServices(t, st)
	env := serviceTestEnv(t)
	if err := FinalizeWorktree(t.Context(), st, repo, wt, env, false); err != nil {
		t.Fatal(err)
	}
	row, err := st.Store.LookupActiveWorktreeByPath(t.Context(), wt)
	if err != nil {
		t.Fatal(err)
	}
	if row.ID == 0 {
		t.Fatal("finalize did not register the worktree")
	}
	pidPath := filepath.Join(serviceLogDir(row.ID), "web.pid")
	okMarker := filepath.Join(t.TempDir(), "hook-saw-no-pidfile")
	failMarker := filepath.Join(t.TempDir(), "hook-saw-pidfile")
	hooksYAML := fmt.Sprintf(`hooks:
  delete:
    - run: 'if [ -e "%s" ]; then touch "%s"; else touch "%s"; fi'
`, pidPath, failMarker, okMarker)
	writeRepoConfig(t, repo, serviceConfigYAML(port, "hello", hooksYAML))

	if got := serviceGetBody(t, port); got != "hello" {
		t.Fatalf("service body = %q", got)
	}
	stStatus := serviceStatus(t, st, wt, "web")
	if stStatus.State != services.StateRunning || stStatus.PID == 0 {
		t.Fatalf("service status before teardown = %+v", stStatus)
	}
	if _, err := os.Stat(pidPath); err != nil {
		t.Fatalf("pidfile missing before teardown: %v", err)
	}
	if err := TeardownWorktree(t.Context(), st, repo, wt, true, env); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, okMarker)
	if _, err := os.Stat(failMarker); err == nil {
		t.Fatal("the delete hook ran while the service pidfile still existed")
	}
	waitService(t, "the service process to die", func() bool { return !serviceProcessAlive(stStatus.PID) })
	if !portClosed(net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))) {
		t.Fatal("the service's public port is still bound after teardown")
	}
	if _, err := os.Stat(pidPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pidfile must be gone after teardown, stat err = %v", err)
	}
}

func TestConfigReloadReconcilesServices(t *testing.T) {
	requireGitAutofetch(t)
	webPort := serviceFreePort(t)
	apiPort := serviceFreePort(t)
	cfgV1 := fmt.Sprintf(`auto_fetch:
  enabled: false
worktrees:
  setup: on-create
ports:
  web:
    range: [%d, %d]
  api:
    range: [%d, %d]
services:
  web:
    run: '%s'
    port: web
    idle: 1h
    ready: 10s
    stop: 1s
    env:
      SERVICE_BODY: "v1"
`, webPort, webPort, apiPort, apiPort, daemonServiceRun)
	st, repo, wt := newUnregisteredWorktreeWithConfig(t, cfgV1)
	cleanupDaemonServices(t, st)
	env := serviceTestEnv(t)
	if err := FinalizeWorktree(t.Context(), st, repo, wt, env, false); err != nil {
		t.Fatal(err)
	}
	if got := serviceGetBody(t, webPort); got != "v1" {
		t.Fatalf("web body before reload = %q", got)
	}
	before := serviceStatus(t, st, wt, "web")
	cfgV2 := fmt.Sprintf(`auto_fetch:
  enabled: false
worktrees:
  setup: on-create
ports:
  web:
    range: [%d, %d]
  api:
    range: [%d, %d]
services:
  web:
    run: '%s'
    port: web
    idle: 1h
    ready: 10s
    stop: 1s
    env:
      SERVICE_BODY: "v2"
  api:
    run: '%s'
    port: api
    idle: 1h
    ready: 10s
    stop: 1s
    env:
      SERVICE_BODY: "v2"
`, webPort, webPort, apiPort, apiPort, daemonServiceRun, daemonServiceRun)
	writeRepoConfig(t, repo, cfgV2)
	stamp := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(repo, ".treeman.yaml"), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	cr, err := NewConfigReloader(st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cr.fsw.Close() })
	if err := cr.reloadOne(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	waitService(t, "web to restart with the new config", func() bool {
		now := serviceStatus(t, st, wt, "web")
		return now.State == services.StateRunning && now.PID != before.PID
	})
	if got := serviceGetBody(t, webPort); got != "v2" {
		t.Fatalf("web body after reload = %q; want v2", got)
	}
	if got := serviceGetBody(t, apiPort); got != "v2" {
		t.Fatalf("added api service body = %q; want v2", got)
	}
	waitService(t, "the added api service to run", func() bool {
		return serviceStatus(t, st, wt, "api").State == services.StateRunning
	})
}

func TestShutdownStopsEveryService(t *testing.T) {
	requireGitAutofetch(t)
	port := serviceFreePort(t)
	st, repo, wt := newUnregisteredWorktreeWithConfig(t, serviceConfigYAML(port, "bye", ""))
	cleanupDaemonServices(t, st)
	env := serviceTestEnv(t)
	if err := FinalizeWorktree(t.Context(), st, repo, wt, env, false); err != nil {
		t.Fatal(err)
	}
	if got := serviceGetBody(t, port); got != "bye" {
		t.Fatalf("body = %q", got)
	}
	status := serviceStatus(t, st, wt, "web")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := st.CloseServices(ctx); err != nil {
		t.Fatal(err)
	}
	if serviceProcessAlive(status.PID) {
		t.Fatal("shutdown left the service process running")
	}
	if !portClosed(net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))) {
		t.Fatal("shutdown left the public port bound")
	}
	st.services.mu.Lock()
	remaining := len(st.services.sets)
	st.services.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("%d service sets remain after shutdown", remaining)
	}
	events, err := st.Store.QueryEvents(t.Context(), store.EventFilter{
		EventTypes: []string{store.EvtServiceStop},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || !strings.Contains(events[0].PayloadJSON, `"reason":"teardown"`) {
		t.Fatalf("stop events = %+v; want one teardown stop", events)
	}
}

func TestABlockedServicePortRecoversAfterTheSquatterExits(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	st, cleanup := setup(t)
	defer cleanup()
	cleanupDaemonServices(t, st)
	ctx := t.Context()
	root := t.TempDir()
	repoPath := filepath.Join(root, "repo")
	wtPath := filepath.Join(root, "wt")
	if err := os.MkdirAll(wtPath, 0o755); err != nil {
		t.Fatal(err)
	}
	repoID, err := st.Store.EnsureRepo(ctx, repoPath, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, repoID, wtPath, "feat", "feat")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Store.MarkWorktreeSetUp(ctx, wtID); err != nil {
		t.Fatal(err)
	}
	if err := st.Store.SaveInheritedEnv(ctx, wtID, serviceTestEnv(t)); err != nil {
		t.Fatal(err)
	}
	port := serviceFreePort(t)
	if err := st.Store.AllocateWorktreePort(ctx, repoID, wtID, "web", port); err != nil {
		t.Fatal(err)
	}
	squatter, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Ports: map[string]config.PortSpec{"web": {Range: config.PortRange{Min: port, Max: port}}},
		Services: map[string]config.ServiceConfig{
			"web": {
				Run:   daemonServiceRun,
				Port:  "web",
				Idle:  config.IdleSetting{Duration: time.Hour},
				Ready: config.Duration(5 * time.Second),
				Stop:  config.Duration(300 * time.Millisecond),
				Env:   map[string]string{"SERVICE_BODY": "recovered"},
			},
		},
	}
	w := serviceWorktree{
		repoPath: repoPath, wtPath: wtPath, repoID: repoID, wtID: wtID,
		slug: slug.Slug{Value: "feat"}, isMain: false,
	}
	if err := st.services.Ensure(ctx, w, &cfg); err != nil {
		t.Fatal(err)
	}
	status := serviceStatus(t, st, wtPath, "web")
	if status.State != services.StateBlocked || status.Error == "" {
		t.Fatalf("status while the port is taken = %+v; want blocked with an error", status)
	}
	events, err := st.Store.QueryEvents(ctx, store.EventFilter{EventTypes: []string{store.EvtServiceError}})
	if err != nil || len(events) == 0 {
		t.Fatalf("service:error events = %+v, err = %v", events, err)
	}
	_ = squatter.Close()
	if err := st.services.Ensure(ctx, w, &cfg); err != nil {
		t.Fatal(err)
	}
	if got := serviceGetBody(t, port); got != "recovered" {
		t.Fatalf("body after the port became free = %q", got)
	}
	waitService(t, "the recovered service to run", func() bool {
		return serviceStatus(t, st, wtPath, "web").State == services.StateRunning
	})
}

func TestWakeServiceEventMapping(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	repoID, err := st.Store.EnsureRepo(t.Context(), "/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(t.Context(), repoID, "/wt", "feat", "feat")
	if err != nil {
		t.Fatal(err)
	}
	w := serviceWorktree{wtPath: "/wt", repoID: repoID, wtID: wtID}
	onEvent := st.services.onEvent(w)
	onEvent(services.Event{Kind: services.EventStart, Service: "queue", Reason: services.ReasonWake})
	onEvent(services.Event{
		Kind:    services.EventError,
		Service: "queue",
		Reason:  services.ReasonWake,
		Err:     errors.New("setup boom"),
	})
	st.services.reportWake(w, "queue", errors.New("notify-keyspace-events refused"))
	st.Store.FlushEvents(t.Context())
	starts, err := st.Store.QueryEvents(t.Context(), store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtServiceStart},
	})
	if err != nil || len(starts) != 1 {
		t.Fatalf("service:start events = %+v, err = %v", starts, err)
	}
	if !strings.Contains(starts[0].PayloadJSON, `"reason":"wake"`) {
		t.Fatalf("service:start payload = %s; want reason wake", starts[0].PayloadJSON)
	}
	wakeErrs, err := st.Store.QueryEvents(t.Context(), store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtServiceWakeError},
	})
	if err != nil || len(wakeErrs) != 1 || !strings.Contains(wakeErrs[0].Message, "setup boom") {
		t.Fatalf("service:wake:error events = %+v, err = %v", wakeErrs, err)
	}
	errs, err := st.Store.QueryEvents(t.Context(), store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtServiceError},
	})
	if err != nil || len(errs) != 1 || !strings.Contains(errs[0].Message, "notify-keyspace-events refused") {
		t.Fatalf("service:error events = %+v, err = %v", errs, err)
	}
}
