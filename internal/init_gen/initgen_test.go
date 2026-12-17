package init_gen

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/s3"
	enginepkg "github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/migrations/framework"
	"github.com/stubbedev/treeman/internal/schema"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/template"
)

func renderDetected(dir string) string {
	return RenderTemplate(dir, framework.DefaultRegistry().DetectAll(dir))
}

const globalCustomFramework = "frameworks:\n  sequel:\n    markers: [Rakefile]\n    engine_hint: mysql\n    migrate_run: bundle exec rake db:migrate\n"

func TestScaffoldRegistryDetectsGlobalCustomFramework(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	writeFile(t, filepath.Join(cfgHome, "treeman", "config.yaml"), globalCustomFramework)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Rakefile"), "task :default\n")

	reg, err := ScaffoldRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if got := framework.Names(reg.DetectAll(dir)); !slices.Equal(got, []string{"sequel"}) {
		t.Errorf("detected %v, want [sequel]", got)
	}
}

func TestScaffoldRegistrySurfacesGlobalConfigError(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	writeFile(t, filepath.Join(cfgHome, "treeman", "config.yaml"), "frameworks: [\n")

	if _, err := ScaffoldRegistry(); err == nil {
		t.Fatal("ScaffoldRegistry must fail on an unparsable global config")
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRenderTemplateContainsModeline(t *testing.T) {
	dir := t.TempDir()
	body := renderDetected(dir)
	if !strings.Contains(body, "$schema="+schema.URL) {
		t.Errorf("missing schema modeline:\n%s", body)
	}
	if !strings.Contains(body, "worktrees:") {
		t.Errorf("missing worktrees block:\n%s", body)
	}
}

func TestRenderTemplateCommentsServicesExample(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "artisan"), "#!/usr/bin/env php\n")
	writeFile(t, filepath.Join(dir, "composer.json"), "{}\n")
	body := renderDetected(dir)
	want := "# services:\n#   web:\n#     run: php artisan serve --port=$PORT\n#     port: web"
	if !strings.Contains(body, want) {
		t.Errorf("template missing commented-out services example:\n%s", body)
	}
	var cfg config.Config
	if err := yaml.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatalf("rendered template does not decode as config.Config: %v\n%s", err, body)
	}
	if len(cfg.Services) != 0 {
		t.Errorf("services example must stay commented out, got %+v", cfg.Services)
	}
}

func TestRenderTemplateEmitsFilesMap(t *testing.T) {
	dir := t.TempDir()
	body := renderDetected(dir)
	if strings.Contains(body, "copies:") || strings.Contains(body, "patches:") {
		t.Fatalf("rendered template still uses removed keys:\n%s", body)
	}
	var cfg config.Config
	if err := yaml.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatalf("rendered template does not decode as config.Config: %v\n%s", err, body)
	}
	if rule, ok := cfg.Files[".env"]; !ok || rule.Mode != config.FileCopy {
		t.Fatalf("files[.env] = %+v (present %v), want copy", rule, ok)
	}
}

func TestRenderGlobalTemplateScopeAndParse(t *testing.T) {
	body := RenderGlobalTemplate()

	// Parses as a full config.Config (global keys are a valid subset).
	var cfg config.Config
	if err := yaml.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatalf("global template does not parse as config.Config: %v\n%s", err, body)
	}

	// Contains global-scoped blocks.
	for _, k := range []string{"daemon:", "snapshots:", "logs:", "auto_fetch:", "notifications:"} {
		if !strings.Contains(body, k) {
			t.Errorf("global template missing %q:\n%s", k, body)
		}
	}
	// Omits repo-only blocks.
	for _, k := range []string{"stores:", "files:", "hooks:", "main_worktree:", "env_sources:"} {
		if strings.Contains(body, k) {
			t.Errorf("global template should not contain repo-only %q:\n%s", k, body)
		}
	}
	// Sanity: scalars parsed as their YAML types, not strings.
	if cfg.Daemon.LogLevel != "info" {
		t.Errorf("daemon.log_level = %q, want info", cfg.Daemon.LogLevel)
	}
	if cfg.Daemon.LifecycleSlots != config.DefaultLifecycleSlots {
		t.Errorf("daemon.lifecycle_slots = %d, want %d", cfg.Daemon.LifecycleSlots, config.DefaultLifecycleSlots)
	}
	if cfg.AutoFetch.Enabled == nil || !*cfg.AutoFetch.Enabled {
		t.Errorf("auto_fetch.enabled should parse as bool true")
	}
}

