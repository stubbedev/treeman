//go:build unix

package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/activation"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/proc_group"
)

func TestServiceHelperProcess(t *testing.T) {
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

type eventLog struct {
	mu     sync.Mutex
	events []Event
}

func (l *eventLog) add(ev Event) {
	l.mu.Lock()
	l.events = append(l.events, ev)
	l.mu.Unlock()
}

func (l *eventLog) all() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func (l *eventLog) has(pred func(Event) bool) bool {
	return slices.ContainsFunc(l.all(), pred)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitEvent(t *testing.T, log *eventLog, what string, pred func(Event) bool) Event {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for {
		for _, ev := range log.all() {
			if pred(ev) {
				return ev
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; events=%+v", what, log.all())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testService(run, port, with string, idle time.Duration) config.ServiceConfig {
	return config.ServiceConfig{
		Run:   run,
		Port:  port,
		With:  with,
		Idle:  config.IdleSetting{Duration: idle},
		Ready: config.Duration(5 * time.Second),
		Stop:  config.Duration(300 * time.Millisecond),
	}
}

func helperRun() string {
	return `exec "$SERVICE_HELPER_BIN" -test.run=^TestServiceHelperProcess$`
}

func helperEnv(body string) func(context.Context, string) ([]string, error) {
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		bin = os.Args[0]
	}
	return func(context.Context, string) ([]string, error) {
		env := map[string]string{
			"PATH":               os.Getenv("PATH"),
			"SERVICE_HELPER":     "1",
			"SERVICE_HELPER_BIN": bin,
			"SERVICE_BODY":       body,
		}
		out := make([]string, 0, len(env))
		for _, k := range sortedKeys(env) {
			out = append(out, k+"="+env[k])
		}
		return out, nil
	}
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func freePort(t *testing.T) uint16 {
	t.Helper()
	port, err := activation.FreePort(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func newTestSet(t *testing.T, spec SetSpec, logs *eventLog) *Set {
	t.Helper()
	if logs != nil {
		spec.OnEvent = logs.add
	}
	set, err := NewSet(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := set.Close(ctx); err != nil {
			t.Errorf("close set: %v", err)
		}
	})
	return set
}

func holdOpen(t *testing.T, addr string) net.Conn {
	t.Helper()
	dialer := net.Dialer{Timeout: 5 * time.Second}
	c, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func getBody(t *testing.T, addr string) string {
	t.Helper()
	dialer := net.Dialer{Timeout: 5 * time.Second}
	c, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, "GET / HTTP/1.0\r\nHost: localhost\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	idx := strings.Index(string(raw), "\r\n\r\n")
	if idx < 0 {
		t.Fatalf("response lacks a header terminator: %q", raw)
	}
	return string(raw[idx+4:])
}

func statusOf(set *Set, name string) (Status, bool) {
	for _, st := range set.Snapshot() {
		if st.Name == name {
			return st, true
		}
	}
	return Status{}, false
}

func portClosed(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err != nil {
		return true
	}
	_ = c.Close()
	return false
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func TestStartOnConnectReadyAndIdleStop(t *testing.T) {
	const body = "hello-web"
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	port := freePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	logs := &eventLog{}
	cfg := testService(helperRun(), "web", "", 120*time.Millisecond)
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": cfg},
		PublicPorts:  map[string]uint16{"web": port},
		EnvFunc:      helperEnv(body),
		LogDir:       logDir,
	}, logs)
	if got := getBody(t, addr); got != body {
		t.Fatalf("body = %q; want %q", got, body)
	}
	holdWebUp := holdOpen(t, addr)
	st, ok := statusOf(set, "web")
	if !ok || st.State != StateRunning || st.PID <= 0 {
		t.Fatalf("status = %+v, ok=%v; want running with a pid", st, ok)
	}
	pid := st.PID
	if _, err := os.Stat(filepath.Join(logDir, "web.pid")); err != nil {
		t.Fatalf("pidfile missing while running: %v", err)
	}
	_ = holdWebUp.Close()
	waitEvent(t, logs, "service:stop idle", func(ev Event) bool {
		return ev.Kind == EventStop && ev.Service == "web" && ev.Reason == ReasonIdle
	})
	waitFor(t, "the idle process to exit", func() bool { return !processAlive(pid) })
	waitFor(t, "the service to read stopped", func() bool {
		st, ok := statusOf(set, "web")
		return ok && st.State == StateStopped
	})
	if _, err := os.Stat(filepath.Join(logDir, "web.pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pidfile must be gone after stop, stat err = %v", err)
	}
	if !logs.has(func(ev Event) bool { return ev.Kind == EventStart && ev.Service == "web" }) {
		t.Fatal("no service:start event was emitted")
	}
	ready := waitEvent(t, logs, "service:ready", func(ev Event) bool {
		return ev.Kind == EventReady && ev.Service == "web"
	})
	if ready.Duration <= 0 {
		t.Fatalf("ready duration = %s; want positive", ready.Duration)
	}
}

func TestTheFirstConnectionWaitsForReadiness(t *testing.T) {
	root := t.TempDir()
	port := freePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	logs := &eventLog{}
	run := `sleep 0.25; ` + helperRun()
	cfg := testService(run, "web", "", time.Minute)
	newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": cfg},
		PublicPorts:  map[string]uint16{"web": port},
		EnvFunc:      helperEnv("slow"),
		LogDir:       filepath.Join(root, "logs"),
	}, logs)
	started := time.Now()
	if got := getBody(t, addr); got != "slow" {
		t.Fatalf("body = %q; want slow", got)
	}
	if elapsed := time.Since(started); elapsed < 200*time.Millisecond {
		t.Fatalf("the first connection returned after %s, before the backend slept 250ms", elapsed)
	}
}

func TestFollowersStartAndStopWithTheAnchor(t *testing.T) {
	root := t.TempDir()
	webPort := freePort(t)
	apiPort := freePort(t)
	logs := &eventLog{}
	web := testService(helperRun(), "web", "", 80*time.Millisecond)
	api := testService(helperRun(), "api", "web", time.Minute)
	queue := testService("sleep 300", "", "web", time.Minute)
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web, "api": api, "queue": queue},
		PublicPorts:  map[string]uint16{"web": webPort, "api": apiPort},
		EnvFunc:      helperEnv("body"),
		LogDir:       filepath.Join(root, "logs"),
	}, logs)
	webAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(webPort)))
	if got := getBody(t, webAddr); got != "body" {
		t.Fatalf("web body = %q", got)
	}
	holdWebUp := holdOpen(t, webAddr)
	waitFor(t, "the portless follower to run", func() bool {
		st, ok := statusOf(set, "queue")
		return ok && st.State == StateRunning && processAlive(st.PID)
	})
	waitFor(t, "the ported follower to run", func() bool {
		st, ok := statusOf(set, "api")
		return ok && st.State == StateRunning && processAlive(st.PID)
	})
	queuePID, _ := statusOf(set, "queue")
	apiPID, _ := statusOf(set, "api")
	if apiPID.PID == 0 || queuePID.PID == 0 {
		t.Fatal("followers have no pid")
	}
	_ = holdWebUp.Close()
	waitEvent(t, logs, "web idle stop", func(ev Event) bool {
		return ev.Kind == EventStop && ev.Service == "web" && ev.Reason == ReasonIdle
	})
	waitFor(t, "both followers to stop", func() bool {
		q, qok := statusOf(set, "queue")
		a, aok := statusOf(set, "api")
		return qok && aok && q.State == StateStopped && a.State == StateStopped &&
			!processAlive(queuePID.PID) && !processAlive(apiPID.PID)
	})
	for _, name := range []string{"queue", "api"} {
		waitEvent(t, logs, name+" anchor stop", func(ev Event) bool {
			return ev.Kind == EventStop && ev.Service == name && ev.Reason == ReasonAnchor
		})
	}
}

