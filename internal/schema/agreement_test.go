package schema

import (
	"encoding/json"
	"testing"

	gjs "github.com/google/jsonschema-go/jsonschema"
	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/config"
)

// TestSchemaAndLoaderAgreeOnKeys feeds the same documents to the
// generated JSON schema and to the config loader: an editor validating
// against the schema must accept exactly what the loader accepts.
func TestSchemaAndLoaderAgreeOnKeys(t *testing.T) {
	raw, err := Render()
	if err != nil {
		t.Fatal(err)
	}
	var s gjs.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decode the rendered schema: %v", err)
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve the rendered schema: %v", err)
	}
	for _, tc := range []struct {
		name   string
		doc    string
		accept bool
	}{
		{"top-level keys", "debounce_ms: 300\nenv_sources: [.env]\n", true},
		{"misspelt top-level key", "databses: []\n", false},
		{"removed top-level key", "paratest: {}\n", false},
		{"nested struct", "worktrees:\n  root: .wt\n", true},
		{"unknown nested key", "worktrees:\n  roots: .wt\n", false},
		{"store entry", "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n", true},
		{"removed store key", "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n    watch: [db]\n", false},
		{"removed databases list", "databases:\n  - engine: mysql\n    name_template: app_{slug}\n", false},
		{"removed name_template", "stores:\n  app:\n    engine: mysql\n    name_template: app_{slug}\n", false},
		{"store scope and server", "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n    main: app\n    per: branch\n    server: shared\n", true},
		{"store scope typo", "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n    per: branches\n", false},
		{"store server typo", "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n    server: privat\n", false},
		{"workers count", "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n    workers: auto\n", true},
		{"workers integer", "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n    workers: 4\n", true},
		{"workers mapping", "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n    workers: {count: 2, name: 'w_{n}'}\n", true},
		{"workers mapping typo", "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n    workers: {count: 2, nam: 'w_{n}'}\n", false},
		{"workers mapping without count", "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n    workers: {name: 'w_{n}'}\n", false},
		{"hook action", "hooks:\n  checkout:\n    - run: make\n      cwd: app\n", true},
		{"setup step", "setup:\n  composer:\n    run: [composer install, composer dump-autoload]\n    cwd: .\n", true},
		{"setup step inputs and outputs", "setup:\n  composer:\n    run: composer install\n    inputs: [composer.json, composer.lock]\n    outputs: [vendor]\n", true},
		{"setup step typo", "setup:\n  composer:\n    run: make\n    cdir: .\n", false},
		{"removed setup hook", "hooks:\n  create-before-engines:\n    - run: make\n", false},
		{"removed hook trigger", "hooks:\n  on-create-before-engines:\n    - run: make\n", false},
		{"removed action key", "hooks:\n  checkout:\n    - run: make\n      background: true\n", false},
		{"change match", "hooks:\n  change:\n    - match: [migrations]\n      run: make\n", true},
		{"ready hook", "hooks:\n  ready:\n    - run: make\n", true},
		{"delete hook", "hooks:\n  delete:\n    - run: make\n", true},
		{"deleted hook", "hooks:\n  deleted:\n    - run: make\n", true},
		{"reset hook", "hooks:\n  reset:\n    - run: make\n", true},
		{"single connection", "connections:\n  mysql:\n    host: db\n    user: root\n", true},
		{"single connection typo", "connections:\n  mysql:\n    host: db\n    usr: root\n", false},
		{"named connections", "connections:\n  postgres:\n    app: {host: db, user: app}\n    bi: postgres://bi@db/bi\n", true},
		{"named connection typo", "connections:\n  postgres:\n    app: {host: db, usr: app}\n", false},
		{"connection DSN", "connections:\n  postgres: postgres://app@db/app\n", true},
		{"unknown family", "connections:\n  mariadb: {host: db}\n", false},
		{"input mapping", "stores:\n  app:\n    engine: mysql\n    name: a\n    inputs:\n      - glob: db/*.sql\n        kind: lockfile\n", true},
		{"input typo", "stores:\n  app:\n    engine: mysql\n    name: a\n    inputs:\n      - glob: db/*.sql\n        knd: lockfile\n", false},
		{"dump mapping", "stores:\n  app:\n    engine: mysql\n    name: a\n    dump: {path: seed.sql, optional: true}\n", true},
		{"dump typo", "stores:\n  app:\n    engine: mysql\n    name: a\n    dump: {path: seed.sql, optinal: true}\n", false},
		{"port spec", "ports:\n  web:\n    range: [8000, 8999]\n", true},
		{"port spec typo", "ports:\n  web:\n    rnge: [8000, 8999]\n", false},
		{"store entry null delete", "stores:\n  search: null\n", true},
		{"file entry null delete", "files:\n  .env: null\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, loadErr := config.Parse([]byte(tc.doc), "doc.yaml")
			var instance any
			if err := yaml.Unmarshal([]byte(tc.doc), &instance); err != nil {
				t.Fatal(err)
			}
			schemaErr := resolved.Validate(jsonValue(t, instance))
			if (loadErr == nil) != tc.accept || (schemaErr == nil) != tc.accept {
				t.Fatalf("want accept=%v; loader: %v; schema: %v", tc.accept, loadErr, schemaErr)
			}
		})
	}
}

// jsonValue round-trips a decoded YAML value through JSON, giving the
// validator the map[string]any / float64 shapes it expects.
func jsonValue(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
