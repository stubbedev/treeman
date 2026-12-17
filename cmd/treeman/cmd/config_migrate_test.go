package cmd

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
)

func runConfigMigrateCommand(t *testing.T, args ...string) (capturedOutput, error) {
	t.Helper()
	c := newCapturedOutput(t, ui.ModeHuman)
	err := ConfigCmd().Run(c.ctx, append([]string{"config", "migrate"}, args...))
	return c, err
}

func setupMigrateEnv(t *testing.T) string {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("TREEMAN_CONFIG", "")
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "treeman.db"))
	return xdg
}

var migrateTestOldRepo = `# repo config
worktrees:
  root: .worktrees
  links: [vendor]
  copies: [.env]
ports:
  web: [8000, 8099]
databases:
  # main app
  - engine: mysql
    name_template: app_{slug}
    test_clones:
      clones: auto
      name_template: app_{slug}_test_{n}
patches:
  - file: .env
    format: dotenv
    set:
      DB_DATABASE: "app_{slug}"
      APP_URL: "http://localhost:{port_web}"
hooks:
  create-before-engines:
    - run: composer install --no-interaction
  create-after-engines:
    - run: php artisan cache:clear
  file-change:
    - match: migrations
      run: echo reload
`

func TestConfigMigrateDefaultAndCheckExitCodes(t *testing.T) {
	repo, _ := newGitRepo(t)
	setupMigrateEnv(t)
	t.Chdir(repo)
	cfgPath := filepath.Join(repo, ".treeman.yaml")
	if err := os.WriteFile(cfgPath, []byte(migrateTestOldRepo), 0o644); err != nil {
		t.Fatal(err)
	}

	c, err := runConfigMigrateCommand(t)
	if err != nil {
		t.Fatalf("default migrate: %v\nstderr:\n%s", err, c.stderr.String())
	}
	if !strings.Contains(c.stdout.String(), "--- a/.treeman.yaml") ||
		!strings.Contains(c.stdout.String(), "+++ b/.treeman.yaml") ||
		!strings.Contains(c.stdout.String(), "@@") ||
		!strings.Contains(c.stdout.String(), "-databases:") ||
		!strings.Contains(c.stdout.String(), "+stores:") {
		t.Errorf("stdout is not a unified diff of the changes:\n%s", c.stdout.String())
	}
	body, _ := os.ReadFile(cfgPath)
	if string(body) != migrateTestOldRepo {
		t.Errorf("default migrate modified the file:\n%s", body)
	}

	c, err = runConfigMigrateCommand(t, "--check")
	if err == nil {
		t.Fatalf("--check with changes must fail\nstdout:\n%s", c.stdout.String())
	}
	if code := cli_err.ExitCode(err); code != cli_err.ExitFailure {
		t.Errorf("--check exit code = %d, want %d (%v)", code, cli_err.ExitFailure, err)
	}
	if !strings.Contains(c.stdout.String(), "--- a/.treeman.yaml") {
		t.Errorf("--check should still print the diff:\n%s", c.stdout.String())
	}
	body, _ = os.ReadFile(cfgPath)
	if string(body) != migrateTestOldRepo {
		t.Errorf("--check modified the file:\n%s", body)
	}

	c, err = runConfigMigrateCommand(t, "--write", "--check")
	if err == nil || cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
		t.Errorf("--write --check: err=%v code=%d, want usage error %d", err, cli_err.ExitCode(err), cli_err.KindUsage.ExitCode())
	}
	if c.stdout.Len() != 0 {
		t.Errorf("usage error wrote stdout: %s", c.stdout.String())
	}
}

