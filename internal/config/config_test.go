package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/slug"
)

func writeTmp(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".treeman.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLoadedConfigsKeepTheirOwnRedisDBRange(t *testing.T) {
	low := writeTmp(t, `
connections:
  redis:
    url: redis://localhost:6379/0
    db_min: 0
    db_max: 0
`)
	high := writeTmp(t, `
connections:
  redis:
    url: redis://localhost:6379/0
    db_min: 15
`)
	lowCfg, err := LoadLayered(low)
	if err != nil {
		t.Fatal(err)
	}
	highCfg, err := LoadLayered(high)
	if err != nil {
		t.Fatal(err)
	}
	wantLow, err := slug.NewRedisDBRange(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantHigh, err := slug.NewRedisDBRange(15, 15)
	if err != nil {
		t.Fatal(err)
	}
	if got := lowCfg.RedisDBRange(); got != wantLow {
		t.Errorf("low repo window: got %+v, want %+v", got, wantLow)
	}
	if got := highCfg.RedisDBRange(); got != wantHigh {
		t.Errorf("high repo window: got %+v, want %+v", got, wantHigh)
	}
}

func TestSetupStepSingleStringRun(t *testing.T) {
	// `run: "..."` decodes to []string{"..."} so callers don't need
	// to branch on shape.
	d := writeTmp(t, `
setup:
  composer:
    run: "composer install"
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := cfg.Setup["composer"]
	if !ok {
		t.Fatalf("setup.composer missing: %#v", cfg.Setup)
	}
	if len(a.Run) != 1 || a.Run[0] != "composer install" {
		t.Errorf("unexpected: %#v", a)
	}
}

func TestSetupStepListRun(t *testing.T) {
	d := writeTmp(t, `
setup:
  node:
    run:
      - "npm install"
      - "npm run build"
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Setup["node"]
	if len(a.Run) != 2 || a.Run[0] != "npm install" || a.Run[1] != "npm run build" {
		t.Errorf("unexpected: %#v", a)
	}
}

func TestZeroRetentionKeepsItsDocumentedMeaning(t *testing.T) {
	global := func(body string) Config {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", dir)
		t.Setenv("TREEMAN_CONFIG", "")
		if err := os.MkdirAll(filepath.Join(dir, "treeman"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "treeman", "config.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadGlobal()
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	zero := global("logs:\n  keep_days: 0\nsnapshots:\n  cap_per_repo: 0\n")
	if got := zero.Logs.ResolvedKeepDays(); got != 0 {
		t.Errorf("logs.keep_days: 0 resolved to %d, want 0 (keep forever)", got)
	}
	if got := zero.Snapshots.ResolvedCapPerRepo(); got != 0 {
		t.Errorf("snapshots.cap_per_repo: 0 resolved to %d, want 0 (no inline cap)", got)
	}

	unset := global("daemon:\n  log_level: info\n")
	if got := unset.Logs.ResolvedKeepDays(); got != DefaultLogKeepDays {
		t.Errorf("unset logs.keep_days resolved to %d, want %d", got, DefaultLogKeepDays)
	}
	if got := unset.Snapshots.ResolvedCapPerRepo(); got != DefaultSnapshotCapPerRepo {
		t.Errorf("unset snapshots.cap_per_repo resolved to %d, want %d", got, DefaultSnapshotCapPerRepo)
	}
}

func TestStepListRun(t *testing.T) {
	d := writeTmp(t, `
stores:
  sqlite:
    engine: sqlite
    name: "data/app_{slug}.db"
    migrate:
      run:
        - "npm ci"
        - "npx prisma migrate deploy"
      env: { DB_NAME: "{name}" }
    seed:
      run: "npm run seed"
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	db := cfg.Stores["sqlite"]
	if want := "( npm ci ) && ( npx prisma migrate deploy )"; db.Migrate.Run != want {
		t.Errorf("migrate.run = %q, want %q", db.Migrate.Run, want)
	}
	if db.Migrate.Env["DB_NAME"] != "{name}" {
		t.Errorf("migrate.env lost next to a list run: %#v", db.Migrate.Env)
	}
	if db.Seed.Run != "npm run seed" {
		t.Errorf("seed.run = %q, want the single command unchanged", db.Seed.Run)
	}
}

func TestSetupStepGroupLevelCwd(t *testing.T) {
	d := writeTmp(t, `
setup:
  node:
    run:
      - "yarn install"
      - "yarn build"
    cwd: frontend
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Setup["node"]
	if a.Cwd != "frontend" {
		t.Errorf("cwd: %q", a.Cwd)
	}
}

func TestAllTriggersParseAndCarryActions(t *testing.T) {
	d := writeTmp(t, `
setup:
  deps:
    run: "composer install"
hooks:
  ready:
    - run: "warm-cache.sh"
  delete:
    - run: "drain-queues"
  deleted:
    - run: "notify-slack"
  checkout:
    - run: "refresh-test-data"
  reset:
    - run: "flush-query-cache"
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	if deps := cfg.Setup["deps"]; len(deps.Run) != 1 || deps.Run[0] != "composer install" {
		t.Errorf("setup.deps: got %#v, want composer install", deps.Run)
	}
	cases := []struct {
		name   string
		actual []Action
		want   string
	}{
		{"ready", cfg.Hooks.OnReady, "warm-cache.sh"},
		{"delete", cfg.Hooks.OnDelete, "drain-queues"},
		{"deleted", cfg.Hooks.OnDeleted, "notify-slack"},
		{"checkout", cfg.Hooks.OnCheckout, "refresh-test-data"},
		{"reset", cfg.Hooks.OnReset, "flush-query-cache"},
	}
	for _, c := range cases {
		if len(c.actual) != 1 {
			t.Errorf("%s: want 1 action, got %d", c.name, len(c.actual))
			continue
		}
		if len(c.actual[0].Run) != 1 || c.actual[0].Run[0] != c.want {
			t.Errorf("%s: got %#v, want %q", c.name, c.actual[0].Run, c.want)
		}
	}
}

// TestOnFileChangeGlobalWithLabels asserts the global
// hooks.change block parses with the three valid `match:`
// shapes: omitted (wildcard), single string, and list.
func TestOnFileChangeGlobalWithLabels(t *testing.T) {
	d := writeTmp(t, `
stores:
  mysql:
    engine: mysql
    name: "app_{slug}"
    inputs:
      - { glob: "db/migrations/**/*.sql", label: migrations }
      - { glob: "db/seeders/**/*.sql",    label: seeders }
  elasticsearch:
    engine: elasticsearch
    name: "app_{slug}_"
    inputs:
      - { glob: "es/mappings/**/*.json", label: es-mappings }
hooks:
  change:
    - run: "echo any change anywhere"               # wildcard
    - match: migrations                              # single label
      run: "echo mysql migration changed"
    - match: [migrations, seeders]                   # list of labels
      run: ["echo any mysql change", "echo step two"]
    - match: es-mappings
      run: "curl -XPOST 'http://es/_reindex'"
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Hooks.OnChange) != 4 {
		t.Fatalf("file-change: want 4 actions, got %d", len(cfg.Hooks.OnChange))
	}
	a := cfg.Hooks.OnChange
	if len(a[0].Match) != 0 {
		t.Errorf("wildcard: want empty Match, got %#v", a[0].Match)
	}
	if !a[0].Matches("anything") || !a[0].Matches("") {
		t.Error("wildcard should match anything")
	}
	if len(a[1].Match) != 1 || a[1].Match[0] != "migrations" {
		t.Errorf("single-string match: %#v", a[1].Match)
	}
	if !a[1].Matches("migrations") || a[1].Matches("seeders") {
		t.Error("single-string match dispatched wrong")
	}
	if len(a[2].Match) != 2 || a[2].Match[0] != "migrations" || a[2].Match[1] != "seeders" {
		t.Errorf("list match: %#v", a[2].Match)
	}
	if !a[2].Matches("migrations") || !a[2].Matches("seeders") || a[2].Matches("es-mappings") {
		t.Error("list match dispatched wrong")
	}
	if !a[3].Matches("es-mappings") {
		t.Error("es-mappings should match")
	}
}

func TestSetupStepContainerSingleStep(t *testing.T) {
	d := writeTmp(t, `
setup:
  composer:
    run: "composer install"
    container: app
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Setup["composer"]
	if a.Container != "app" {
		t.Errorf("Container=%q want app", a.Container)
	}
}

func TestSetupStepContainerRefKeys(t *testing.T) {
	d := writeTmp(t, `
setup:
  composer:
    compose_service: app
    compose_project: myproj
    container_engine: podman
    container_network: backend
    run: "composer install"
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	want := ContainerRef{ComposeService: "app", ComposeProject: "myproj", ContainerEngine: "podman", Network: "backend"}
	if got := cfg.Setup["composer"].ContainerRef; got != want {
		t.Fatalf("ContainerRef = %+v, want %+v", got, want)
	}
}

func TestActionContainerAndComposeServiceExclusive(t *testing.T) {
	var a Action
	err := yaml.Unmarshal([]byte("run: x\ncontainer: a\ncompose_service: b"), &a)
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("want mutual-exclusion error, got %v", err)
	}
}

func TestSetupStepComposeService(t *testing.T) {
	d := writeTmp(t, `
setup:
  composer:
    compose_service: app
    compose_project: myproj
    container_engine: podman
    run:
      - "composer install"
      - "php artisan migrate"
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Setup["composer"]
	if a.ComposeService != "app" || a.ComposeProject != "myproj" || a.ContainerEngine != "podman" {
		t.Errorf("meta: %#v", a)
	}
	if len(a.Run) != 2 {
		t.Errorf("steps: %d", len(a.Run))
	}
}

func TestSetupStepContainerAndComposeServiceMutuallyExclusive(t *testing.T) {
	d := writeTmp(t, `
setup:
  deps:
    container: app
    compose_service: also-app
    run: "boom"
`)
	if _, err := LoadLayered(d); err == nil {
		t.Fatal("want error for combined refs")
	}
}

func TestSetupStepRejectsBareString(t *testing.T) {
	d := writeTmp(t, `
setup:
  deps: "composer install"
`)
	_, err := LoadLayered(d)
	if err == nil {
		t.Fatal("want error rejecting bare-string shorthand")
	}
	if !strings.Contains(err.Error(), "mapping") {
		t.Errorf("error should explain the required mapping shape: %v", err)
	}
}

func TestRealisticLaravelStyleConfig(t *testing.T) {
	// Sanity check: a realistic Laravel-style YAML parses to the
	// expected shape — flat trigger-keyed hooks, patches block,
	// databases with paratest fan-out.
	d := writeTmp(t, `
worktrees:
  root: .worktrees
env_sources: [.env, .env.testing]
files:
  .env: copy
  vendor: link
  .env.testing:
    set:
      DB_TEST_DATABASE: "myapp_testing_{slug}"
stores:
  mysql:
    engine: mysql
    name: "myapp_testing_{slug}"
    workers:
      count: auto
      name: "myapp_testing_{slug}_test_{n}"
setup:
  composer:
    run: "composer install --no-interaction"
  node:
    run: "yarn install --frozen-lockfile"
  frontend:
    run:
      - "yarn install"
      - "yarn build"
    cwd: frontend
hooks:
  ready:
    - run: "warm-cache.sh"
  delete:
    - run: "drain-queues"
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Setup) != 3 {
		t.Errorf("want 3 setup steps, got %d", len(cfg.Setup))
	}
	if len(cfg.Hooks.OnReady) != 1 {
		t.Errorf("want 1 ready action, got %d", len(cfg.Hooks.OnReady))
	}
	if len(cfg.Hooks.OnDelete) != 1 {
		t.Errorf("want 1 delete action, got %d", len(cfg.Hooks.OnDelete))
	}
	if len(cfg.Stores) != 1 || cfg.Stores["mysql"].Engine != "mysql" {
		t.Errorf("stores: %#v", cfg.Stores)
	}
	if w := cfg.Stores["mysql"].Workers; w == nil || !w.Count.Auto {
		t.Error("workers.count should be auto")
	}
	if want := []string{".env"}; !slices.Equal(cfg.CopyPaths(), want) {
		t.Errorf("CopyPaths = %v, want %v", cfg.CopyPaths(), want)
	}
	if want := []string{"vendor"}; !slices.Equal(cfg.LinkPaths(), want) {
		t.Errorf("LinkPaths = %v, want %v", cfg.LinkPaths(), want)
	}
	if rules := cfg.PatchRules(); len(rules) != 1 || rules[0].File != ".env.testing" {
		t.Errorf("PatchRules: %#v", rules)
	}
	a := cfg.Setup["frontend"]
	if a.Cwd != "frontend" || len(a.Run) != 2 {
		t.Errorf("frontend step: %#v", a)
	}
}

func TestSetupStepNameMustMatchIDPattern(t *testing.T) {
	d := writeTmp(t, `
setup:
  "bad name":
    run: "echo hi"
`)
	_, err := LoadLayered(d)
	if err == nil || !strings.Contains(err.Error(), "setup.bad name") {
		t.Fatalf("want invalid setup step name error, got %v", err)
	}
}

func TestSetupStepMarshalsBackToItsMappingShape(t *testing.T) {
	var step SetupStep
	if err := yaml.Unmarshal(
		[]byte("run: [composer install, composer dump-autoload]\ncwd: app\ncontinue_on_error: true\n"),
		&step,
	); err != nil {
		t.Fatal(err)
	}
	out, err := yaml.Marshal(step)
	if err != nil {
		t.Fatal(err)
	}
	var back SetupStep
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatalf("re-decode %s: %v", out, err)
	}
	if !slices.Equal(back.Run, step.Run) || back.Cwd != step.Cwd || back.ContinueOnError != step.ContinueOnError {
		t.Fatalf("round trip = %+v, want %+v\n%s", back, step, out)
	}
}

func TestParsePortSpecMain(t *testing.T) {
	cfg, err := Parse([]byte(`
ports:
  web:
    range: [8001, 8100]
    main: 8000
  ws: [6001, 6100]
`), "c.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Ports["web"].Main; got != 8000 {
		t.Errorf("web main = %d, want 8000", got)
	}
	if got := cfg.Ports["ws"].Main; got != 0 {
		t.Errorf("ws main = %d, want 0", got)
	}
	_, err = Parse([]byte("ports:\n  web: {range: [8001, 8100], main: 0}\n"), "c.yaml")
	if err == nil || !strings.Contains(err.Error(), "main must be a non-zero port") {
		t.Errorf("main: 0 error = %v, want non-zero rejection", err)
	}
}

func TestSetupStepInputsAndOutputsRoundTrip(t *testing.T) {
	d := writeTmp(t, `
setup:
  node:
    run: "pnpm install"
    inputs: [package.json, pnpm-lock.yaml]
    outputs: [node_modules, frontend/node_modules]
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	step := cfg.Setup["node"]
	if !slices.Equal(step.Inputs, []string{"package.json", "pnpm-lock.yaml"}) {
		t.Fatalf("inputs = %v", step.Inputs)
	}
	if !slices.Equal(step.Outputs, []string{"node_modules", "frontend/node_modules"}) {
		t.Fatalf("outputs = %v", step.Outputs)
	}
	out, err := yaml.Marshal(step)
	if err != nil {
		t.Fatal(err)
	}
	var back SetupStep
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatalf("re-decode %s: %v", out, err)
	}
	if !slices.Equal(back.Inputs, step.Inputs) || !slices.Equal(back.Outputs, step.Outputs) ||
		!slices.Equal(back.Run, step.Run) {
		t.Fatalf("round trip = %+v, want %+v", back, step)
	}
}

func TestSetupStepAllowsOutputsWithoutInputs(t *testing.T) {
	d := writeTmp(t, `
setup:
  assets:
    run: "pnpm build:icons"
    outputs: [public/build]
`)
	cfg, err := LoadLayered(d)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Setup["assets"].Outputs; !slices.Equal(got, []string{"public/build"}) {
		t.Fatalf("outputs = %v", got)
	}
}

func TestSetupStepRejectsPathsOutsideTheWorktree(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"absolute input", "setup:\n  deps:\n    run: x\n    inputs: [/etc/passwd]\n", "must be a relative path"},
		{"escaping input", "setup:\n  deps:\n    run: x\n    inputs: [../outside]\n    outputs: [vendor]\n", "must not escape the worktree"},
		{"absolute output", "setup:\n  deps:\n    run: x\n    inputs: [composer.lock]\n    outputs: [/tmp/vendor]\n", "must be a relative path"},
		{"escaping output", "setup:\n  deps:\n    run: x\n    inputs: [composer.lock]\n    outputs: [../vendor]\n", "must not escape the worktree"},
		{"glob output", "setup:\n  deps:\n    run: x\n    inputs: [composer.lock]\n    outputs: [vendor/*]\n", "literal path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadLayered(writeTmp(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}