func TestAFollowerThatExitsBeforeItsLaunchIsMarkedIsNotReportedRunning(t *testing.T) {
	root := t.TempDir()
	logs := &eventLog{}
	web := testService(helperRun(), "web", "", time.Hour)
	web.Idle = config.IdleSetting{Never: true}
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web, "crasher": testService("exit 3", "", "web", time.Minute)},
		PublicPorts:  map[string]uint16{"web": freePort(t)},
		EnvFunc:      helperEnv("body"),
		LogDir:       filepath.Join(root, "logs"),
	}, logs)
	set.mu.RLock()
	crasher := set.defs["crasher"]
	set.mu.RUnlock()
	if err := set.launchProcess(t.Context(), crasher, 0, false, ""); err != nil {
		t.Fatal(err)
	}
	crasher.mu.Lock()
	exited := crasher.exitDone
	crasher.mu.Unlock()
	<-exited
	set.markLaunched(crasher)
	if st, _ := statusOf(set, "crasher"); st.State == StateRunning {
		t.Fatalf("crasher status = %+v after its process exited; a dead process must not read running", st)
	}
	if logs.has(func(ev Event) bool { return ev.Kind == EventReady && ev.Service == "crasher" }) {
		t.Fatalf("a ready event was emitted for a process that already exited; events=%+v", logs.all())
	}
}

func TestFollowerRestartsWithBackoffAndGivesUp(t *testing.T) {
	root := t.TempDir()
	webPort := freePort(t)
	logs := &eventLog{}
	web := testService(helperRun(), "web", "", time.Hour)
	web.Idle = config.IdleSetting{Never: true}
	crasher := testService("exit 3", "", "web", time.Minute)
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web, "crasher": crasher},
		PublicPorts:  map[string]uint16{"web": webPort},
		EnvFunc:      helperEnv("body"),
		LogDir:       filepath.Join(root, "logs"),
	}, logs)
	_ = getBody(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(int(webPort))))
	firstExit := waitEvent(t, logs, "the first crasher exit", func(ev Event) bool {
		return ev.Kind == EventExit && ev.Service == "crasher"
	})
	if !firstExit.Unexpected || firstExit.ExitCode != 3 {
		t.Fatalf("first exit event = %+v; want unexpected exit code 3", firstExit)
	}
	firstAt := time.Now()
	second := waitEvent(t, logs, "the second crasher exit", func(ev Event) bool {
		return ev.Kind == EventExit && ev.Service == "crasher"
	})
	if second.Kind != EventExit {
		t.Fatal("unreachable")
	}
	waitFor(t, "a restart after the first backoff", func() bool {
		st, ok := statusOf(set, "crasher")
		return ok && st.Restarts >= 1
	})
	elapsed := time.Since(firstAt)
	if elapsed < 800*time.Millisecond {
		t.Fatalf("the first restart came after %s; want about 1s", elapsed)
	}
	waitEvent(t, logs, "the give-up error", func(ev Event) bool {
		return ev.Kind == EventError && ev.Service == "crasher"
	})
	exits := 0
	for _, ev := range logs.all() {
		if ev.Kind == EventExit && ev.Service == "crasher" {
			exits++
		}
	}
	if exits != maxFailures {
		t.Fatalf("crasher exited %d times; want %d before giving up", exits, maxFailures)
	}
	st, ok := statusOf(set, "crasher")
	if !ok || st.State != StateStopped || st.Restarts != maxFailures-1 {
		t.Fatalf("crasher status after give-up = %+v, ok=%v", st, ok)
	}
	time.Sleep(1200 * time.Millisecond)
	after := 0
	for _, ev := range logs.all() {
		if ev.Kind == EventExit && ev.Service == "crasher" {
			after++
		}
	}
	if after != exits {
		t.Fatalf("crasher kept restarting after giving up: exits %d -> %d", exits, after)
	}
}

