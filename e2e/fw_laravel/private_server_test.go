//go:build e2e

package fw_laravel_e2e

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/treeman/e2e/harness"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/daemon"
	"github.com/stubbedev/treeman/internal/db/mysql/ephemeral"
	"github.com/stubbedev/treeman/internal/store"
)

const privateWorkers = 4

const privateConfig = `auto_fetch:
  enabled: false
worktrees:
  links: ["vendor"]
connections:
  mysql:
    host: 127.0.0.1
    port: 3306
    user: root
    password: rootpw
    container: treeman-e2e-fw-laravel-mysql
ports:
  mysql_test: [24200, 24299]
stores:
  testing:
    engine: mysql
    name: tm_lvp_{slug}
    migrate:
      run: php artisan migrate
      env:
        DB_HOST: "{host}"
        DB_PORT: "{port}"
        DB_USERNAME: root
        DB_PASSWORD: rootpw
        DB_DATABASE: "{name}"
    inputs:
      - glob: database/migrations/*.php
        label: migrations
    workers: 4
    server: private
    port: mysql_test
patches:
  - file: .env.testing
    format: dotenv
    set:
      DB_DATABASE: "{store.testing.name}"
      DB_HOST: "{store.testing.host}"
      DB_PORT: "{store.testing.port}"
`

// TestLaravelParallelTestsRunAgainstAPrivateServer runs a Laravel-style
// parallel test run in a linked worktree: every worker reaches its own
// _test_<token> database through the port the worktree's .env.testing
// names, the private server treemand starts on the first connection
// serves them all, and the shared server never holds a copy.
func TestLaravelParallelTestsRunAgainstAPrivateServer(t *testing.T) {
	harness.SkipIfNoDocker(t)
	for _, bin := range []string{"php", "composer", "git"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	t.Cleanup(harness.ComposeUp(t, harness.MustAbs(".")))
	harness.WaitForReady(t, "mysql:13396", 60*time.Second, func() error {
		c, err := net.DialTimeout("tcp", "127.0.0.1:13396", time.Second)
		if err != nil {
			return err
		}
		return c.Close()
	})
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "treeman.db"))
	t.Cleanup(removePrivateServers)

	repo := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("", "init", "-q", "-b", "main", repo)
	copyTree(t, "fixtures", repo)
	write(t, filepath.Join(repo, ".treeman.yaml"), privateConfig)
	write(t, filepath.Join(repo, ".env.testing"), "DB_DATABASE=app\nDB_HOST=localhost\nDB_PORT=3306\n")
	write(t, filepath.Join(repo, ".gitignore"), "vendor/\ncomposer.lock\n")
	git(repo, "add", "-A")
	git(repo, "commit", "-q", "-m", "init")
	cmd := exec.Command("composer", "install", "--no-interaction", "--prefer-dist", "--quiet")
	cmd.Dir = repo
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("composer install: %v", err)
	}

	ctx := context.Background()
	dbPath, err := store.DefaultDBPath()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	state := daemon.NewState(ctx, st, config.DefaultLifecycleSlots)
	t.Cleanup(func() { _ = state.ClosePrivateServers(context.Background()) })
	env := map[string]string{"PATH": os.Getenv("PATH")}

	wt := filepath.Join(repo, ".worktrees", "feature")
	git(repo, "worktree", "add", "-q", "-b", "feature", wt)
	if err := daemon.SetUpWorktree(ctx, state, repo, wt, env, false); err != nil {
		t.Fatalf("set up the worktree: %v", err)
	}

	counts := make([]string, privateWorkers)
	errs := make([]error, privateWorkers)
	var wg sync.WaitGroup
	for i := range privateWorkers {
		wg.Go(func() {
			run := exec.Command("php", "paratest.php")
			run.Dir = wt
			run.Env = append(os.Environ(), "TEST_TOKEN="+strconv.Itoa(i+1))
			out, err := run.CombinedOutput()
			counts[i], errs[i] = strings.TrimSpace(string(out)), err
		})
	}
	wg.Wait()
	for i := range privateWorkers {
		if errs[i] != nil || counts[i] != "1" {
			t.Errorf("worker %d: %v: %s; want its own database holding its one row", i+1, errs[i], counts[i])
		}
	}

	shared, err := sql.Open("mysql", "root:rootpw@tcp(127.0.0.1:13396)/")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	var n int
	if err := shared.QueryRow(`SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME LIKE 'tm\_lvp\_%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("the shared server holds %d of the private store's databases; want none", n)
	}
	if err := daemon.TeardownWorktree(ctx, state, repo, wt, true, env); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if names, err := ephemeral.Containers(ctx, "docker"); err != nil || len(names) != 0 {
		t.Fatalf("private servers after the teardown: %v (err %v)", names, err)
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(fmt.Errorf("write %s: %w", path, err))
	}
}

func removePrivateServers() {
	names, _ := ephemeral.Containers(context.Background(), "docker")
	for _, n := range names {
		_ = exec.Command("docker", "rm", "-f", n).Run()
	}
	if root, err := ephemeral.Root(); err == nil {
		_ = os.RemoveAll(root)
	}
}