func TestWriteGlobalYAMLRefusesOverwriteWithoutForce(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, created, _, err := WriteGlobalYAML(false); err != nil || !created {
		t.Fatalf("first WriteGlobalYAML: created=%v err=%v", created, err)
	}
	if _, _, _, err := WriteGlobalYAML(false); err == nil {
		t.Errorf("expected error overwriting existing global config without force")
	}
}

func TestRenderTemplateEmitsGroupForGoMod(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module foo\n"), 0o644)
	body := renderDetected(dir)
	if !strings.Contains(body, "go mod download") {
		t.Errorf("missing go mod download hook:\n%s", body)
	}
}

func TestRenderTemplateEmitsNpmGroup(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte("{}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte("{}\n"), 0o644)
	body := renderDetected(dir)
	if !strings.Contains(body, "npm ci") {
		t.Errorf("missing npm ci hook:\n%s", body)
	}
}

func TestRenderTemplateEmitsSetupAndReady(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "package.json"), "{}\n")
	writeFile(t, filepath.Join(dir, "package-lock.json"), "{}\n")
	writeFile(t, filepath.Join(dir, "frontend", "package.json"), "{}\n")
	body := renderDetected(dir)
	for _, want := range []string{"setup:", "hooks:", "ready:", "node:", "node_frontend:"} {
		if !strings.Contains(body, want) {
			t.Errorf("rendered template missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "create-before-engines") || strings.Contains(body, "create-after-engines") {
		t.Errorf("rendered template still uses removed hooks:\n%s", body)
	}
	var cfg config.Config
	if err := yaml.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatalf("rendered template does not decode as config.Config: %v\n%s", err, body)
	}
	if len(cfg.Setup["node"].Run) != 1 || cfg.Setup["node"].Run[0] != "npm ci" {
		t.Errorf("setup.node = %+v", cfg.Setup["node"])
	}
	if cfg.Setup["node_frontend"].Cwd != "frontend" || len(cfg.Setup["node_frontend"].Run) != 1 {
		t.Errorf("setup.node_frontend = %+v", cfg.Setup["node_frontend"])
	}
}

func TestRenderTemplateParsesAsYAML(t *testing.T) {
	dir := t.TempDir()
	body := renderDetected(dir)
	var doc any
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("rendered template is not valid YAML: %v\n%s", err, body)
	}
}

func TestWriteYAMLRefusesOverwriteWithoutForce(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, ".treeman.yaml")
	_ = os.WriteFile(target, []byte("existing\n"), 0o644)
	_, created, _, err := WriteYAML(dir, false, nil)
	if err == nil {
		t.Errorf("WriteYAML(force=false) should error when file exists (created=%v)", created)
	}
}

func TestWriteYAMLOverwritesWithForce(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, ".treeman.yaml")
	_ = os.WriteFile(target, []byte("existing\n"), 0o644)
	_, created, body, err := WriteYAML(dir, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Error("created=true when overwriting existing file")
	}
	if body == "existing\n" {
		t.Error("file not overwritten")
	}
}

