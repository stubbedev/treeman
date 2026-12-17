//go:build e2e && unix

package services_e2e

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
	"syscall"
	"testing"
	"time"

	_ "github.com/stubbedev/treeman/e2e/harness"
	"github.com/stubbedev/treeman/internal/activation"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/daemon"
	"github.com/stubbedev/treeman/internal/store"
)

func TestServiceHTTPHelper(t *testing.T) {
	if os.Getenv("SERVICE_E2E_HELPER") != "1" {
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

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not on PATH")
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.email=e2e@example.com", "-c", "user.name=e2e"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func waitUntil(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestServiceStartsOnConnectAndStopsAfterIdle(t *testing.T) {
	requireGit(t)
	port, err := activation.FreePort(context.Background())
	if err != nil {
		t.Fatal(err)
	}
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
	gitRun(t, "", "init", "-q", "-b", "main", repo)
	cfg := fmt.Sprintf(`auto_fetch:
  enabled: false
ports:
  web:
    range: [%d, %d]
services:
  web:
    run: 'exec "$SERVICE_E2E_BIN" -test.run=^TestServiceHTTPHelper$'
    port: web
    idle: 2s
    ready: 15s
    stop: 2s
    env:
      SERVICE_BODY: "service-e2e"
`, port, port)
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(repo, ".worktrees", "feat")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "feat", wt)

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
	env := map[string]string{
		"PATH":               os.Getenv("PATH"),
		"SERVICE_E2E_HELPER": "1",
		"SERVICE_E2E_BIN":    bin,
	}
	if err := daemon.FinalizeWorktree(ctx, state, repo, wt, env, false); err != nil {
		t.Fatalf("FinalizeWorktree: %v", err)
	}
	row, err := st.LookupActiveWorktreeByPath(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "treeman", "services", strconv.FormatInt(row.ID, 10), "web.pid")
	if _, err := os.Stat(pidPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pidfile exists before any connection: stat err = %v", err)
	}
	out, err := exec.CommandContext(ctx, "curl", "-sf", fmt.Sprintf("http://127.0.0.1:%d/", port)).CombinedOutput()
	if err != nil {
		t.Fatalf("curl the service: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "service-e2e" {
		t.Fatalf("curl body = %q; want service-e2e", out)
	}
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("pidfile missing after the first connection: %v", err)
	}
	pid, err := strconv.Atoi(strings.Fields(string(raw))[0])
	if err != nil {
		t.Fatalf("parse pidfile %q: %v", raw, err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("pid %d is not alive right after the request: %v", pid, err)
	}
	waitUntil(t, "the service pidfile to disappear after the idle period", 15*time.Second, func() bool {
		_, err := os.Stat(pidPath)
		return errors.Is(err, os.ErrNotExist)
	})
	waitUntil(t, "the service process to exit", 5*time.Second, func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}
