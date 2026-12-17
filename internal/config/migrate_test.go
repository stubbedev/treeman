package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/template"
)

func migrateFixtureFiles(t *testing.T, inputDir string) []MigrateFile {
	t.Helper()
	seen := map[string]bool{}
	var rels []string
	var visit func(rel string)
	visit = func(rel string) {
		if seen[rel] {
			t.Fatalf("include cycle at %s", rel)
		}
		seen[rel] = true
		body, err := os.ReadFile(filepath.Join(inputDir, rel))
		if err != nil {
			t.Fatalf("read fixture %s: %v", rel, err)
		}
		var doc struct {
			Include []string `yaml:"include"`
		}
		_ = yaml.Unmarshal(body, &doc)
		for _, inc := range doc.Include {
			visit(filepath.Clean(filepath.Join(filepath.Dir(rel), inc)))
		}
		rels = append(rels, rel)
	}
	root := ".treeman.yaml"
	if _, err := os.Stat(filepath.Join(inputDir, root)); err != nil {
		root = "config.yaml"
	}
	visit(root)
	local := ".treeman.local.yaml"
	if _, err := os.Stat(filepath.Join(inputDir, local)); err == nil {
		visit(local)
	}
	files := make([]MigrateFile, len(rels))
	for i, rel := range rels {
		body, err := os.ReadFile(filepath.Join(inputDir, rel))
		if err != nil {
			t.Fatal(err)
		}
		files[i] = MigrateFile{Path: rel, Body: body}
	}
	return files
}

//nolint:gocognit,cyclop // table-driven fixture test with per-fixture validation
func TestMigrateGoldenFixtures(t *testing.T) {
	base := filepath.Join("testdata", "migrate")
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	if want := []string{"global", "laravel", "monorepo", "rails"}; !slices.Equal(names, want) {
		t.Fatalf("fixtures = %v, want %v", names, want)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			if name == "laravel" {
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				t.Setenv("TREEMAN_CONFIG", "")
			}
			inputDir := filepath.Join(base, name, "input")
			expectedDir := filepath.Join(base, name, "expected")
			files := migrateFixtureFiles(t, inputDir)
			out, err := MigrateFiles(files)
			if err != nil {
				t.Fatalf("MigrateFiles: %v", err)
			}
			var gotPaths, wantPaths []string
			for _, f := range out {
				gotPaths = append(gotPaths, filepath.FromSlash(f.Path))
				want, err := os.ReadFile(filepath.Join(expectedDir, f.Path))
				if err != nil {
					t.Fatalf("read expectation %s: %v", f.Path, err)
				}
				if string(f.Body) != string(want) {
					t.Errorf("%s does not match expectation\n--- got ---\n%s\n--- want ---\n%s", f.Path, f.Body, want)
				}
			}
			err = filepath.WalkDir(expectedDir, func(path string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				rel, _ := filepath.Rel(expectedDir, path)
				wantPaths = append(wantPaths, rel)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(gotPaths)
			slices.Sort(wantPaths)
			if !slices.Equal(gotPaths, wantPaths) {
				t.Fatalf("converted files = %v, expectations = %v", gotPaths, wantPaths)
			}
			if name == "global" {
				body, err := os.ReadFile(filepath.Join(expectedDir, "config.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				cfg, err := Parse(body, "config.yaml")
				if err != nil {
					t.Fatalf("global expectation parses: %v", err)
				}
				if err := cfg.Validate(); err != nil {
					t.Fatalf("global expectation validates: %v", err)
				}
				return
			}
			repo := t.TempDir()
			for _, rel := range wantPaths {
				body, err := os.ReadFile(filepath.Join(expectedDir, rel))
				if err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(repo, rel)
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, body, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := LoadLayered(repo)
			if err != nil {
				t.Fatalf("converted expected fixture does not load: %v", err)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("converted expected fixture does not validate: %v", err)
			}
		})
	}
}

func TestMigrateAlreadyCurrentIsUnchanged(t *testing.T) {
	body := []byte("# keep me\nworktrees:\n  root: .worktrees\nstores:\n  app:\n    engine: mysql\n    name: app_{slug}\n")
	out, warnings, changed, err := MigrateYAML(body)
	if err != nil {
		t.Fatal(err)
	}
	if changed || len(warnings) != 0 {
		t.Errorf("changed=%v warnings=%v, want unchanged and silent", changed, warnings)
	}
	if string(out) != string(body) {
		t.Errorf("unchanged body rewritten:\n%s", out)
	}
}

func TestMigratePreservesCommentsOrderAndAnchors(t *testing.T) {
	body := []byte(`# header
databases:
  - &base
    engine: mysql  # engine comment
    name_template: app_{slug}  # name comment
    inputs:
      - glob: "db/*.sql"
        label: migrations
  - <<: *base
    name_template: other_{slug}
patches:
  - file: .env
    set:
      A: "x"
`)
	out, warnings, changed, err := MigrateYAML(body)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected conversion")
	}
	s := string(out)
	for _, want := range []string{
		"# header", "# engine comment", "# name comment",
		"&base", "expanded YAML merge key",
	} {
		if want == "expanded YAML merge key" {
			if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, want) }) {
				t.Errorf("warnings %v missing %q", warnings, want)
			}
			continue
		}
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "<<: *base") {
		t.Errorf("merged renamed fields should be expanded:\n%s", s)
	}
	keys := []string{"# header", "stores:", "app:", "other:"}
	pos := 0
	for _, key := range keys {
		i := strings.Index(s[pos:], key)
		if i < 0 {
			t.Fatalf("missing %q in order:\n%s", key, s)
		}
		pos += i + len(key)
	}
	if strings.Index(s, "engine: mysql") > strings.Index(s, "name: app_{slug}") {
		t.Errorf("key order inside a store changed:\n%s", s)
	}
}

