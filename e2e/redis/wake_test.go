//go:build e2e && unix

package redis_e2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/stubbedev/treeman/e2e/harness"
	"github.com/stubbedev/treeman/internal/activation"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/daemon"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

const wakeRedisAddr = "127.0.0.1:16379"

func TestWakeHTTPHelper(t *testing.T) {
	if os.Getenv("SERVICE_WAKE_HTTP") != "1" {
		return
	}
	body := os.Getenv("SERVICE_BODY")
	if body == "" {
		body = "web-ok"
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

func TestWakeServiceHelper(t *testing.T) {
	if os.Getenv("SERVICE_WAKE_HELPER") != "1" {
		return
	}
	if marker := os.Getenv("SERVICE_WAKE_MARKER"); marker != "" {
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		_, _ = fmt.Fprintln(f, "start")
		_ = f.Close()
	}
	time.Sleep(time.Hour)
}

func wakeGitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-c", "user.email=e2e@example.com", "-c", "user.name=e2e"}, args...)
	cmd := exec.Command("git", full...)
	if dir != "" {
		cmd.Dir = dir
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func wakeRequireTools(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"git", "curl"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
}

type wakeRepo struct {
	repo string
	env  map[string]string
}

func newWakeRepo(t *testing.T) wakeRepo {
	t.Helper()
	wakeRequireTools(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	wakeGitRun(t, "", "init", "-q", "-b", "main", repo)
	return wakeRepo{
		repo: repo,
		env: map[string]string{
			"PATH":                os.Getenv("PATH"),
			"SERVICE_WAKE_HELPER": "1",
			"SERVICE_WAKE_BIN":    bin,
		},
	}
}

func (r wakeRepo) commitConfig(t *testing.T, cfg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.repo, ".treeman.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	wakeGitRun(t, r.repo, "add", ".treeman.yaml")
	wakeGitRun(t, r.repo, "commit", "-q", "-m", "config")
}

func (r wakeRepo) addWorktree(t *testing.T, branch string) string {
	t.Helper()
	wt := filepath.Join(r.repo, ".worktrees", branch)
	wakeGitRun(t, r.repo, "worktree", "add", "-q", "-b", branch, wt)
	return wt
}

func wakeNewState(t *testing.T) *daemon.State {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	state := daemon.NewState(ctx, st, config.DefaultLifecycleSlots)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := state.CloseServices(closeCtx); err != nil {
			t.Errorf("close services: %v", err)
		}
	})
	return state
}

func wakeCompose(t *testing.T) {
	t.Helper()
	t.Cleanup(harness.ComposeUp(t, harness.MustAbs(".")))
	harness.WaitForReady(t, "redis:"+wakeRedisAddr, 30*time.Second, func() error {
		c, err := net.DialTimeout("tcp", wakeRedisAddr, time.Second)
		if err != nil {
			return err
		}
		_ = c.Close()
		return nil
	})
}

func wakeClient(t *testing.T, db int) *goredis.Client {
	t.Helper()
	client := goredis.NewClient(&goredis.Options{Addr: wakeRedisAddr, DB: db})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func wakeWaitUntil(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func wakeWaitPatterns(t *testing.T, admin *goredis.Client, want int64) {
	t.Helper()
	wakeWaitUntil(t, "redis wake subscriptions", 10*time.Second, func() bool {
		n, err := admin.PubSubNumPat(context.Background()).Result()
		return err == nil && n >= want
	})
}

func wakeMarkerCount(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(raw)))
}

func wakePidPath(row store.WorktreeRow, service string) string {
	return filepath.Join(os.Getenv("XDG_STATE_HOME"), "treeman", "services",
		strconv.FormatInt(row.ID, 10), service+".pid")
}

func wakeQueueDB(row store.WorktreeRow) (int, string) {
	sl := slug.Slug{Value: row.Slug}
	db, _ := sl.RedisIndices(slug.DefaultRedisDBRange())
	return int(db), sl.Value
}

func wakeConfig(redisURL, queueIdle string, port uint16) string {
	return fmt.Sprintf(`auto_fetch:
  enabled: false
worktrees:
  setup: on-create
connections:
  redis: %s
ports:
  web:
    range: [%d, %d]
services:
  web:
    run: 'exec "$SERVICE_WAKE_BIN" -test.run=^TestWakeHTTPHelper$'
    port: web
    idle: 1h
    ready: 10s
    stop: 1s
    env:
      SERVICE_WAKE_HTTP: "1"
      SERVICE_BODY: "web-ok"
  queue:
    run: 'exec "$SERVICE_WAKE_BIN" -test.run=^TestWakeServiceHelper$'
    with: web
    wake:
      redis:
        db: "{slug_redis_queue}"
        keys: "app-{slug}:queues:*"
    idle: %s
    ready: 10s
    stop: 1s
    env:
      SERVICE_WAKE_MARKER: %q
`, redisURL, port, port+100, queueIdle, os.Getenv("SERVICE_WAKE_MARKER"))
}

func wakeFreeBasePort(t *testing.T) uint16 {
	t.Helper()
	for range 20 {
		port, err := activation.FreePort(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if int(port) <= 65000 {
			return port
		}
	}
	t.Fatal("no port range below 65000 is available")
	return 0
}

func TestRedisWakeStartsAndStopsAPortlessService(t *testing.T) {
	wakeCompose(t)
	r := newWakeRepo(t)
	port := wakeFreeBasePort(t)
	marker := filepath.Join(t.TempDir(), "queue.marker")
	t.Setenv("SERVICE_WAKE_MARKER", marker)
	r.commitConfig(t, wakeConfig("redis://"+wakeRedisAddr+"/0", "1s", port))
	wt := r.addWorktree(t, "feat")
	state := wakeNewState(t)
	if err := daemon.FinalizeWorktree(t.Context(), state, r.repo, wt, r.env, false); err != nil {
		t.Fatal(err)
	}
	row, err := state.Store.LookupActiveWorktreeByPath(t.Context(), wt)
	if err != nil || row.ID == 0 {
		t.Fatalf("lookup worktree: row=%+v err=%v", row, err)
	}
	admin := wakeClient(t, 0)
	wakeWaitPatterns(t, admin, 1)
	queueDB, slugVal := wakeQueueDB(row)
	client := wakeClient(t, queueDB)
	key := fmt.Sprintf("app-%s:queues:default", slugVal)

	started := time.Now()
	if err := client.RPush(t.Context(), key, "job").Err(); err != nil {
		t.Fatal(err)
	}
	wakeWaitUntil(t, "the queue service to start from RPUSH", 2*time.Second, func() bool {
		return wakeMarkerCount(t, marker) == 1
	})
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("wake start took %s; want within a second", elapsed)
	}
	if _, err := os.Stat(wakePidPath(row, "queue")); err != nil {
		t.Fatalf("queue pidfile missing after wake: %v", err)
	}
	if _, err := os.Stat(wakePidPath(row, "web")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wake started the web anchor: stat err = %v", err)
	}

	wakeWaitUntil(t, "the queue service to stop after idle", 8*time.Second, func() bool {
		_, err := os.Stat(wakePidPath(row, "queue"))
		return errors.Is(err, os.ErrNotExist)
	})
	if got := wakeMarkerCount(t, marker); got != 1 {
		t.Fatalf("queue starts after idle = %d; want 1", got)
	}

	if err := client.RPush(t.Context(), fmt.Sprintf("app-%s:other:x", slugVal), "job").Err(); err != nil {
		t.Fatal(err)
	}
	otherDB := queueDB - 1
	if otherDB < 0 {
		otherDB = queueDB + 1
	}
	other := wakeClient(t, otherDB)
	if err := other.RPush(t.Context(), key, "job").Err(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	if got := wakeMarkerCount(t, marker); got != 1 {
		t.Fatalf("non-matching key or another DB started the queue: starts = %d", got)
	}
	if _, err := os.Stat(wakePidPath(row, "queue")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queue started from a non-matching key or another DB: stat err = %v", err)
	}
}

func TestTwoWorktreesShareOneRedisWakeConnection(t *testing.T) {
	wakeCompose(t)
	r := newWakeRepo(t)
	port := wakeFreeBasePort(t)
	t.Setenv("SERVICE_WAKE_MARKER", filepath.Join(t.TempDir(), "queue.marker"))
	r.commitConfig(t, wakeConfig("redis://"+wakeRedisAddr+"/0", "1m", port))

	var branches []string
	seenDB := map[int]bool{}
	for i := 0; i < 20 && len(branches) < 2; i++ {
		branch := fmt.Sprintf("feat-%d", i)
		wt := filepath.Join(r.repo, ".worktrees", branch)
		sl := slug.For(wt, branch)
		db, _ := sl.RedisIndices(slug.DefaultRedisDBRange())
		if seenDB[int(db)] {
			continue
		}
		seenDB[int(db)] = true
		branches = append(branches, branch)
	}
	if len(branches) < 2 {
		t.Fatal("could not pick two branches with distinct redis queue DBs")
	}
	var wts []string
	for _, branch := range branches {
		wts = append(wts, r.addWorktree(t, branch))
	}
	state := wakeNewState(t)
	for _, wt := range wts {
		if err := daemon.FinalizeWorktree(t.Context(), state, r.repo, wt, r.env, false); err != nil {
			t.Fatal(err)
		}
	}
	admin := wakeClient(t, 0)
	wakeWaitPatterns(t, admin, 2)
	list, err := admin.ClientList(t.Context()).Result()
	if err != nil {
		t.Fatal(err)
	}
	subscribers := 0
	for _, line := range strings.Split(list, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := map[string]string{}
		for _, field := range strings.Fields(line) {
			if k, v, ok := strings.Cut(field, "="); ok {
				fields[k] = v
			}
		}
		if psub, err := strconv.Atoi(fields["psub"]); err == nil && psub > 0 {
			subscribers++
		}
	}
	if subscribers != 1 {
		t.Fatalf("redis wake subscribers = %d; want one shared connection\n%s", subscribers, list)
	}
}

func TestRedisWakeReconnectsAfterServerRestartAndFiresOnce(t *testing.T) {
	wakeCompose(t)
	r := newWakeRepo(t)
	port := wakeFreeBasePort(t)
	marker := filepath.Join(t.TempDir(), "queue.marker")
	t.Setenv("SERVICE_WAKE_MARKER", marker)
	r.commitConfig(t, wakeConfig("redis://"+wakeRedisAddr+"/0", "700ms", port))
	wt := r.addWorktree(t, "feat")
	state := wakeNewState(t)
	if err := daemon.FinalizeWorktree(t.Context(), state, r.repo, wt, r.env, false); err != nil {
		t.Fatal(err)
	}
	row, err := state.Store.LookupActiveWorktreeByPath(t.Context(), wt)
	if err != nil || row.ID == 0 {
		t.Fatalf("lookup worktree: row=%+v err=%v", row, err)
	}
	admin := wakeClient(t, 0)
	wakeWaitPatterns(t, admin, 1)
	queueDB, slugVal := wakeQueueDB(row)
	client := wakeClient(t, queueDB)
	key := fmt.Sprintf("app-%s:queues:default", slugVal)
	if err := client.RPush(t.Context(), key, "job").Err(); err != nil {
		t.Fatal(err)
	}
	wakeWaitUntil(t, "the first wake start", 3*time.Second, func() bool {
		return wakeMarkerCount(t, marker) == 1
	})
	wakeWaitUntil(t, "the queue to stop before the restart", 8*time.Second, func() bool {
		_, err := os.Stat(wakePidPath(row, "queue"))
		return errors.Is(err, os.ErrNotExist)
	})

	restart := exec.Command("docker", "compose", "restart", "redis")
	restart.Dir = harness.MustAbs(".")
	if out, err := restart.CombinedOutput(); err != nil {
		t.Fatalf("docker compose restart redis: %v\n%s", err, out)
	}
	harness.WaitForReady(t, "redis after restart", 30*time.Second, func() error {
		c, err := net.DialTimeout("tcp", wakeRedisAddr, time.Second)
		if err != nil {
			return err
		}
		_ = c.Close()
		return nil
	})

	wakeWaitUntil(t, "the reconnect synthetic wake", 25*time.Second, func() bool {
		return wakeMarkerCount(t, marker) >= 2
	})
	time.Sleep(2 * time.Second)
	if got := wakeMarkerCount(t, marker); got != 2 {
		t.Fatalf("queue starts after reconnect = %d; want 2 (one synthetic wake)", got)
	}
	wakeWaitUntil(t, "the queue to stop after the synthetic wake", 8*time.Second, func() bool {
		_, err := os.Stat(wakePidPath(row, "queue"))
		return errors.Is(err, os.ErrNotExist)
	})

	after := wakeClient(t, queueDB)
	if err := after.RPush(t.Context(), key, "job").Err(); err != nil {
		t.Fatal(err)
	}
	wakeWaitUntil(t, "a wake after re-subscribing", 3*time.Second, func() bool {
		return wakeMarkerCount(t, marker) == 3
	})
}

func TestRedisWakeConfigRefusedReportsOnceAndWithKeepsWorking(t *testing.T) {
	wakeCompose(t)
	admin := wakeClient(t, 0)
	if err := admin.Do(t.Context(), "ACL", "SETUSER", "wake", "on", ">secret", "~*", "+@all", "-config").Err(); err != nil {
		t.Fatalf("create a config-refusing redis user: %v", err)
	}
	r := newWakeRepo(t)
	port := wakeFreeBasePort(t)
	marker := filepath.Join(t.TempDir(), "queue.marker")
	t.Setenv("SERVICE_WAKE_MARKER", marker)
	r.commitConfig(t, wakeConfig("redis://wake:secret@"+wakeRedisAddr+"/0", "1m", port))
	wt := r.addWorktree(t, "feat")
	state := wakeNewState(t)
	if err := daemon.FinalizeWorktree(t.Context(), state, r.repo, wt, r.env, false); err != nil {
		t.Fatal(err)
	}
	row, err := state.Store.LookupActiveWorktreeByPath(t.Context(), wt)
	if err != nil || row.ID == 0 {
		t.Fatalf("lookup worktree: row=%+v err=%v", row, err)
	}
	wakeWaitUntil(t, "the service:error for refused CONFIG", 10*time.Second, func() bool {
		events, err := state.Store.QueryEvents(t.Context(), store.EventFilter{
			WorktreeID: row.ID,
			EventTypes: []string{store.EvtServiceError},
		})
		return err == nil && len(events) == 1
	})
	events, err := state.Store.QueryEvents(t.Context(), store.EventFilter{
		WorktreeID: row.ID,
		EventTypes: []string{store.EvtServiceError},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(events[0].Message, "notify-keyspace-events") ||
		!strings.Contains(events[0].Message, "Klz") {
		t.Fatalf("service:error = %q; want the exact notify-keyspace-events setting", events[0].Message)
	}
	time.Sleep(2 * time.Second)
	events, err = state.Store.QueryEvents(t.Context(), store.EventFilter{
		WorktreeID: row.ID,
		EventTypes: []string{store.EvtServiceError},
	})
	if err != nil || len(events) != 1 {
		t.Fatalf("service:error events after wait = %d, err = %v; want exactly one", len(events), err)
	}

	out, err := exec.CommandContext(t.Context(), "curl", "-sf", fmt.Sprintf("http://127.0.0.1:%d/", port)).CombinedOutput()
	if err != nil {
		t.Fatalf("curl web after refused CONFIG: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "web-ok" {
		t.Fatalf("web body = %q; want web-ok", out)
	}
	wakeWaitUntil(t, "the queue follower to run with web", 5*time.Second, func() bool {
		return wakeMarkerCount(t, marker) == 1
	})
}

func TestNoWakeServiceOpensNoRedisConnection(t *testing.T) {
	r := newWakeRepo(t)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	port := wakeFreeBasePort(t)
	cfg := fmt.Sprintf(`auto_fetch:
  enabled: false
worktrees:
  setup: on-create
connections:
  redis: redis://%s/0
ports:
  web:
    range: [%d, %d]
services:
  web:
    run: 'exec "$SERVICE_WAKE_BIN" -test.run=^TestWakeHTTPHelper$'
    port: web
    idle: 1h
    ready: 10s
    stop: 1s
    env:
      SERVICE_WAKE_HTTP: "1"
`, ln.Addr().String(), port, port+20)
	r.commitConfig(t, cfg)
	wt := r.addWorktree(t, "feat")
	state := wakeNewState(t)
	if err := daemon.FinalizeWorktree(t.Context(), state, r.repo, wt, r.env, false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if got := accepted.Load(); got != 0 {
		t.Fatalf("daemon opened %d Redis connections with no wake service; want 0", got)
	}
}