// TestRenderTemplateLaravelEndToEnd is the integration check for the
// collapsed declarative schema: against a minimal Laravel-shaped fixture
// (artisan marker + composer.json + database/migrations dir), the scaffold
// should emit a top-level `migrate:` block on the db, an `inputs:` list
// covering both migration globs and the lockfile, and no `framework:`,
// `migrations:`, or `watcher:` blocks.
//
//nolint:cyclop,gocognit // end-to-end scaffolding test: many small assertions on one fixture is exactly the shape this needs; splitting would just spread the same conditions across helper functions
func TestRenderTemplateLaravelEndToEnd(t *testing.T) {
	dir := t.TempDir()
	must := func(p string, body string) {
		t.Helper()
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must("artisan", "#!/usr/bin/env php\n")
	must("composer.json", `{"name":"acme/app"}`)
	must("composer.lock", `{"_readme": []}`)
	must("database/migrations/2024_01_01_000000_init.php", "<?php\n")

	body := renderDetected(dir)

	var doc map[string]any
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("rendered template is not valid YAML: %v\n%s", err, body)
	}

	files, ok := doc["files"].(map[string]any)
	if !ok {
		t.Fatalf("files: missing or wrong type\n%s", body)
	}
	if files[".env"] != "copy" {
		t.Errorf("files[.env] = %v, want copy", files[".env"])
	}
	envTesting, ok := files[".env.testing"].(map[string]any)
	if !ok {
		t.Fatalf("files[.env.testing] missing or wrong type: %v\n%s", files[".env.testing"], body)
	}
	set, ok := envTesting["set"].(map[string]any)
	if !ok || set["DB_TEST_DATABASE"] != filepath.Base(dir)+"_testing_{slug}" {
		t.Errorf("files[.env.testing].set = %v, want DB_TEST_DATABASE %q", envTesting["set"], filepath.Base(dir)+"_testing_{slug}")
	}

	stores, ok := doc["stores"].(map[string]any)
	if !ok || len(stores) != 1 {
		t.Fatalf("stores: missing, wrong type or not exactly one store\n%s", body)
	}
	db, ok := stores["mysql"].(map[string]any)
	if !ok {
		t.Fatalf("stores.mysql: missing or wrong type\n%s", body)
	}
	if got := db["name"]; got != filepath.Base(dir)+"_testing_{slug}" {
		t.Errorf("name = %v, want <repo>_testing_{slug}", got)
	}
	if got := db["workers"]; got != "auto" {
		t.Errorf("workers = %v, want auto", got)
	}
	if got := db["engine"]; got != "mysql" {
		t.Errorf("engine = %v, want mysql", got)
	}
	if _, has := db["migrations"]; has {
		t.Errorf("stores.mysql.migrations should not exist after collapse refactor; got %v", db["migrations"])
	}
	if _, has := doc["watcher"]; has {
		t.Errorf("top-level watcher: block should not exist after collapse refactor; got %v", doc["watcher"])
	}

	migrate, ok := db["migrate"].(map[string]any)
	if !ok {
		t.Fatalf("stores.mysql.migrate: missing or wrong type\n%s", body)
	}
	if got := migrate["run"]; got != "php artisan migrate --force" {
		t.Errorf("migrate.run = %v, want laravel default", got)
	}
	env, ok := migrate["env"].(map[string]any)
	if !ok {
		t.Fatalf("migrate.env: missing or wrong type\n%s", body)
	}
	if got := env["DB_DATABASE"]; got != "{name}" {
		t.Errorf("migrate.env.DB_DATABASE = %v, want {name}", got)
	}
	if got := env["DB_TEST_DATABASE"]; got != "{name}" {
		t.Errorf("migrate.env.DB_TEST_DATABASE = %v, want {name}", got)
	}

	// Laravel has a step-based rollback CLI, so a rollback block must be
	// scaffolded referencing the injected step-count env var.
	rollback, ok := db["rollback"].(map[string]any)
	if !ok {
		t.Fatalf("stores.mysql.rollback: missing or wrong type\n%s", body)
	}
	if got := rollback["run"]; got != "php artisan migrate:rollback --force --step=$TREEMAN_ROLLBACK_STEPS" {
		t.Errorf("rollback.run = %v, want laravel rollback default", got)
	}
	rbEnv, ok := rollback["env"].(map[string]any)
	if !ok {
		t.Fatalf("rollback.env: missing or wrong type\n%s", body)
	}
	if got := rbEnv["DB_DATABASE"]; got != "{name}" {
		t.Errorf("rollback.env.DB_DATABASE = %v, want {name}", got)
	}

	// Round-trip through the real config loader: the scaffolded rollback
	// block must bind to StoreConfig.Rollback, not just be loose YAML.
	var cfg config.Config
	if err := yaml.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatalf("scaffolded yaml fails to load as config: %v\n%s", err, body)
	}
	bound, ok := cfg.Stores["mysql"]
	if !ok || bound.Rollback == nil {
		t.Fatalf("StoreConfig.Rollback not populated from scaffold\n%s", body)
	}
	if bound.Rollback.Run != "php artisan migrate:rollback --force --step=$TREEMAN_ROLLBACK_STEPS" {
		t.Errorf("bound Rollback.Run = %q", bound.Rollback.Run)
	}
	if bound.Workers == nil || !bound.Workers.Count.Auto || bound.Workers.Name != config.DefaultWorkersName {
		t.Errorf("bound Workers = %+v, want auto with the default name", bound.Workers)
	}
	if got := config.LockfileGlobs(bound.Inputs); len(got) != 1 {
		t.Errorf("lockfile globs bound from scaffold = %v, want only composer.lock", got)
	} else if _, ok := got["composer.lock"]; !ok {
		t.Errorf("lockfile globs bound from scaffold = %v, want composer.lock", got)
	}

	inputs, ok := db["inputs"].([]any)
	if !ok || len(inputs) == 0 {
		t.Fatalf("stores.mysql.inputs: missing or empty\n%s", body)
	}
	type entry struct{ label string }
	wantInputs := map[string]entry{
		"database/migrations/**/*.php":               {label: "migrations"},
		"app/Modules/*/Database/Migrations/**/*.php": {label: "migrations"},
		"app/Modules/*/Database/migrations/**/*.php": {label: "migrations"},
		"Modules/*/Database/Migrations/**/*.php":     {label: "migrations"},
		"Modules/*/Database/migrations/**/*.php":     {label: "migrations"},
		"composer.lock":                              {label: "lockfile"},
	}
	gotInputs := map[string]entry{}
	for _, in := range inputs {
		m, _ := in.(map[string]any)
		g, _ := m["glob"].(string)
		lbl, _ := m["label"].(string)
		gotInputs[g] = entry{label: lbl}
	}
	// Scaffolded YAML must not carry a `hash:` field anymore (filename
	// mode removed; all inputs are content-hashed). A single raw-body
	// substring check covers every input at once.
	if strings.Contains(body, "hash:") {
		t.Errorf("scaffolded yaml leaks a `hash:` field; expected none:\n%s", body)
	}
	for g, want := range wantInputs {
		got, ok := gotInputs[g]
		if !ok {
			t.Errorf("inputs[%q]: missing", g)
			continue
		}
		if got != want {
			t.Errorf("inputs[%q] = %+v, want %+v", g, got, want)
		}
	}
}