func TestReconcileAddsRemovesAndRestartsChangedServices(t *testing.T) {
	root := t.TempDir()
	webPort := freePort(t)
	apiPort := freePort(t)
	apiPort2 := freePort(t)
	logDir := filepath.Join(root, "logs")
	logs := &eventLog{}
	body := "one"
	envFunc := func(context.Context, string) ([]string, error) {
		return helperEnv(body)(context.Background(), "")
	}
	web := testService(helperRun(), "web", "", time.Hour)
	web.Idle = config.IdleSetting{Never: true}
	web.Env = map[string]string{"SERVICE_BODY": "one"}
	spec := SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web},
		PublicPorts:  map[string]uint16{"web": webPort},
		EnvFunc:      envFunc,
		LogDir:       logDir,
		OnEvent:      logs.add,
	}
	set := newTestSet(t, spec, nil)
	webAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(webPort)))
	if got := getBody(t, webAddr); got != "one" {
		t.Fatalf("web body = %q; want one", got)
	}
	first, _ := statusOf(set, "web")
	if err := set.Reconcile(spec); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if st, _ := statusOf(set, "web"); st.PID != first.PID || st.State != StateRunning {
		t.Fatalf("an unchanged reconcile restarted web: before=%+v after=%+v", first, st)
	}

	body = "two"
	web.Env = map[string]string{"SERVICE_BODY": "two"}
	api := testService(helperRun(), "api", "", time.Hour)
	api.Idle = config.IdleSetting{Never: true}
	spec.Services = map[string]config.ServiceConfig{"web": web, "api": api}
	spec.PublicPorts = map[string]uint16{"web": webPort, "api": apiPort}
	if err := set.Reconcile(spec); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "web to restart with its changed env", func() bool {
		st, ok := statusOf(set, "web")
		return ok && st.State == StateRunning && st.PID != first.PID
	})
	if got := getBody(t, webAddr); got != "two" {
		t.Fatalf("web body after env change = %q; want two", got)
	}
	apiAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(apiPort)))
	if got := getBody(t, apiAddr); got != "two" {
		t.Fatalf("new api body = %q; want two", got)
	}
	waitFor(t, "api to run", func() bool {
		st, ok := statusOf(set, "api")
		return ok && st.State == StateRunning
	})

	spec.PublicPorts["api"] = apiPort2
	if err := set.Reconcile(spec); err != nil {
		t.Fatal(err)
	}
	apiAddr2 := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(apiPort2)))
	waitFor(t, "the api listener to move to its new port", func() bool { return portClosed(apiAddr) })
	if got := getBody(t, apiAddr2); got != "two" {
		t.Fatalf("api body on the new public port = %q; want two", got)
	}

	delete(spec.Services, "web")
	if err := set.Reconcile(spec); err != nil {
		t.Fatal(err)
	}
	if _, ok := statusOf(set, "web"); ok {
		t.Fatal("the removed service is still in Snapshot")
	}
	if !portClosed(webAddr) {
		t.Fatal("the removed service's public port still accepts connections")
	}
	waitFor(t, "the removed service process to exit", func() bool { return !processAlive(first.PID) })
	waitEvent(t, logs, "reload stop", func(ev Event) bool {
		return ev.Kind == EventStop && ev.Service == "web" && ev.Reason == ReasonReload
	})
}

func TestLogRotatesBeforeStart(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "web.log")
	if err := os.WriteFile(logPath, make([]byte, logMaxBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath+".1", []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	web := testService(`echo started; `+helperRun(), "web", "", time.Hour)
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web},
		PublicPorts:  map[string]uint16{"web": port},
		EnvFunc:      helperEnv("body"),
		LogDir:       logDir,
	}, nil)
	if got := getBody(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))); got != "body" {
		t.Fatalf("body = %q", got)
	}
	fi, err := os.Stat(logPath + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() <= logMaxBytes {
		t.Fatalf("rotated log size = %d; want the old large file", fi.Size())
	}
	waitFor(t, "the new log to carry the service output", func() bool {
		raw, err := os.ReadFile(logPath)
		return err == nil && strings.Contains(string(raw), "started")
	})
	if _, err := os.Stat(logPath); err != nil {
		t.Fatal(err)
	}
	if st, _ := statusOf(set, "web"); st.State != StateRunning {
		t.Fatalf("state = %s; want running", st.State)
	}
}