//nolint:cyclop // end-to-end write test with atomicity, content, history and idempotence assertions
func TestConfigMigrateWriteIsAtomicAndRecordedInHistory(t *testing.T) {
	repo, _ := newGitRepo(t)
	setupMigrateEnv(t)
	t.Chdir(repo)
	cfgPath := filepath.Join(repo, ".treeman.yaml")
	if err := os.WriteFile(cfgPath, []byte(migrateTestOldRepo), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(cfgPath)
	beforeInode := fi.ModTime()

	c, err := runConfigMigrateCommand(t, "--write")
	if err != nil {
		t.Fatalf("--write: %v\nstderr:\n%s", err, c.stderr.String())
	}
	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(body)
	for _, want := range []string{
		"# repo config", "stores:", "  app:", "files:",
		"vendor: link", ".env:", "copy: true", "format: dotenv",
		"setup:", "composer:", "hooks:", "ready:", "change:",
		`DB_DATABASE: "{store.app.name}"`, `APP_URL: "http://localhost:{port.web}"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("migrated config missing %q:\n%s", want, got)
		}
	}
	for _, banned := range []string{"databases:", "patches:", "name_template:", "create-before-engines:", "file-change:"} {
		if strings.Contains(got, banned) {
			t.Errorf("migrated config still contains %q:\n%s", banned, got)
		}
	}
	if after, _ := os.Stat(cfgPath); after.ModTime().Before(beforeInode) {
		t.Errorf("unexpected mtime regression")
	}
	entries, err := os.ReadDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") || strings.Contains(e.Name(), ".bak") {
			t.Errorf("atomic write left %s behind", e.Name())
		}
	}

	ctx := context.Background()
	st, err := store.Open(ctx, os.Getenv("TREEMAN_DB_PATH"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoRoot, err := resolveRepo()
	if err != nil {
		t.Fatal(err)
	}
	gens, err := st.ListConfigGenerations(ctx, repoRoot, filepath.Join(repoRoot, ".treeman.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(gens) != 1 {
		t.Fatalf("generations = %d, want 1", len(gens))
	}
	if string(gens[0].Content) != migrateTestOldRepo {
		t.Errorf("stored generation is not the old content:\n%s", gens[0].Content)
	}

	c, err = runConfigMigrateCommand(t, "--check")
	if err != nil {
		t.Fatalf("--check after --write: %v\nstdout:\n%s\nstderr:\n%s", err, c.stdout.String(), c.stderr.String())
	}
	if c.stdout.Len() != 0 {
		t.Errorf("--check after --write printed a diff:\n%s", c.stdout.String())
	}

	// Running --write again changes nothing and adds no generation.
	c, err = runConfigMigrateCommand(t, "--write")
	if err != nil {
		t.Fatalf("second --write: %v\nstderr:\n%s", err, c.stderr.String())
	}
	gens, err = st.ListConfigGenerations(ctx, repoRoot, filepath.Join(repoRoot, ".treeman.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(gens) != 1 {
		t.Errorf("idempotent --write added generations: %d", len(gens))
	}
}

func TestConfigMigrateDiscoversEveryLayerAndInclude(t *testing.T) {
	repo, _ := newGitRepo(t)
	xdg := setupMigrateEnv(t)
	t.Chdir(repo)
	write := func(rel, body string) string {
		t.Helper()
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	rootPath := write(".treeman.yaml", `include: [shared/dbs.yaml]
worktrees:
  root: .worktrees
main_worktree:
  enabled: true
  databases:
    - name_template: api
patches:
  - file: .env
    set: {DB: "{db:0}"}
`)
	sharedPath := write("shared/dbs.yaml", `databases:
  - engine: mysql
    name_template: api_{slug}
    test_clones: {clones: auto, name_template: "api_{slug}_test_{n}"}
`)
	localPath := write(".treeman.local.yaml", `hooks:
  reset-after-engines:
    - run: echo local
`)
	fragPath := write("services/api/.treeman.yaml", `hooks:
  create-after-engines:
    - run: echo api
`)
	globalPath := filepath.Join(xdg, "treeman", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(globalPath), 0o755); err != nil {
		t.Fatal(err)
	}
	globalOld := `daemon:
  log_level: debug
worktrees:
  links: [node_modules]
`
	if err := os.WriteFile(globalPath, []byte(globalOld), 0o644); err != nil {
		t.Fatal(err)
	}

	c, err := runConfigMigrateCommand(t, "--write")
	if err != nil {
		t.Fatalf("migrate all layers: %v\nstderr:\n%s", err, c.stderr.String())
	}
	for _, tc := range []struct{ path, want string }{
		{rootPath, "files:"},
		{sharedPath, "stores:"},
		{sharedPath, "workers: auto"},
		{sharedPath, "main: api"},
		{localPath, "reset:"},
		{fragPath, "ready:"},
		{globalPath, "files:"},
	} {
		b, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), tc.want) {
			t.Errorf("%s missing %q after migrate:\n%s", tc.path, tc.want, b)
		}
	}
	rootBody, _ := os.ReadFile(rootPath)
	if !strings.Contains(string(rootBody), `DB: "{store.api.name}"`) {
		t.Errorf("root patch did not resolve the store from its include:\n%s", rootBody)
	}
	// The main_worktree overlay in the root updated the store in the included file.
	sharedBody, _ := os.ReadFile(sharedPath)
	if !strings.Contains(string(sharedBody), "main: api") {
		t.Errorf("main_worktree overlay did not reach the included store:\n%s", sharedBody)
	}

	ctx := context.Background()
	st, err := store.Open(ctx, os.Getenv("TREEMAN_DB_PATH"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoRoot, _ := resolveRepo()
	for _, p := range []string{rootPath, sharedPath, localPath, fragPath} {
		gens, err := st.ListConfigGenerations(ctx, repoRoot, p)
		if err != nil {
			t.Fatal(err)
		}
		if len(gens) != 1 {
			t.Errorf("%s: %d generations, want 1", p, len(gens))
		}
	}
	ggens, err := st.ListConfigGenerations(ctx, filepath.Dir(globalPath), globalPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(ggens) != 1 || string(ggens[0].Content) != globalOld {
		t.Errorf("global generations = %+v, want old content once", ggens)
	}
}

func TestConfigMigrateExplicitFiles(t *testing.T) {
	repo, _ := newGitRepo(t)
	setupMigrateEnv(t)
	t.Chdir(repo)
	frag := filepath.Join(repo, "fragment.yaml")
	old := "databases:\n  - engine: mysql\n    name_template: app_{slug}\n"
	if err := os.WriteFile(frag, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	rootPath := filepath.Join(repo, ".treeman.yaml")
	if err := os.WriteFile(rootPath, []byte(migrateTestOldRepo), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := runConfigMigrateCommand(t, "--write", "fragment.yaml")
	if err != nil {
		t.Fatalf("migrate explicit file: %v\nstderr:\n%s", err, c.stderr.String())
	}
	b, _ := os.ReadFile(frag)
	if !strings.Contains(string(b), "stores:") || !strings.Contains(string(b), "name: app_{slug}") {
		t.Errorf("explicit fragment not migrated:\n%s", b)
	}
	rootBody, _ := os.ReadFile(rootPath)
	if string(rootBody) != migrateTestOldRepo {
		t.Errorf("unspecified repo config was changed by an explicit file migration")
	}
	if !strings.Contains(c.stdout.String(), "--- a/fragment.yaml") {
		t.Errorf("diff does not name the explicit file:\n%s", c.stdout.String())
	}
	if strings.Contains(c.stdout.String(), ".treeman.yaml") {
		t.Errorf("diff mentions an unspecified file:\n%s", c.stdout.String())
	}
}

func TestUnifiedDiffHunks(t *testing.T) {
	oldBody := []byte("a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\n")
	newBody := []byte("a\nB\nc\nd\ne\nf\ng\nh\ni\nj\nk\nL\n")
	got := unifiedDiff("x.yaml", oldBody, newBody)
	if !strings.HasPrefix(got, "--- a/x.yaml\n+++ b/x.yaml\n") {
		t.Errorf("headers = %q", got)
	}
	if strings.Count(got, "@@ ") != 2 {
		t.Errorf("want 2 hunks for distant changes, got:\n%s", got)
	}
	for _, want := range []string{"-b\n", "+B\n", "-l\n", "+L\n", " c\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("diff missing %q:\n%s", want, got)
		}
	}
	ins := unifiedDiff("x.yaml", []byte("a\nc\n"), []byte("a\nb\nc\n"))
	for _, want := range []string{" a\n", "+b\n", "-1,2 +1,3"} {
		if !strings.Contains(ins, want) {
			t.Errorf("insertion diff missing %q:\n%s", want, ins)
		}
	}
	if got := unifiedDiff("x.yaml", []byte("same\n"), []byte("same\n")); got != "" {
		t.Errorf("identical bodies produced diff:\n%s", got)
	}
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if slices.Contains(lines, "") {
		t.Errorf("diff contains an empty line:\n%s", got)
	}
}