// TestRenderTemplateNoRollbackForFrameworkWithoutStepDown verifies that
// a framework lacking a clean step-based rollback CLI (Prisma — forward-
// only `migrate deploy`, no relative down) scaffolds NO rollback block,
// so those projects fall back to cold rebuild on an edited migration.
func TestRenderTemplateNoRollbackForFrameworkWithoutStepDown(t *testing.T) {
	dir := t.TempDir()
	must := func(p, body string) {
		t.Helper()
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must("prisma/schema.prisma", "generator client {}\n")
	must("package-lock.json", `{"name":"acme"}`)
	must("prisma/migrations/20240101000000_init/migration.sql", "CREATE TABLE t (id INT);\n")

	body := renderDetected(dir)
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("rendered template is not valid YAML: %v\n%s", err, body)
	}
	stores, ok := doc["stores"].(map[string]any)
	if !ok || len(stores) == 0 {
		t.Fatalf("stores: missing\n%s", body)
	}
	db, ok := stores["mysql"].(map[string]any)
	if !ok {
		t.Fatalf("stores.mysql: missing\n%s", body)
	}
	if _, has := db["rollback"]; has {
		t.Errorf("prisma must NOT scaffold a rollback block; got %v", db["rollback"])
	}
	if db["engine"] != "mysql" {
		t.Errorf("the guessed store must say engine: mysql, got %v", db["engine"])
	}
}

func TestDetectJSPkgMgrPrecedence(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte("{}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "yarn.lock"), []byte("\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte("\n"), 0o644)
	// pnpm beats yarn
	if got := detectJSPkgMgr(dir); got != "pnpm" {
		t.Errorf("detectJSPkgMgr = %q, want pnpm", got)
	}
}