func TestPidfileLifecycleAndRestartAfterCrash(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	port := freePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	logs := &eventLog{}
	web := testService(helperRun(), "web", "", time.Hour)
	web.Idle = config.IdleSetting{Never: true}
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web},
		PublicPorts:  map[string]uint16{"web": port},
		EnvFunc:      helperEnv("body"),
		LogDir:       logDir,
	}, logs)
	if got := getBody(t, addr); got != "body" {
		t.Fatalf("body = %q", got)
	}
	st, _ := statusOf(set, "web")
	pidPath := filepath.Join(logDir, "web.pid")
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		t.Fatalf("pidfile = %q; want two fields", raw)
	}
	pgid, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatal(err)
	}
	startWant, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	pid := st.PID
	if pgid != pid {
		t.Fatalf("pidfile pgid = %d; want running pid %d", pgid, pid)
	}
	startGot, err := proc_group.StartTime(pgid)
	if err != nil {
		t.Fatal(err)
	}
	if startGot != startWant {
		t.Fatalf("pidfile start time = %d; want %d", startWant, startGot)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, logs, "unexpected exit", func(ev Event) bool {
		return ev.Kind == EventExit && ev.Service == "web" && ev.Unexpected
	})
	waitFor(t, "the crashed service to read stopped", func() bool {
		st, ok := statusOf(set, "web")
		return ok && st.State == StateStopped && !processAlive(pid)
	})
	if _, err := os.Stat(pidPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pidfile must be gone after the crash, stat err = %v", err)
	}
	if got := getBody(t, addr); got != "body" {
		t.Fatalf("body after reconnect = %q", got)
	}
	waitFor(t, "a fresh process after the crash", func() bool {
		st, ok := statusOf(set, "web")
		return ok && st.State == StateRunning && st.PID != pid
	})
}

func TestStopRemovesPidfileAndKeepsListener(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	port := freePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	logs := &eventLog{}
	web := testService(helperRun(), "web", "", time.Hour)
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web},
		PublicPorts:  map[string]uint16{"web": port},
		EnvFunc:      helperEnv("body"),
		LogDir:       logDir,
	}, logs)
	if got := getBody(t, addr); got != "body" {
		t.Fatalf("body = %q", got)
	}
	st, _ := statusOf(set, "web")
	if err := set.Stop(t.Context(), "web"); err != nil {
		t.Fatal(err)
	}
	if processAlive(st.PID) {
		t.Fatal("Stop left the process alive")
	}
	if _, err := os.Stat(filepath.Join(logDir, "web.pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pidfile must be gone after Stop, stat err = %v", err)
	}
	waitEvent(t, logs, "requested stop", func(ev Event) bool {
		return ev.Kind == EventStop && ev.Service == "web" && ev.Reason == ReasonRequested
	})
	if got := getBody(t, addr); got != "body" {
		t.Fatalf("the listener must start the service again, body = %q", got)
	}
}

func TestBlockedPortIsRetriedAfterTheSquatterExits(t *testing.T) {
	root := t.TempDir()
	port := freePort(t)
	squatter, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	logs := &eventLog{}
	web := testService(helperRun(), "web", "", time.Hour)
	spec := SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web},
		PublicPorts:  map[string]uint16{"web": port},
		EnvFunc:      helperEnv("body"),
		LogDir:       filepath.Join(root, "logs"),
		OnEvent:      logs.add,
	}
	set := newTestSet(t, spec, nil)
	st, ok := statusOf(set, "web")
	if !ok || st.State != StateBlocked || st.Error == "" {
		t.Fatalf("blocked status = %+v, ok=%v", st, ok)
	}
	if !logs.has(func(ev Event) bool { return ev.Kind == EventError && ev.Service == "web" }) {
		t.Fatal("the blocked bind did not emit service:error")
	}
	_ = squatter.Close()
	if err := set.Reconcile(spec); err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	if got := getBody(t, addr); got != "body" {
		t.Fatalf("body after the port became free = %q", got)
	}
}

func TestUpRetriesABlockedPort(t *testing.T) {
	root := t.TempDir()
	port := freePort(t)
	squatter, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	web := testService(helperRun(), "web", "", time.Hour)
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web},
		PublicPorts:  map[string]uint16{"web": port},
		EnvFunc:      helperEnv("body"),
		LogDir:       filepath.Join(root, "logs"),
	}, nil)
	_ = squatter.Close()
	if err := set.Up(t.Context(), "web"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the retried service to run", func() bool {
		st, ok := statusOf(set, "web")
		return ok && st.State == StateRunning
	})
}

func TestSweepOrphansKillsOnlyAMatchingStartTime(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	matching, err := proc_group.Start(proc_group.Spec{Shell: "sleep 300", Dir: root, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = matching.Stop(ctx, 100*time.Millisecond)
	})
	other, err := proc_group.Start(proc_group.Spec{Shell: "sleep 300", Dir: root, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = other.Stop(ctx, 100*time.Millisecond)
	})
	startMatching, err := proc_group.StartTime(matching.PID())
	if err != nil {
		t.Fatal(err)
	}
	startOther, err := proc_group.StartTime(other.PID())
	if err != nil {
		t.Fatal(err)
	}
	matchPath := filepath.Join(dir, "match.pid")
	otherPath := filepath.Join(dir, "other.pid")
	if err := writePidfile(matchPath, matching.PID(), startMatching); err != nil {
		t.Fatal(err)
	}
	if err := writePidfile(otherPath, other.PID(), startOther+1); err != nil {
		t.Fatal(err)
	}
	if err := sweepOrphans(t.Context(), root, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the matching orphan to die", func() bool { return !proc_group.Alive(matching.PID()) })
	if !proc_group.Alive(other.PID()) {
		t.Fatal("the sweep killed a process whose start time did not match")
	}
	for _, path := range []string{matchPath, otherPath} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("pidfile %s not removed, stat err = %v", path, err)
		}
	}
}