func TestMigrateTokensAndStoreNames(t *testing.T) {
	body := []byte(`connections:
  mysql: {host: db, port: 3306, user: root}
  redis: {url: "redis://db:6379"}
ports:
  web: [8000, 8099]
databases:
  - engine: mysql
    name_template: app_{slug}
    migrate:
      run: x
      env:
        A: "{db:0}"
        B: "{db_host:0}"
        C: "{db_port:0}"
        D: "{target_db}"
        E: "{target_host}"
        F: "{target_port}"
        G: "{port_web}"
  - engine: redis
    key_prefix: "cache:{slug}:"
    migrate:
      run: x
      env:
        H: "{db:1}"
patches:
  - file: .env
    set:
      DB: "app_{slug}"
      PREFIX: "cache:{slug}:"
      SUFFIX: "prefix-app_{slug}"
`)
	out, _, _, err := MigrateYAML(body)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{
		`A: "{store.app.name}"`, `B: "{store.app.host}"`, `C: "{store.app.port}"`,
		`D: "{name}"`, `E: "{host}"`, `F: "{port}"`, `G: "{port.web}"`,
		`H: "{store.cache.name}"`,
		`DB: "{store.app.name}"`, `PREFIX: "{store.cache.name}"`,
		`SUFFIX: "prefix-app_{slug}"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %s:\n%s", want, s)
		}
	}
}

func TestMigrateStoreIDDerivationAndCollisions(t *testing.T) {
	body := []byte(`databases:
  - {engine: mysql, name_template: "app_{slug}"}
  - {engine: mysql, name_template: "App-{slug_dash}"}
  - {engine: mysql, name_template: "app_{slug}_two"}
  - {engine: mysql, name_template: "app_{slug}"}
  - {engine: mysql, key_prefix: "app_{slug}"}
`)
	out, _, changed, err := MigrateYAML(body)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected a change")
	}
	cfg, err := Parse(out, "out.yaml")
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, out)
	}
	got := cfg.StoreIDs()
	want := []string{"app", "app_2", "app_3", "app_4", "apptwo"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ids = %v, want %v\n%s", got, want, out)
	}
}

func TestMigrateRejectsUnresolvablePositionalToken(t *testing.T) {
	body := []byte(`databases:
  - {engine: mysql, name_template: "app_{slug}"}
patches:
  - file: .env
    set: {DB: "{db:7}"}
`)
	out, warnings, changed, err := MigrateYAML(body)
	if err == nil || !strings.Contains(err.Error(), "{db:7}") || !strings.Contains(err.Error(), "1 entries") {
		t.Fatalf("err = %v, want an error naming the token and the database count", err)
	}
	if out != nil || warnings != nil || changed {
		t.Errorf("failed migration returned output=%q warnings=%v changed=%v", out, warnings, changed)
	}
}

func TestMigrateEphemeralServerAddsPortRange(t *testing.T) {
	body := []byte(`connections:
  mysql: {host: db, port: 3306, user: root, container: dbc}
ports:
  web: [8000, 8099]
  fixed: {range: [9000, 9099], main: 10050}
databases:
  - engine: mysql
    name_template: app_{slug}
    ephemeral_server: true
    test_clones: {clones: auto, name_template: "app_{slug}_test_{n}"}
    migrate:
      run: x
      env: {H: "{target_host}", P: "{target_port}"}
`)
	out, warnings, changed, err := MigrateYAML(body)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected a change")
	}
	s := string(out)
	for _, want := range []string{
		"server: private", "port: app_server", "app_server: [20000, 20099]",
		`H: "{host}"`, `P: "{port}"`, "workers: auto",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
	if !slices.ContainsFunc(warnings, func(w string) bool {
		return strings.Contains(w, "ephemeral_server") && strings.Contains(w, "ports.app_server")
	}) {
		t.Errorf("warnings %v do not tell the user to review the new range", warnings)
	}
}

type oldClonesSetting struct {
	Auto  bool
	Fixed uint32
}

func (c *oldClonesSetting) UnmarshalYAML(node *yaml.Node) error {
	if node.Value == "auto" {
		c.Auto = true
		return nil
	}
	n, err := strconv.ParseUint(node.Value, 10, 32)
	if err != nil {
		return err
	}
	c.Fixed = uint32(n)
	return nil
}

type oldTestClones struct {
	Clones       oldClonesSetting `yaml:"clones"`
	NameTemplate string           `yaml:"name_template"`
}

type oldDatabase struct {
	Engine       string         `yaml:"engine"`
	NameTemplate string         `yaml:"name_template"`
	KeyPrefix    string         `yaml:"key_prefix"`
	TestClones   *oldTestClones `yaml:"test_clones"`
}

type oldOverlay struct {
	NameTemplate string         `yaml:"name_template"`
	KeyPrefix    string         `yaml:"key_prefix"`
	TestClones   *oldTestClones `yaml:"test_clones"`
}

type oldMainWorktree struct {
	Enabled   bool         `yaml:"enabled"`
	Databases []oldOverlay `yaml:"databases"`
}

type oldConfigShape struct {
	Databases    []oldDatabase   `yaml:"databases"`
	MainWorktree oldMainWorktree `yaml:"main_worktree"`
}

func oldConfigTemplate(db oldDatabase) string {
	fam, _ := engine.Canonical(db.Engine)
	if fam.Scope() == engine.ScopePrefix {
		return db.KeyPrefix
	}
	return db.NameTemplate
}

func renderOldTemplate(t *testing.T, tmpl string, ctx template.Context) string {
	t.Helper()
	out, err := template.Render(tmpl, ctx)
	if err != nil {
		t.Fatalf("old render %q: %v", tmpl, err)
	}
	return out
}

func renderNewTemplate(t *testing.T, tmpl string, ctx template.Context) string {
	t.Helper()
	out, err := template.Render(tmpl, ctx)
	if err != nil {
		t.Fatalf("new render %q: %v", tmpl, err)
	}
	return out
}

//nolint:gocognit,cyclop,nestif // property test walks every fixture and every name shape
func TestMigrateRenderedNamesMatchOldCode(t *testing.T) {
	base := filepath.Join("testdata", "migrate")
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("TREEMAN_CONFIG", "")
			inputDir := filepath.Join(base, name, "input")
			expectedDir := filepath.Join(base, name, "expected")
			inputFiles := migrateFixtureFiles(t, inputDir)
			var old oldConfigShape
			for _, f := range inputFiles {
				var part oldConfigShape
				if err := yaml.Unmarshal(f.Body, &part); err != nil {
					t.Fatalf("parse old %s: %v", f.Path, err)
				}
				if part.Databases != nil {
					old.Databases = part.Databases
				}
				if part.MainWorktree.Enabled {
					old.MainWorktree.Enabled = true
				}
				if part.MainWorktree.Databases != nil {
					old.MainWorktree.Databases = part.MainWorktree.Databases
				}
			}
			cfg := Config{}
			if name == "global" {
				body, err := os.ReadFile(filepath.Join(expectedDir, "config.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				cfg, err = Parse(body, "config.yaml")
				if err != nil {
					t.Fatal(err)
				}
			} else {
				repo := t.TempDir()
				err = filepath.WalkDir(expectedDir, func(path string, d os.DirEntry, err error) error {
					if err != nil || d.IsDir() {
						return err
					}
					rel, _ := filepath.Rel(expectedDir, path)
					body, err := os.ReadFile(path) //nolint:gosec // test fixture path inside the temp expected dir
					if err != nil {
						return err
					}
					target := filepath.Join(repo, rel)
					if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
						return err
					}
					return os.WriteFile(target, body, 0o644)
				})
				if err != nil {
					t.Fatal(err)
				}
				cfg, err = LoadLayered(repo)
				if err != nil {
					t.Fatalf("load expected: %v", err)
				}
			}
			if len(old.Databases) == 0 {
				if len(cfg.Stores) != 0 {
					t.Fatalf("old declares no databases but new has %d stores", len(cfg.Stores))
				}
				return
			}
			names := make([]string, len(old.Databases))
			for i, d := range old.Databases {
				names[i] = oldConfigTemplate(d)
			}
			ids := deriveStoreIDs(names)
			linkedCtx := template.FromSlug(slug.Slug{Value: "feat_x"}, slug.DefaultRedisDBRange())
			mainCtx := template.FromSlug(slug.ForMain("/repo", "main"), slug.DefaultRedisDBRange())
			mainCfg := cfg.ForMain()
			for i, d := range old.Databases {
				id := ids[i]
				st, ok := cfg.Stores[id]
				if !ok {
					t.Fatalf("new config has no store %q (ids: %v)", id, cfg.StoreIDs())
				}
				oldSource := renderOldTemplate(t, oldConfigTemplate(d), linkedCtx)
				newSource := renderNewTemplate(t, st.Name, linkedCtx)
				if oldSource != newSource {
					t.Errorf("store %s linked name: old %q != new %q", id, oldSource, newSource)
				}
				if (d.TestClones == nil) != (st.Workers == nil) {
					t.Errorf("store %s workers presence: old %v new %v", id, d.TestClones != nil, st.Workers != nil)
				} else if d.TestClones != nil {
					if d.TestClones.Clones.Auto != st.Workers.Count.Auto ||
						(!d.TestClones.Clones.Auto && d.TestClones.Clones.Fixed != st.Workers.Count.Fixed) {
						t.Errorf("store %s worker count: old %+v new %+v", id, d.TestClones.Clones, st.Workers.Count)
					}
					for n := 1; n <= 3; n++ {
						oldName := renderOldTemplate(t, d.TestClones.NameTemplate, linkedCtx.WithN(n))
						newName := renderNewTemplate(t, st.Workers.Name, linkedCtx.WithName(newSource).WithN(n))
						if oldName != newName {
							t.Errorf("store %s worker %d name: old %q != new %q", id, n, oldName, newName)
						}
					}
				}
				if !cfg.MainWorktree.Enabled {
					continue
				}
				oldMainTmpl := oldConfigTemplate(d)
				if i < len(old.MainWorktree.Databases) {
					ov := old.MainWorktree.Databases[i]
					fam, _ := engine.Canonical(d.Engine)
					if fam.Scope() == engine.ScopePrefix {
						if ov.KeyPrefix != "" {
							oldMainTmpl = ov.KeyPrefix
						}
					} else if ov.NameTemplate != "" {
						oldMainTmpl = ov.NameTemplate
					}
				}
				oldMain := renderOldTemplate(t, oldMainTmpl, mainCtx)
				mainStore := mainCfg.Stores[id]
				newMain := renderNewTemplate(t, mainStore.Name, mainCtx)
				if oldMain != newMain {
					t.Errorf("store %s main-worktree name: old %q != new %q", id, oldMain, newMain)
				}
			}
		})
	}
}

func TestMigrateMainOverlayDifferencesWarn(t *testing.T) {
	body := []byte(`databases:
  - engine: mysql
    name_template: app_{slug}
    test_clones: {clones: auto, name_template: "app_{slug}_custom_{n}"}
main_worktree:
  enabled: true
  databases:
    - name_template: app
      test_clones: {clones: 2, name_template: "app_main_{n}"}
      fanout: 4
`)
	out, warnings, _, err := MigrateYAML(body)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "app_main_{n}") {
		t.Errorf("differing main test_clones name not kept as workers.name:\n%s", s)
	}
	if strings.Contains(s, "fanout: 4") {
		t.Errorf("main overlay fanout should be dropped:\n%s", s)
	}
	if !slices.ContainsFunc(warnings, func(w string) bool {
		return strings.Contains(w, "test_clones.name_template") && strings.Contains(w, "stores.app.workers.name")
	}) {
		t.Errorf("warnings %v do not mention keeping the main name as workers.name", warnings)
	}
	if !slices.ContainsFunc(warnings, func(w string) bool {
		return strings.Contains(w, "test_clones.clones") && strings.Contains(w, "stores.app.workers.count")
	}) {
		t.Errorf("warnings %v do not mention the dropped main worker count", warnings)
	}
	if !slices.ContainsFunc(warnings, func(w string) bool {
		return strings.Contains(w, "fanout") && strings.Contains(w, "stores.app.fanout")
	}) {
		t.Errorf("warnings %v do not mention the dropped main fanout", warnings)
	}
	cfg, err := Parse(out, "out.yaml")
	if err != nil {
		t.Fatalf("output parses: %v\n%s", err, out)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("output validates: %v\n%s", err, out)
	}
}

func TestMigrateKeepsPatchSetAnchorForMergedFile(t *testing.T) {
	body := []byte(`databases:
  - engine: mysql
    name_template: app_{slug}
patches:
  - file: phpunit.xml
    format: phpunit
    set: &base
      DB_DATABASE: "{db:0}"
      DB_HOST: "{db_host:0}"
  - file: .env.testing
    format: dotenv
    set:
      !!merge <<: *base
      REDIS_DB: "{slug_redis_queue}"
`)
	out, _, _, err := MigrateYAML(body)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{"set: &base", "!!merge <<: *base", `DB_DATABASE: "{store.app.name}"`} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
	cfg, err := Parse(out, "out.yaml")
	if err != nil {
		t.Fatalf("output parses: %v\n%s", err, s)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("output validates: %v\n%s", err, s)
	}
}

func TestMigrateKeepsAnchoredAliases(t *testing.T) {
	body := []byte(`databases:
  - &base
    engine: mysql
    name_template: app_{slug}
    migrate:
      run: x
      env: &envs
        A: "{db:0}"
  - engine: mysql
    name_template: other_{slug}
    migrate:
      run: x
      env: *envs
`)
	out, _, _, err := MigrateYAML(body)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{"&envs", "*envs", `A: "{store.app.name}"`} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
	if strings.Count(s, "{store.app.name}") != 1 {
		t.Errorf("aliased env should share one rendered template:\n%s", s)
	}
	cfg, err := Parse(out, "out.yaml")
	if err != nil {
		t.Fatalf("output parses: %v\n%s", err, out)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("output validates: %v\n%s", err, out)
	}
}