// TestAppendEngines pins the `init --engine` block builder (#71):
// minimal valid entries per family, family-level idempotence, alias
// canonicalisation, and rejection of unknown engines.
func TestAppendEngines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".treeman.yaml")
	if err := os.WriteFile(path, []byte("worktrees:\n    root: .worktrees\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := AppendEngines(path, []string{"postgres", "postgresql", "redis"}); err != nil {
		t.Fatalf("AppendEngines: %v", err)
	}
	body, _ := os.ReadFile(path)
	text := string(body)
	for _, want := range []string{"postgres:\n", "engine: postgres", "redis:\n", "engine: redis", "name: ", "workers: auto", "prewarm"} {
		if !strings.Contains(text, want) {
			t.Errorf("scaffold missing %q:\n%s", want, text)
		}
	}
	// postgres + its alias must collapse to ONE entry.
	if strings.Count(text, "engine: postgres") != 1 {
		t.Errorf("postgres alias should canonicalise to one entry:\n%s", text)
	}

	// Idempotent: re-appending changes nothing.
	before, _ := os.ReadFile(path)
	if err := AppendEngines(path, []string{"postgres", "valkey"}); err != nil {
		t.Fatalf("re-append: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Errorf("re-append should be a no-op:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	// Unknown engines are rejected with the known list.
	if err := AppendEngines(path, []string{"oracle"}); err == nil || !strings.Contains(err.Error(), "oracle") {
		t.Errorf("unknown engine should be rejected, got %v", err)
	}
}

// TestEveryEngineScaffoldValidates runs `init --engine` for every
// engine in a repo with a short and with a long, bucket-hostile name:
// each scaffold must load and validate, and an S3 store's name must
// render a valid bucket even for the longest slug.
func TestEveryEngineScaffoldValidates(t *testing.T) {
	longestSlug := template.FromSlug(slug.Slug{Value: strings.Repeat("a", slug.MaxLen-9) + "_0123abcd"}, slug.DefaultRedisDBRange())
	for _, repo := range []string{"ab", "My_Very.Long--Repository Name_that_keeps_going_well_past_a_bucket_name"} {
		for _, eng := range enginepkg.Known {
			t.Run(repo+"/"+eng, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), repo)
				path := filepath.Join(dir, ".treeman.yaml")
				writeFile(t, path, "worktrees:\n  root: .worktrees\n")
				if err := AppendEngines(path, []string{eng}); err != nil {
					t.Fatalf("AppendEngines: %v", err)
				}
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				cfg, err := config.Parse(body, path)
				if err != nil {
					t.Fatalf("scaffold does not load: %v\n%s", err, body)
				}
				if err := cfg.Validate(); err != nil {
					t.Fatalf("scaffold does not validate: %v\n%s", err, body)
				}
				fam, _ := enginepkg.Canonical(eng)
				if fam != enginepkg.FamilyS3 {
					return
				}
				bucket, err := template.Render(cfg.Stores[string(fam)].Name, longestSlug)
				if err != nil {
					t.Fatal(err)
				}
				if err := s3.ValidateBucketName(bucket); err != nil {
					t.Fatalf("scaffolded bucket: %v", err)
				}
			})
		}
	}
}