func TestSweepOrphansKillsAGroupThatIgnoresTermAfterTheGrace(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(root, "ready")
	group, err := proc_group.Start(proc_group.Spec{Shell: "trap '' TERM; touch " + ready + "; sleep 300", Dir: root, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = group.Stop(ctx, 100*time.Millisecond)
	})
	waitFor(t, "the trap to install", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})
	start, err := proc_group.StartTime(group.PID())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "stubborn.pid")
	if err := writePidfile(path, group.PID(), start); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := sweepOrphans(t.Context(), root, 150*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed < 140*time.Millisecond {
		t.Fatalf("the sweep returned after %s, before the grace period", elapsed)
	}
	waitFor(t, "the stubborn group to die", func() bool { return !proc_group.Alive(group.PID()) })
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pidfile not removed, stat err = %v", err)
	}
}

func TestBeforeStartRunsOncePerStartBeforeTheProcessAndSkipsFollowers(t *testing.T) {
	root := t.TempDir()
	webPort := freePort(t)
	apiPort := freePort(t)
	logs := &eventLog{}
	marker := filepath.Join(root, "setup-ready")
	var mu sync.Mutex
	calls := 0
	before := func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return os.WriteFile(marker, []byte("ok"), 0o644)
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
	guard := fmt.Sprintf("test -f %q && ", marker)
	web := testService(guard+helperRun(), "web", "", time.Hour)
	api := testService(guard+helperRun(), "api", "web", time.Hour)
	queue := testService(guard+"sleep 300", "", "web", time.Minute)
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web, "api": api, "queue": queue},
		PublicPorts:  map[string]uint16{"web": webPort, "api": apiPort},
		EnvFunc:      helperEnv("body"),
		BeforeStart:  before,
		LogDir:       filepath.Join(root, "logs"),
	}, logs)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(webPort)))
	if got := getBody(t, addr); got != "body" {
		t.Fatalf("web body = %q", got)
	}
	waitFor(t, "the followers to run", func() bool {
		a, aok := statusOf(set, "api")
		q, qok := statusOf(set, "queue")
		return aok && qok && a.State == StateRunning && q.State == StateRunning
	})
	if got := count(); got != 1 {
		t.Fatalf("BeforeStart ran %d times; want once for the anchor start", got)
	}
	if err := set.Stop(t.Context(), "web"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the anchor and followers to stop", func() bool {
		for _, name := range []string{"web", "api", "queue"} {
			if st, _ := statusOf(set, name); st.State != StateStopped {
				return false
			}
		}
		return true
	})
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if got := getBody(t, addr); got != "body" {
		t.Fatalf("web body after restart = %q", got)
	}
	waitFor(t, "the followers to run again", func() bool {
		a, aok := statusOf(set, "api")
		q, qok := statusOf(set, "queue")
		return aok && qok && a.State == StateRunning && q.State == StateRunning
	})
	if got := count(); got != 2 {
		t.Fatalf("BeforeStart ran %d times after the restart; want one per start", got)
	}
}

// TestReadyTimeoutDoesNotBoundBeforeStart runs a BeforeStart that
// outlasts the ready timeout, which itself leaves the helper room to
// start listening on a loaded machine: the request is answered only if
// the ready clock starts once BeforeStart is done.
func TestReadyTimeoutDoesNotBoundBeforeStart(t *testing.T) {
	root := t.TempDir()
	port := freePort(t)
	const ready = time.Second
	web := testService(helperRun(), "web", "", time.Hour)
	web.Ready = config.Duration(ready)
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web},
		PublicPorts:  map[string]uint16{"web": port},
		EnvFunc:      helperEnv("slow-setup"),
		BeforeStart: func(context.Context) error {
			time.Sleep(2 * ready)
			return nil
		},
		LogDir: filepath.Join(root, "logs"),
	}, nil)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	if got := getBody(t, addr); got != "slow-setup" {
		t.Fatalf("body = %q", got)
	}
	if st, _ := statusOf(set, "web"); st.State != StateRunning {
		t.Fatalf("state = %s; want running", st.State)
	}
}

func TestABeforeStartErrorClosesTheConnectionAndReportsIt(t *testing.T) {
	root := t.TempDir()
	port := freePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	logs := &eventLog{}
	web := testService(helperRun(), "web", "", time.Hour)
	newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web},
		PublicPorts:  map[string]uint16{"web": port},
		EnvFunc:      helperEnv("body"),
		BeforeStart:  func(context.Context) error { return errors.New("setup boom") },
		LogDir:       filepath.Join(root, "logs"),
	}, logs)
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the connection stayed open after BeforeStart failed")
	}
	_ = c.Close()
	ev := waitEvent(t, logs, "the BeforeStart error", func(ev Event) bool {
		return ev.Kind == EventError && ev.Service == "web"
	})
	if ev.Err == nil || !strings.Contains(ev.Err.Error(), "setup boom") {
		t.Fatalf("error event = %v; want the BeforeStart error", ev.Err)
	}
	if logs.has(func(ev Event) bool { return ev.Kind == EventStart }) {
		t.Fatal("the process started after BeforeStart failed")
	}
}

