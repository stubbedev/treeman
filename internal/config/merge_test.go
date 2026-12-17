package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func isolateLayers(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	return t.TempDir()
}

func writeLayer(t *testing.T, repo, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runKeyedCollectionCase(
	t *testing.T,
	name, base, over, drop, removed string,
	check func(*testing.T, Config),
	entries func(Config) map[string]any,
) {
	t.Helper()
	repo := isolateLayers(t)
	writeLayer(t, repo, ".treeman.yaml", base)
	writeLayer(t, repo, ".treeman.local.yaml", over)
	cfg, err := LoadLayered(repo)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	check(t, cfg)

	writeLayer(t, repo, ".treeman.local.yaml", drop)
	cfg, err = LoadLayered(repo)
	if err != nil {
		t.Fatalf("null deletion: %v", err)
	}
	got := entries(cfg)
	if _, ok := got[removed]; ok {
		t.Errorf("%s.%s survived a null override", name, removed)
	}
	if len(got) != 1 {
		t.Errorf("%s after null deletion = %v, want only the keep entry", name, got)
	}
}

func TestStoresMergePerKeyAndDeleteNulls(t *testing.T) {
	runKeyedCollectionCase(t, "stores", `
stores:
  app:
    engine: mysql
    name: app_{slug}
    dump: seed.sql
    per: branch
  keep:
    engine: mysql
    name: keep_{slug}
`, `
stores:
  app:
    name: local_{slug}
  added:
    engine: mysql
    name: added_{slug}
`, "stores:\n  app: null\n", "app", func(t *testing.T, cfg Config) {
		t.Helper()
		app, ok := cfg.Stores["app"]
		if !ok {
			t.Fatal("stores.app missing")
		}
		if app.Engine != "mysql" || app.Name != "local_{slug}" || app.Per != PerBranch {
			t.Errorf("stores.app = %+v, want engine mysql, name local, per branch", app)
		}
		if len(app.Dump) != 1 || app.Dump[0].Path != "seed.sql" {
			t.Errorf("stores.app.dump = %+v, want seed.sql kept", app.Dump)
		}
		if _, ok := cfg.Stores["keep"]; !ok {
			t.Error("stores.keep missing")
		}
		if _, ok := cfg.Stores["added"]; !ok {
			t.Error("stores.added missing")
		}
	}, func(cfg Config) map[string]any {
		out := make(map[string]any, len(cfg.Stores))
		for k := range cfg.Stores {
			out[k] = struct{}{}
		}
		return out
	})
}

func TestFilesMergePerKeyAndDeleteNulls(t *testing.T) {
	runKeyedCollectionCase(t, "files", `
files:
  .env:
    copy: true
    format: dotenv
    set:
      A: "1"
  .npmrc: link
`, `
files:
  .env:
    set:
      B: "2"
  .cache: copy
`, "files:\n  .env: null\n", ".env", func(t *testing.T, cfg Config) {
		t.Helper()
		env, ok := cfg.Files[".env"]
		if !ok {
			t.Fatal("files[.env] missing")
		}
		if env.Mode != FileCopy || env.Format != "dotenv" {
			t.Errorf("files[.env] = %+v, want copy/dotenv kept", env)
		}
		if env.Set["A"] != "1" || env.Set["B"] != "2" {
			t.Errorf("files[.env].set = %v, want A=1 and B=2", env.Set)
		}
		if cfg.Files[".npmrc"].Mode != FileLink {
			t.Errorf("files[.npmrc] = %+v, want link kept", cfg.Files[".npmrc"])
		}
		if cfg.Files[".cache"].Mode != FileCopy {
			t.Errorf("files[.cache] = %+v, want copy added", cfg.Files[".cache"])
		}
	}, func(cfg Config) map[string]any {
		out := make(map[string]any, len(cfg.Files))
		for k := range cfg.Files {
			out[k] = struct{}{}
		}
		return out
	})
}

func TestSetupMergePerKeyAndDeleteNulls(t *testing.T) {
	runKeyedCollectionCase(t, "setup", `
setup:
  composer:
    run: composer install
    cwd: backend
  lint:
    run: make lint
`, `
setup:
  composer:
    continue_on_error: true
  added:
    run: echo added
`, "setup:\n  composer: null\n", "composer", func(t *testing.T, cfg Config) {
		t.Helper()
		step, ok := cfg.Setup["composer"]
		if !ok {
			t.Fatal("setup.composer missing")
		}
		if len(step.Run) != 1 || step.Run[0] != "composer install" || step.Cwd != "backend" || !step.ContinueOnError {
			t.Errorf("setup.composer = %+v, want run+cwd kept and continue_on_error added", step)
		}
		if _, ok := cfg.Setup["lint"]; !ok {
			t.Error("setup.lint missing")
		}
		if _, ok := cfg.Setup["added"]; !ok {
			t.Error("setup.added missing")
		}
	}, func(cfg Config) map[string]any {
		out := make(map[string]any, len(cfg.Setup))
		for k := range cfg.Setup {
			out[k] = struct{}{}
		}
		return out
	})
}

func TestServicesMergePerKeyAndDeleteNulls(t *testing.T) {
	runKeyedCollectionCase(t, "services", `
ports:
  web: [8000, 8099]
  assets: [3000, 3099]
services:
  web:
    run: server --port=$PORT
    port: web
    env:
      A: "1"
  keep:
    run: assets --port=$PORT
    port: assets
`, `
services:
  web:
    cwd: frontend
  added:
    run: worker
    with: web
`, "services:\n  web: null\n", "web", func(t *testing.T, cfg Config) {
		t.Helper()
		web, ok := cfg.Services["web"]
		if !ok {
			t.Fatal("services.web missing")
		}
		if web.Run != "server --port=$PORT" || web.Port != "web" || web.Cwd != "frontend" || web.Env["A"] != "1" {
			t.Errorf("services.web = %+v, want run/port/env kept and cwd added", web)
		}
		if _, ok := cfg.Services["keep"]; !ok {
			t.Error("services.keep missing")
		}
		if _, ok := cfg.Services["added"]; !ok {
			t.Error("services.added missing")
		}
	}, func(cfg Config) map[string]any {
		out := make(map[string]any, len(cfg.Services))
		for k := range cfg.Services {
			out[k] = struct{}{}
		}
		return out
	})
}

func TestPortsMergePerKeyAndDeleteNulls(t *testing.T) {
	runKeyedCollectionCase(t, "ports", `
ports:
  web:
    range: [8001, 8010]
    main: 8000
  keep: [9000, 9010]
`, `
ports:
  web:
    main: 8050
  added: [7000, 7010]
`, "ports:\n  web: null\n", "web", func(t *testing.T, cfg Config) {
		t.Helper()
		web, ok := cfg.Ports["web"]
		if !ok {
			t.Fatal("ports.web missing")
		}
		if web.Range != (PortRange{Min: 8001, Max: 8010}) || web.Main != 8050 {
			t.Errorf("ports.web = %+v, want range kept and main 8050", web)
		}
		if _, ok := cfg.Ports["keep"]; !ok {
			t.Error("ports.keep missing")
		}
		if _, ok := cfg.Ports["added"]; !ok {
			t.Error("ports.added missing")
		}
	}, func(cfg Config) map[string]any {
		out := make(map[string]any, len(cfg.Ports))
		for k := range cfg.Ports {
			out[k] = struct{}{}
		}
		return out
	})
}

func TestFrameworksMergePerKeyAndDeleteNulls(t *testing.T) {
	runKeyedCollectionCase(t, "frameworks", `
frameworks:
  custom:
    markers: [alembic.ini]
    migration_dirs: [migrations]
    file_pattern: "*.sql"
    engine_hint: mysql
  keep:
    markers: [x]
    migration_dirs: [m]
    file_pattern: "*"
`, `
frameworks:
  custom:
    file_pattern: "V*.sql"
  added:
    markers: [y]
    migration_dirs: [n]
    file_pattern: "*.txt"
`, "frameworks:\n  custom: null\n", "custom", func(t *testing.T, cfg Config) {
		t.Helper()
		custom, ok := cfg.Frameworks["custom"]
		if !ok {
			t.Fatal("frameworks.custom missing")
		}
		if len(custom.Markers) != 1 || custom.Markers[0] != "alembic.ini" ||
			len(custom.MigrationDirs) != 1 || custom.MigrationDirs[0] != "migrations" ||
			custom.FilePattern != "V*.sql" || custom.EngineHint != "mysql" {
			t.Errorf("frameworks.custom = %+v, want markers/dirs/engine kept and pattern overridden", custom)
		}
		if _, ok := cfg.Frameworks["keep"]; !ok {
			t.Error("frameworks.keep missing")
		}
		if _, ok := cfg.Frameworks["added"]; !ok {
			t.Error("frameworks.added missing")
		}
	}, func(cfg Config) map[string]any {
		out := make(map[string]any, len(cfg.Frameworks))
		for k := range cfg.Frameworks {
			out[k] = struct{}{}
		}
		return out
	})
}

func TestMergeYAMLFileReturnsEveryFileRead(t *testing.T) {
	repo := isolateLayers(t)
	frag := filepath.Join(repo, "shared", "dbs.yaml")
	if err := os.MkdirAll(filepath.Dir(frag), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(frag, []byte("debounce_ms: 101\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(repo, ".treeman.yaml")
	if err := os.WriteFile(main, []byte("include: [shared/dbs.yaml]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var cfg Config
	files, err := mergeYAMLFile(&cfg, main)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0] != filepath.Clean(main) || files[1] != filepath.Clean(frag) {
		t.Fatalf("files = %v, want [%s %s]", files, filepath.Clean(main), filepath.Clean(frag))
	}
}

func TestExplicitConfigMergesLastAfterRepoLayers(t *testing.T) {
	for _, loader := range []struct {
		name string
		load func(string, string) (Config, error)
	}{
		{"layered", func(repo, _ string) (Config, error) { return LoadLayered(repo) }},
		{"worktree", LoadLayeredForWorktree},
	} {
		t.Run(loader.name, func(t *testing.T) {
			xdg, repo, wt, explicitDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", xdg)
			t.Setenv("TREEMAN_CONFIG", "")
			writePathConfig(t, filepath.Join(xdg, "treeman", "config.yaml"), "debounce_ms: 111\n")
			writePathConfig(t, filepath.Join(repo, ".treeman.yaml"), `
stores:
  app:
    engine: postgres
    name: repo_{slug}
env_sources: [.env.repo]
`)
			writePathConfig(t, filepath.Join(repo, ".treeman.local.yaml"), `
stores:
  app:
    name: personal_{slug}
env_sources: [.env.personal]
`)
			if loader.name == "worktree" {
				writePathConfig(t, filepath.Join(wt, ".treeman.local.yaml"), "stores:\n  app:\n    name: wt_{slug}\n")
			}
			explicit := filepath.Join(explicitDir, "ci.yaml")
			writePathConfig(t, explicit, `
stores:
  app:
    engine: mysql
    name: ci_{slug}
env_sources: [.env.ci]
`)
			t.Setenv("TREEMAN_CONFIG", explicit)
			cfg, err := loader.load(repo, wt)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.DebounceMs != 111 {
				t.Errorf("debounce_ms = %d, want regular global 111 still read first", cfg.DebounceMs)
			}
			app := cfg.Stores["app"]
			if app.Engine != "mysql" || app.Name != "ci_{slug}" {
				t.Errorf("stores.app = %+v, want the explicit CI store", app)
			}
			if len(cfg.EnvSources) != 1 || cfg.EnvSources[0] != ".env.ci" {
				t.Errorf("env_sources = %v, want the explicit list", cfg.EnvSources)
			}
		})
	}
}

func TestIncludedFragmentUsesIncludingFileScope(t *testing.T) {
	t.Setenv("TREEMAN_CONFIG", "")
	t.Run("global include rejects repo key", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		dir := filepath.Join(xdg, "treeman")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("include: [shared.yaml]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		frag := filepath.Join(dir, "shared.yaml")
		if err := os.WriteFile(frag, []byte("stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadGlobal()
		if err == nil || !containsAll(err.Error(), frag, `key "stores" belongs in the repo config, not the global config`) {
			t.Fatalf("error = %v, want the global include scope rejection", err)
		}
	})
	t.Run("repo include rejects global key", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		repo := t.TempDir()
		if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte("include: [shared.yaml]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		frag := filepath.Join(repo, "shared.yaml")
		if err := os.WriteFile(frag, []byte("daemon:\n  log_level: debug\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadLayered(repo)
		if err == nil || !containsAll(err.Error(), frag, `key "daemon" belongs in the global config, not the repo config`) {
			t.Fatalf("error = %v, want the repo include scope rejection", err)
		}
	})
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}