// TestRenderTemplateMultiEngine pins the #70 acceptance criteria: a
// repo whose DATABASE_URL is postgres scaffolds engine: postgres (not
// a mysql guess), and a repo with two hint-bearing frameworks yields
// two stores.
func TestRenderTemplateMultiEngine(t *testing.T) {
	t.Run("DATABASE_URL drives the hintless fallback", func(t *testing.T) {
		dir := t.TempDir()
		// rails' markers without a hint; its EngineHint is "". bin/
		// and config/ are directories; bin/rails is a file within.
		if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"bin/rails", "Gemfile", "config/database.yml"} {
			if err := os.WriteFile(filepath.Join(dir, p), []byte("\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("DATABASE_URL=postgres://localhost/app_dev\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		body := renderDetected(dir)
		if !strings.Contains(body, "engine: postgres") {
			t.Errorf("DATABASE_URL=postgres should scaffold postgres:\n%s", body)
		}
		if strings.Contains(body, "engine: mysql") {
			t.Errorf("hintless framework + postgres env must not guess mysql:\n%s", body)
		}
		if !strings.Contains(body, "DATABASE_URL") {
			t.Errorf("inferred engine should carry the provenance comment:\n%s", body)
		}
	})

	t.Run("two hint-bearing frameworks yield two entries", func(t *testing.T) {
		dir := t.TempDir()
		two := []framework.Spec{
			{Name: "laravel", EngineHint: "mysql", MigrateRun: "php artisan migrate --force"},
			{Name: "alembic", EngineHint: "postgres", MigrateRun: "alembic upgrade head"},
		}
		body := RenderTemplate(dir, two)
		cfg, err := config.Parse([]byte(body), "scaffold")
		if err != nil {
			t.Fatalf("scaffold does not load: %v\n%s", err, body)
		}
		if got := cfg.StoreIDs(); !slices.Equal(got, []string{"mysql", "postgres"}) {
			t.Errorf("two hint-bearing frameworks should yield stores mysql and postgres, got %v:\n%s", got, body)
		}
	})

	// #74: a custom frameworks: entry carrying migrate/rollback
	// commands (mapped onto the Spec by RegistryFor) must scaffold a
	// runnable migrate: block and the optional rollback: block — not
	// a hand-written stub.
	t.Run("custom framework entry scaffolds its migrate + rollback commands", func(t *testing.T) {
		dir := t.TempDir()
		custom := framework.RegistryFor(&config.Config{
			Frameworks: map[string]config.CustomFramework{
				"sequel": {
					Markers:     []string{"Rakefile"},
					EngineHint:  "mysql",
					MigrateRun:  "bundle exec rake db:migrate",
					MigrateEnv:  map[string]string{"DB_NAME": "{name}"},
					RollbackRun: "bundle exec rake db:rollback STEP=$TREEMAN_ROLLBACK_STEPS",
				},
			},
		})
		detected := custom.DetectAll(dir)
		if len(detected) != 0 {
			t.Fatalf("custom spec must not detect before its marker exists, got %d", len(detected))
		}
		if err := os.WriteFile(filepath.Join(dir, "Rakefile"), []byte("task :default\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		detected = custom.DetectAll(dir)
		if len(detected) != 1 {
			t.Fatalf("custom spec with marker present should detect, got %d", len(detected))
		}
		body := RenderTemplate(dir, detected)
		for _, want := range []string{
			"run: bundle exec rake db:migrate",
			"DB_NAME: '{name}'",
			"run: bundle exec rake db:rollback STEP=$TREEMAN_ROLLBACK_STEPS",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("scaffold missing %q:\n%s", want, body)
			}
		}
		// And the result must load as a valid config.
		if err := os.WriteFile(filepath.Join(dir, ".treeman.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := config.LoadLayered(dir); err != nil {
			t.Errorf("scaffold should load: %v\n%s", err, body)
		}
	})
}

func TestScaffoldTemplatesUseOnlyCurrentConfigKeys(t *testing.T) {
	oldKeys := []string{
		"databases:", "name_template:", "key_prefix:", "branch_scoped:", "ephemeral_server:",
		"test_clones:", "create-before-engines:", "create-after-engines:",
		"delete-before-engines:", "delete-after-engines:", "reset-after-engines:",
		"file-change:", "patches:", "links:", "copies:",
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "artisan"), "#!/usr/bin/env php\n")
	writeFile(t, filepath.Join(dir, "composer.json"), "{}\n")
	writeFile(t, filepath.Join(dir, "package.json"), "{}\n")
	writeFile(t, filepath.Join(dir, "package-lock.json"), "{}\n")
	body := renderDetected(dir)
	for _, oldKey := range oldKeys {
		if strings.Contains(body, oldKey) {
			t.Errorf("repo scaffold still emits old key %q:\n%s", oldKey, body)
		}
		var cfg config.Config
		if err := yaml.Unmarshal([]byte(body), &cfg); err != nil {
			t.Fatalf("repo scaffold parses: %v\n%s", err, body)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("repo scaffold validates: %v\n%s", err, body)
		}
	}
	global := RenderGlobalTemplate()
	for _, oldKey := range oldKeys {
		if strings.Contains(global, oldKey) {
			t.Errorf("global scaffold still mentions old key %q:\n%s", oldKey, global)
		}
	}
	for _, want := range []string{"files:", "setup:", "stores, files, setup, hooks"} {
		if want == "files:" || want == "setup:" {
			if !strings.Contains(body, want) {
				t.Errorf("repo scaffold missing %q:\n%s", want, body)
			}
			continue
		}
		if !strings.Contains(global, want) {
			t.Errorf("global scaffold missing %q:\n%s", want, global)
		}
	}
}