func TestNewSetRejectsBadDefinitions(t *testing.T) {
	root := t.TempDir()
	base := SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		LogDir:       filepath.Join(root, "logs"),
		EnvFunc:      helperEnv("x"),
		PublicPorts:  map[string]uint16{"web": 12345},
	}
	bad := []struct {
		name string
		svc  map[string]config.ServiceConfig
	}{
		{"unknown with", map[string]config.ServiceConfig{"a": testService("true", "", "missing", time.Minute)}},
		{"cycle", map[string]config.ServiceConfig{
			"a": testService("true", "web", "b", time.Minute),
			"b": testService("true", "", "a", time.Minute),
		}},
		{"no port in chain", map[string]config.ServiceConfig{
			"a": testService("true", "", "b", time.Minute),
			"b": testService("true", "", "", time.Minute),
		}},
		{"bad cwd", map[string]config.ServiceConfig{"a": testService("true", "web", "", time.Minute)}},
		{"busy on a service that never idles", map[string]config.ServiceConfig{
			"web": func() config.ServiceConfig {
				c := testService("true", "web", "", time.Minute)
				c.Idle = config.IdleSetting{Never: true}
				c.Busy = "true"
				return c
			}(),
		}},
		{"busy on a follower without wake", map[string]config.ServiceConfig{
			"web": testService("true", "web", "", time.Minute),
			"queue": func() config.ServiceConfig {
				c := testService("true", "", "web", time.Minute)
				c.Busy = "true"
				return c
			}(),
		}},
	}
	bad[3].svc["a"] = func() config.ServiceConfig {
		c := testService("true", "web", "", time.Minute)
		c.Cwd = "../outside"
		return c
	}()
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			spec := base
			spec.Services = tc.svc
			if _, err := NewSet(spec); err == nil {
				t.Fatal("NewSet accepted an invalid definition")
			}
		})
	}
}

func wakeConfig() *config.WakeConfig {
	return &config.WakeConfig{Redis: &config.RedisWake{DB: "6", Keys: "app-{slug}:queues:*"}}
}

func TestWakeStartsAPortlessServiceWithoutItsAnchorAndStopsAfterIdle(t *testing.T) {
	root := t.TempDir()
	webPort := freePort(t)
	logs := &eventLog{}
	web := testService(helperRun(), "web", "", time.Hour)
	web.Idle = config.IdleSetting{Never: true}
	queue := testService("sleep 300", "", "web", time.Second)
	queue.Wake = wakeConfig()
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web, "queue": queue},
		PublicPorts:  map[string]uint16{"web": webPort},
		EnvFunc:      helperEnv("body"),
		LogDir:       filepath.Join(root, "logs"),
	}, logs)
	if err := set.Wake(t.Context(), "queue"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "queue to run from wake", func() bool {
		st, ok := statusOf(set, "queue")
		return ok && st.State == StateRunning && processAlive(st.PID)
	})
	if st, _ := statusOf(set, "web"); st.State != StateStopped || st.PID != 0 {
		t.Fatalf("web status = %+v; wake must not start the anchor", st)
	}
	start := waitEvent(t, logs, "wake start event", func(ev Event) bool {
		return ev.Kind == EventStart && ev.Service == "queue"
	})
	if start.Reason != ReasonWake {
		t.Fatalf("start reason = %q; want %q", start.Reason, ReasonWake)
	}
	waitEvent(t, logs, "queue idle stop", func(ev Event) bool {
		return ev.Kind == EventStop && ev.Service == "queue" && ev.Reason == ReasonIdle
	})
	waitFor(t, "queue to stop after idle", func() bool {
		st, ok := statusOf(set, "queue")
		return ok && st.State == StateStopped
	})
}

func TestWakeResetsTheIdleTimerOnEachEvent(t *testing.T) {
	const idle = time.Second
	root := t.TempDir()
	webPort := freePort(t)
	queue := testService("sleep 300", "", "web", idle)
	queue.Wake = wakeConfig()
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services: map[string]config.ServiceConfig{
			"web":   testService(helperRun(), "web", "", time.Hour),
			"queue": queue,
		},
		PublicPorts: map[string]uint16{"web": webPort},
		EnvFunc:     helperEnv("body"),
		LogDir:      filepath.Join(root, "logs"),
	}, nil)
	if err := set.Wake(t.Context(), "queue"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(idle * 6 / 10)
	if err := set.Wake(t.Context(), "queue"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(idle * 6 / 10)
	if st, _ := statusOf(set, "queue"); st.State != StateRunning {
		t.Fatalf("state after reset = %s; want running", st.State)
	}
	waitFor(t, "queue to stop after the reset idle window", func() bool {
		st, ok := statusOf(set, "queue")
		return ok && st.State == StateStopped
	})
}

func wakeFollower(idle time.Duration) config.ServiceConfig {
	queue := testService("sleep 300", "", "web", idle)
	queue.Wake = wakeConfig()
	return queue
}

func startWakeFollowerWithItsAnchor(t *testing.T, queue config.ServiceConfig) (*Set, *eventLog) {
	t.Helper()
	root := t.TempDir()
	webPort := freePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(webPort)))
	logs := &eventLog{}
	web := testService(helperRun(), "web", "", time.Hour)
	web.Idle = config.IdleSetting{Never: true}
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web, "queue": queue},
		PublicPorts:  map[string]uint16{"web": webPort},
		EnvFunc:      helperEnv("body"),
		LogDir:       filepath.Join(root, "logs"),
	}, logs)
	if got := getBody(t, addr); got != "body" {
		t.Fatalf("web body = %q", got)
	}
	waitFor(t, "queue to follow the anchor", func() bool {
		st, ok := statusOf(set, "queue")
		return ok && st.State == StateRunning
	})
	return set, logs
}

func stopTheAnchor(t *testing.T, set *Set) time.Time {
	t.Helper()
	stopping := time.Now()
	if err := set.Stop(t.Context(), "web"); err != nil {
		t.Fatal(err)
	}
	return stopping
}

func isQueueStop(reason string) func(Event) bool {
	return isStopOf("queue", reason)
}

func TestWakeIgnoresTheIdleTimerWhileTheAnchorRuns(t *testing.T) {
	set, _ := startWakeFollowerWithItsAnchor(t, wakeFollower(250*time.Millisecond))
	if err := set.Wake(t.Context(), "queue"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if st, _ := statusOf(set, "queue"); st.State != StateRunning {
		t.Fatalf("queue state = %s while anchor runs; want running", st.State)
	}
}

func TestAWakeFollowerIsNotStoppedWithItsAnchor(t *testing.T) {
	set, logs := startWakeFollowerWithItsAnchor(t, wakeFollower(2*time.Second))
	before, _ := statusOf(set, "queue")
	stopTheAnchor(t, set)
	time.Sleep(500 * time.Millisecond)
	if logs.has(isQueueStop(ReasonAnchor)) {
		t.Fatalf("queue was stopped with its anchor; events=%+v", logs.all())
	}
	after, _ := statusOf(set, "queue")
	if after.State != StateRunning || after.PID != before.PID || !processAlive(after.PID) {
		t.Fatalf("queue status after the anchor stopped = %+v; want the same running process %d", after, before.PID)
	}
}

func TestAWakeFollowerStopsIdleAfterItsAnchorStops(t *testing.T) {
	const idle = 400 * time.Millisecond
	set, logs := startWakeFollowerWithItsAnchor(t, wakeFollower(idle))
	if err := set.Wake(t.Context(), "queue"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(idle + 200*time.Millisecond)
	anchorStopped := stopTheAnchor(t, set)
	waitEvent(t, logs, "queue idle stop", isQueueStop(ReasonIdle))
	if elapsed := time.Since(anchorStopped); elapsed < idle {
		t.Fatalf("queue stopped %s after its anchor; the idle clock must start at the anchor's stop (%s)", elapsed, idle)
	}
	waitFor(t, "queue to stop after idle", func() bool {
		st, ok := statusOf(set, "queue")
		return ok && st.State == StateStopped
	})
	if logs.has(isQueueStop(ReasonAnchor)) {
		t.Fatalf("queue reported an anchor stop; events=%+v", logs.all())
	}
}

func TestAWakeEventAfterTheAnchorStopsPushesTheIdleOut(t *testing.T) {
	const idle = time.Second
	set, logs := startWakeFollowerWithItsAnchor(t, wakeFollower(idle))
	anchorStopped := stopTheAnchor(t, set)
	time.Sleep(idle * 6 / 10)
	woken := time.Now()
	if err := set.Wake(t.Context(), "queue"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(idle * 6 / 10)
	if st, _ := statusOf(set, "queue"); st.State != StateRunning {
		t.Fatalf("queue state = %s %s after its anchor stopped and %s after a wake event; want running",
			st.State, time.Since(anchorStopped), time.Since(woken))
	}
	waitEvent(t, logs, "queue idle stop", isQueueStop(ReasonIdle))
	if elapsed := time.Since(woken); elapsed < idle {
		t.Fatalf("queue stopped %s after the last wake event; want at least %s", elapsed, idle)
	}
}

func TestWakeRequestsAreRejectedWithoutAWakeDeclaration(t *testing.T) {
	root := t.TempDir()
	webPort := freePort(t)
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services: map[string]config.ServiceConfig{
			"web":   testService(helperRun(), "web", "", time.Hour),
			"queue": testService("sleep 300", "", "web", time.Minute),
		},
		PublicPorts: map[string]uint16{"web": webPort},
		EnvFunc:     helperEnv("body"),
		LogDir:      filepath.Join(root, "logs"),
	}, nil)
	if err := set.Wake(t.Context(), "missing"); err == nil {
		t.Fatal("Wake accepted an unknown service")
	}
	if err := set.Wake(t.Context(), "queue"); err == nil {
		t.Fatal("Wake accepted a service without wake declared")
	}
}

func TestWakeStartFailureCarriesTheWakeReason(t *testing.T) {
	root := t.TempDir()
	webPort := freePort(t)
	logs := &eventLog{}
	queue := testService("sleep 300", "", "web", time.Minute)
	queue.Wake = wakeConfig()
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services: map[string]config.ServiceConfig{
			"web":   testService(helperRun(), "web", "", time.Hour),
			"queue": queue,
		},
		PublicPorts: map[string]uint16{"web": webPort},
		EnvFunc:     helperEnv("body"),
		BeforeStart: func(context.Context) error { return errors.New("setup boom") },
		LogDir:      filepath.Join(root, "logs"),
	}, logs)
	if err := set.Wake(t.Context(), "queue"); err == nil {
		t.Fatal("Wake succeeded despite a failing BeforeStart")
	}
	ev := waitEvent(t, logs, "the wake start error", func(ev Event) bool {
		return ev.Kind == EventError && ev.Service == "queue"
	})
	if ev.Reason != ReasonWake {
		t.Fatalf("error reason = %q; want %q", ev.Reason, ReasonWake)
	}
	if ev.Err == nil || !strings.Contains(ev.Err.Error(), "setup boom") {
		t.Fatalf("error = %v; want the setup error", ev.Err)
	}
}

type busyFlag string

func newBusyFlag(t *testing.T) busyFlag {
	t.Helper()
	flag := busyFlag(filepath.Join(t.TempDir(), "busy"))
	flag.set(t, true)
	return flag
}

func (f busyFlag) command() string {
	return `test -e "` + string(f) + `"`
}

func (f busyFlag) set(t *testing.T, busy bool) {
	t.Helper()
	if !busy {
		if err := os.Remove(string(f)); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(string(f), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestABusyServiceWithAPortOutlivesItsIdleUntilTheCheckSaysDone(t *testing.T) {
	const idle = 150 * time.Millisecond
	root := t.TempDir()
	port := freePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	logs := &eventLog{}
	flag := newBusyFlag(t)
	web := testService(helperRun(), "web", "", idle)
	web.Busy = flag.command()
	set := newTestSet(t, SetSpec{
		WorktreeRoot: root,
		WorktreeID:   1,
		Slug:         "wt",
		Services:     map[string]config.ServiceConfig{"web": web},
		PublicPorts:  map[string]uint16{"web": port},
		EnvFunc:      helperEnv("body"),
		LogDir:       filepath.Join(root, "logs"),
	}, logs)
	if got := getBody(t, addr); got != "body" {
		t.Fatalf("body = %q", got)
	}
	time.Sleep(4 * idle)
	if logs.has(isStopOf("web", ReasonIdle)) {
		t.Fatalf("web stopped for idleness while its busy check said busy; events=%+v", logs.all())
	}
	if st, _ := statusOf(set, "web"); st.State != StateRunning || st.Error != "" {
		t.Fatalf("web status while busy = %+v; want running without an error", st)
	}
	flag.set(t, false)
	waitEvent(t, logs, "web idle stop once not busy", isStopOf("web", ReasonIdle))
}

func TestABusyWakeFollowerOutlivesItsAnchorUntilTheCheckSaysDone(t *testing.T) {
	const idle = 150 * time.Millisecond
	flag := newBusyFlag(t)
	queue := wakeFollower(idle)
	queue.Busy = flag.command()
	set, logs := startWakeFollowerWithItsAnchor(t, queue)
	stopTheAnchor(t, set)
	time.Sleep(4 * idle)
	if logs.has(isQueueStop(ReasonIdle)) || logs.has(isQueueStop(ReasonAnchor)) {
		t.Fatalf("queue stopped while its busy check said busy; events=%+v", logs.all())
	}
	if st, _ := statusOf(set, "queue"); st.State != StateRunning {
		t.Fatalf("queue state while busy = %s; want running", st.State)
	}
	flag.set(t, false)
	waitEvent(t, logs, "queue idle stop once not busy", isQueueStop(ReasonIdle))
}

func TestABrokenBusyCheckKeepsTheServiceRunningAndReportsIt(t *testing.T) {
	const idle = 150 * time.Millisecond
	queue := wakeFollower(idle)
	queue.Busy = "echo laraveld is not reachable; exit 4"
	set, logs := startWakeFollowerWithItsAnchor(t, queue)
	stopTheAnchor(t, set)
	report := waitEvent(t, logs, "the busy check error", func(ev Event) bool {
		return ev.Kind == EventError && ev.Service == "queue"
	})
	for _, want := range []string{"queue", "exited with code 4", "laraveld is not reachable"} {
		if report.Err == nil || !strings.Contains(report.Err.Error(), want) {
			t.Fatalf("busy check error = %v; want it to mention %q", report.Err, want)
		}
	}
	time.Sleep(3 * idle)
	st, _ := statusOf(set, "queue")
	if st.State != StateRunning || !strings.Contains(st.Error, "exited with code 4") {
		t.Fatalf("queue status after a broken busy check = %+v; want running with the error", st)
	}
	if logs.has(isQueueStop(ReasonIdle)) {
		t.Fatalf("queue stopped although its busy check failed; events=%+v", logs.all())
	}
}

func TestBusyVerdictOfExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		waitErr error
		busy    bool
		failed  bool
	}{
		{"exit 0 is busy", 0, nil, true, false},
		{"exit 1 is not busy", 1, nil, false, false},
		{"another exit keeps it running and fails", 2, nil, true, true},
		{"an abnormal end keeps it running and fails", -1, errors.New("killed"), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := busyVerdictOf(tc.code, tc.waitErr, "out")
			if got.busy != tc.busy || (got.err != nil) != tc.failed {
				t.Fatalf("busyVerdictOf(%d, %v) = %+v; want busy=%v failed=%v", tc.code, tc.waitErr, got, tc.busy, tc.failed)
			}
		})
	}
}

func isStopOf(service, reason string) func(Event) bool {
	return func(ev Event) bool {
		return ev.Kind == EventStop && ev.Service == service && ev.Reason == reason
	}
}
