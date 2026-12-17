package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

const probeKey = "zz_unknown"

// handDecodedKeys maps every keyShaper type to the type that declares
// the keys of its mapping form.
var handDecodedKeys = map[reflect.Type]reflect.Type{
	reflect.TypeFor[MysqlConn]():         reflect.TypeFor[plainMysqlConn](),
	reflect.TypeFor[PostgresConn]():      reflect.TypeFor[plainPostgresConn](),
	reflect.TypeFor[MongoConn]():         reflect.TypeFor[plainMongoConn](),
	reflect.TypeFor[RedisConn]():         reflect.TypeFor[plainRedisConn](),
	reflect.TypeFor[EsConn]():            reflect.TypeFor[plainEsConn](),
	reflect.TypeFor[S3Conn]():            reflect.TypeFor[plainS3Conn](),
	reflect.TypeFor[PortSpec]():          reflect.TypeFor[plainPortSpec](),
	reflect.TypeFor[Input]():             reflect.TypeFor[plainInput](),
	reflect.TypeFor[DumpSpec]():          reflect.TypeFor[plainDumpSpec](),
	reflect.TypeFor[DumpList]():          reflect.TypeFor[plainDumpSpec](),
	reflect.TypeFor[WorkersSpec]():       reflect.TypeFor[plainWorkersSpec](),
	reflect.TypeFor[Step]():              reflect.TypeFor[plainStep](),
	reflect.TypeFor[Action]():            reflect.TypeFor[plainAction](),
	reflect.TypeFor[SetupStep]():         reflect.TypeFor[plainSetupStep](),
	reflect.TypeFor[FilteredAction]():    reflect.TypeFor[filteredActionKeys](),
	reflect.TypeFor[ConnectionsConfig](): reflect.TypeFor[ConnectionsConfig](),
	reflect.TypeFor[FileRule]():          reflect.TypeFor[plainFileRule](),
}

// keyProbe is a document that sets probeKey in the mapping at path,
// beside the first key that mapping declares.
type keyProbe struct {
	path  string
	valid []string
	doc   *yaml.Node
}

// probeSet derives, from the Config type alone, one probe per struct
// the config can hold, and collects the hand-decoded types that take
// no mapping at all.
type probeSet struct {
	t       *testing.T
	seen    map[reflect.Type]bool
	probes  []keyProbe
	opaques []reflect.Type
}

func collectProbes(t *testing.T) probeSet {
	t.Helper()
	ps := probeSet{t: t, seen: map[reflect.Type]bool{}}
	ps.visit(reflect.TypeFor[Config](), keyPath{}, func(n *yaml.Node) *yaml.Node { return n })
	return ps
}

func (ps *probeSet) visit(t reflect.Type, at keyPath, wrap func(*yaml.Node) *yaml.Node) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if keys, ok := handDecodedKeys[t]; ok {
		ps.visitStruct(keys, at, wrap)
		return
	}
	switch reflect.New(t).Interface().(type) {
	case keyShaper:
		ps.t.Fatalf("hand-decoded %v is missing from handDecodedKeys", t)
	case yaml.Unmarshaler:
		if !slices.Contains(ps.opaques, t) {
			ps.opaques = append(ps.opaques, t)
		}
		return
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		ps.visit(t.Elem(), at.index(0), func(n *yaml.Node) *yaml.Node { return wrap(sequenceNode(n)) })
	case reflect.Map:
		ps.visit(t.Elem(), at.key("x"), func(n *yaml.Node) *yaml.Node { return wrap(mappingNode("x", n)) })
	case reflect.Struct:
		ps.visitStruct(t, at, wrap)
	default:
	}
}

func (ps *probeSet) visitStruct(t reflect.Type, at keyPath, wrap func(*yaml.Node) *yaml.Node) {
	if ps.seen[t] {
		return
	}
	ps.seen[t] = true
	keys, openEnded := yamlKeys(t)
	if openEnded || len(keys) == 0 {
		return
	}
	valid := make([]string, len(keys))
	for i, k := range keys {
		valid[i] = k.Name
	}
	ps.probes = append(ps.probes, keyProbe{
		path:  at.concrete,
		valid: valid,
		doc: wrap(&yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			scalarNode(valid[0]), scalarNode("x"), scalarNode(probeKey), scalarNode("1"),
		}}),
	})
	for _, k := range keys {
		ps.visit(k.Field.Type, at.key(k.Name), func(n *yaml.Node) *yaml.Node {
			return wrap(mappingNode(k.Name, n))
		})
	}
}

func scalarNode(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: v} }

func sequenceNode(items ...*yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.SequenceNode, Content: items}
}

func mappingNode(key string, value *yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{scalarNode(key), value}}
}

// lineOf returns the 1-based line of the first line in body that
// starts (after indentation and a sequence dash) with key.
func lineOf(t *testing.T, body, key string) int {
	t.Helper()
	for i, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " -"), key+":") {
			return i + 1
		}
	}
	t.Fatalf("key %q not in:\n%s", key, body)
	return 0
}

func unknownKeysOf(t *testing.T, err error) []UnknownKey {
	t.Helper()
	var uk *UnknownKeysError
	if !errors.As(err, &uk) {
		t.Fatalf("want an UnknownKeysError, got %v", err)
	}
	return uk.Keys
}

// TestEveryStructRejectsAnUnknownKey sets an unknown key in every
// mapping the config can hold — every top-level and nested struct and
// the mapping form of every hand-decoded type, all derived from the
// Config type — and checks the error names the file, the line, the
// path and the keys that mapping takes.
func TestEveryStructRejectsAnUnknownKey(t *testing.T) {
	ps := collectProbes(t)
	if len(ps.probes) < len(handDecodedKeys) {
		t.Fatalf("only %d probes derived from Config", len(ps.probes))
	}
	for _, p := range ps.probes {
		t.Run(p.path, func(t *testing.T) {
			body, err := yaml.Marshal(p.doc)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Parse(body, "probe.yaml")
			want := UnknownKey{
				File:  "probe.yaml",
				Line:  lineOf(t, string(body), probeKey),
				Key:   probeKey,
				Path:  p.path,
				Valid: p.valid,
			}
			if got := unknownKeysOf(t, err); !reflect.DeepEqual(got, []UnknownKey{want}) {
				t.Fatalf("document:\n%s\ngot  %+v\nwant %+v", body, got, want)
			}
		})
	}
}

// TestHandDecodedTypesWithoutKeysRejectMappings pins that a
// hand-decoded type the key walker does not look into takes no mapping
// at all, so none of its keys can go unchecked.
func TestHandDecodedTypesWithoutKeysRejectMappings(t *testing.T) {
	for _, typ := range collectProbes(t).opaques {
		t.Run(typ.String(), func(t *testing.T) {
			u, ok := reflect.TypeAssert[yaml.Unmarshaler](reflect.New(typ))
			if !ok {
				t.Fatalf("%v is no yaml.Unmarshaler", typ)
			}
			if err := u.UnmarshalYAML(mappingNode(probeKey, scalarNode("1"))); err == nil {
				t.Fatalf("%v accepts a mapping without declaring its keys to the walker", typ)
			}
		})
	}
}

func TestUnknownKeyErrorText(t *testing.T) {
	for _, tc := range []struct{ name, doc, want string }{
		{
			name: "misspelt top-level key",
			doc:  "storse:\n  app:\n    engine: mysql\n",
			want: `c.yaml:1: unknown key "storse" at top level; valid keys: include, daemon, connections, snapshots, durables, worktrees, env_sources, files, stores, setup, hooks, debounce_ms, frameworks, logs, auto_fetch, main_worktree, ports, services, status, notifications`,
		},
		{
			name: "stale hook trigger",
			doc:  "hooks:\n  on-create-before-engines:\n    - run: x\n",
			want: `c.yaml:2: unknown key "on-create-before-engines" in hooks (replaced by setup: {<step>: ...}; run ` + "`treeman config migrate --write`" + ` to convert); valid keys: ready, checkout, delete, deleted, reset, change`,
		},
		{
			name: "named connection block",
			doc:  "connections:\n  mysql:\n    primary:\n      host: db\n      prot: 3306\n",
			want: `c.yaml:5: unknown key "prot" in connections.mysql.primary; valid keys: host, port, user, password, pool_max, charset, collation, container, compose_service, compose_project, container_engine, container_network`,
		},
		{
			name: "dump list entry",
			doc:  "stores:\n  app:\n    engine: mysql\n    dump:\n      - a.sql\n      - path: b.sql\n        optionl: true\n",
			want: `c.yaml:7: unknown key "optionl" in stores.app.dump[1]; valid keys: path, optional, source_db`,
		},
		{
			name: "workers mapping",
			doc:  "stores:\n  app:\n    engine: mysql\n    workers: {count: 2, nmea: \"x_{n}\"}\n",
			want: `c.yaml:4: unknown key "nmea" in stores.app.workers; valid keys: count, name`,
		},
		{
			name: "old databases list",
			doc:  "databases:\n  - engine: mysql\n    name_template: app_{slug}\n",
			want: `c.yaml:1: unknown key "databases" at top level (replaced by stores, a map keyed by store id; run ` + "`treeman config migrate --write`" + ` to convert); valid keys: include, daemon, connections, snapshots, durables, worktrees, env_sources, files, stores, setup, hooks, debounce_ms, frameworks, logs, auto_fetch, main_worktree, ports, services, status, notifications`,
		},
		{
			name: "change action keeps match",
			doc:  "hooks:\n  change:\n    - match: [a]\n      run: x\n      cwdir: y\n",
			want: `c.yaml:5: unknown key "cwdir" in hooks.change[0]; valid keys: match, run, continue_on_error, cwd, container, compose_service, compose_project, container_engine, container_network`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.doc), "c.yaml")
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error:\n got %v\nwant %s", err, tc.want)
			}
		})
	}
}

// TestRemovedKeysGiveTheirHint loads one document per removedKeys entry
// and checks the error says what replaced the key.
func TestRemovedKeysGiveTheirHint(t *testing.T) {
	docs := map[string]string{
		"hooks.on-create-before-engines": "hooks:\n  on-create-before-engines: []\n",
		"hooks.create-before-engines":    "hooks:\n  create-before-engines: []\n",
		"hooks.create-after-engines":     "hooks:\n  create-after-engines: []\n",
		"hooks.delete-before-engines":    "hooks:\n  delete-before-engines: []\n",
		"hooks.delete-after-engines":     "hooks:\n  delete-after-engines: []\n",
		"hooks.reset-after-engines":      "hooks:\n  reset-after-engines: []\n",
		"hooks.file-change":              "hooks:\n  file-change: []\n",
		"paratest":                       "paratest: {}\n",
		"env_scoping":                    "env_scoping: {}\n",
		"migrations":                     "migrations: {}\n",
		"databases":                      "databases:\n  - engine: mysql\n",
		"main_worktree.databases":        "main_worktree:\n  databases:\n    - name_template: app\n",
		"stores.*.name_template":         "stores:\n  app:\n    engine: mysql\n    name_template: app_{slug}\n",
		"stores.*.key_prefix":            "stores:\n  cache:\n    engine: redis\n    key_prefix: c_{slug}\n",
		"stores.*.branch_scoped":         "stores:\n  app:\n    branch_scoped: true\n",
		"stores.*.test_clones":           "stores:\n  app:\n    test_clones: {clones: auto}\n",
		"stores.*.ephemeral_server":      "stores:\n  app:\n    ephemeral_server: true\n",
		"stores.*.watch":                 "stores:\n  app:\n    watch: [db/*.sql]\n",
		"stores.*.workers.clones":        "stores:\n  app:\n    workers: {count: 2, clones: 2}\n",
		"stores.*.workers.name_template": "stores:\n  app:\n    workers: {count: 2, name_template: \"x_{n}\"}\n",
		"hooks.*[].background":           "hooks:\n  checkout:\n    - run: x\n      background: true\n",
		"hooks.*[].steps":                "hooks:\n  change:\n    - steps: [x]\n",
		"hooks.*[].in_container":         "hooks:\n  deleted:\n    - run: x\n      in_container: app\n",
		"hooks.*[].engine":               "hooks:\n  ready:\n    - run: x\n      engine: podman\n",
		"worktrees.links":                "worktrees:\n  links: [vendor]\n",
		"worktrees.copies":               "worktrees:\n  copies: [.env]\n",
		"patches":                        "patches:\n  - file: .env\n    set: {DB: x}\n",
	}
	direct := map[string]string{
		"databases[].name_template":               "stores.<id>.name",
		"databases[].key_prefix":                  "stores.<id>.name",
		"databases[].branch_scoped":               "stores.<id>.per: branch",
		"databases[].test_clones":                 "stores.<id>.workers",
		"databases[].test_clones.clones":          "stores.<id>.workers.count",
		"databases[].test_clones.name_template":   "stores.<id>.workers.name",
		"databases[].ephemeral_server":            "stores.<id>.server: private and stores.<id>.port",
		"main_worktree.databases[].name_template": "stores.<id>.main",
		"main_worktree.databases[].key_prefix":    "stores.<id>.main",
		"main_worktree.databases[].test_clones":   "dropped: the main worktree uses the store's workers",
		"main_worktree.databases[].fanout":        "dropped: the main worktree uses the store's fanout",
		"stores.*.test_clones.clones":             "stores.<id>.workers.count",
		"stores.*.test_clones.name_template":      "stores.<id>.workers.name",
	}
	for removed, hint := range removedKeys {
		t.Run(removed, func(t *testing.T) {
			if !strings.HasSuffix(hint, "run `treeman config migrate --write` to convert") {
				t.Fatalf("hint %q does not end with the migrate command", hint)
			}
			if want, ok := direct[removed]; ok {
				if !strings.Contains(hint, want) {
					t.Fatalf("hint %q does not name %q", hint, want)
				}
				if got := removedKeyHint(removed); got != hint {
					t.Fatalf("removedKeyHint(%q) = %q, want %q", removed, got, hint)
				}
				return
			}
			doc, ok := docs[removed]
			if !ok {
				t.Fatalf("no document exercises removed key %q", removed)
			}
			_, err := Parse([]byte(doc), "c.yaml")
			keys := unknownKeysOf(t, err)
			if len(keys) != 1 || keys[0].Hint != hint || !strings.Contains(err.Error(), "("+hint+")") {
				t.Fatalf("error %v: want hint %q", err, hint)
			}
		})
	}
	if len(docs)+len(direct) != len(removedKeys) {
		t.Errorf("%d documents + %d direct keys for %d removed keys", len(docs), len(direct), len(removedKeys))
	}
}

func TestEveryUnknownKeyOfADocumentIsReported(t *testing.T) {
	doc := "databses: []\nhooks:\n  chekout: []\nconnections:\n  mysql: {host: db, prot: 1}\n"
	_, err := Parse([]byte(doc), "c.yaml")
	keys := unknownKeysOf(t, err)
	got := make([]string, 0, len(keys))
	for _, k := range keys {
		got = append(got, fmt.Sprintf("%d:%s", k.Line, k.Key))
	}
	if want := []string{"1:databses", "3:chekout", "5:prot"}; !slices.Equal(got, want) {
		t.Fatalf("reported %v, want %v", got, want)
	}
}

func TestMergeKeysAreCheckedWhereTheyMerge(t *testing.T) {
	ok := "hooks:\n  checkout:\n    - &base\n      run: x\n    - <<: *base\n      cwd: sub\n"
	cfg, err := Parse([]byte(ok), "c.yaml")
	if err != nil {
		t.Fatalf("merge of known keys: %v", err)
	}
	if got := cfg.Hooks.OnCheckout[1]; got.Cwd != "sub" || len(got.Run) != 1 {
		t.Fatalf("merged action = %+v", got)
	}
	bad := "hooks:\n  checkout:\n    - &base\n      run: x\n      bogus: 1\n    - <<: *base\n"
	_, err = Parse([]byte(bad), "c.yaml")
	keys := unknownKeysOf(t, err)
	paths := make([]string, 0, len(keys))
	for _, k := range keys {
		paths = append(paths, k.Path)
	}
	if want := []string{"hooks.checkout[0]", "hooks.checkout[1]"}; !slices.Equal(paths, want) {
		t.Fatalf("unknown key reported at %v, want %v", paths, want)
	}
}

func isolateGlobal(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("TREEMAN_CONFIG", "")
	return dir
}

func TestLoadLayeredRejectsUnknownKeys(t *testing.T) {
	isolateGlobal(t)
	repo := writeTmp(t, "worktrees:\n  roots: .wt\n")
	_, err := LoadLayered(repo)
	want := filepath.Join(repo, ".treeman.yaml") + `:2: unknown key "roots" in worktrees`
	if err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("got %v, want prefix %s", err, want)
	}
}

func TestExplicitConfigRejectsUnknownKeys(t *testing.T) {
	isolateGlobal(t)
	explicit := filepath.Join(t.TempDir(), "ci.yaml")
	if err := os.WriteFile(explicit, []byte("daemon:\n  log_levl: debug\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TREEMAN_CONFIG", explicit)
	_, err := LoadGlobal()
	want := explicit + `:2: unknown key "log_levl" in daemon`
	if err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("got %v, want prefix %s", err, want)
	}
}

func TestIncludedFragmentRejectsUnknownKeys(t *testing.T) {
	isolateGlobal(t)
	repo := writeTmp(t, "include: [shared.yaml]\n")
	frag := filepath.Join(repo, "shared.yaml")
	if err := os.WriteFile(frag, []byte("\nstores:\n  app:\n    engine: mysql\n    nmea: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadLayered(repo)
	want := frag + `:5: unknown key "nmea" in stores.app`
	if err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("got %v, want prefix %s", err, want)
	}
}

func TestUnknownKeysInFileCoversIncludes(t *testing.T) {
	repo := writeTmp(t, "include: [shared.yaml]\nhooks:\n  chekout: []\n")
	frag := filepath.Join(repo, "shared.yaml")
	if err := os.WriteFile(frag, []byte("databses: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	keys, err := UnknownKeysInFile(filepath.Join(repo, ".treeman.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(keys))
	for _, k := range keys {
		got = append(got, fmt.Sprintf("%s:%d:%s", filepath.Base(k.File), k.Line, k.Key))
	}
	if want := []string{"shared.yaml:1:databses", ".treeman.yaml:3:chekout"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if keys, err := UnknownKeysInFile(filepath.Join(repo, "missing.yaml")); err != nil || keys != nil {
		t.Fatalf("missing file: %v %v", keys, err)
	}
}

func TestLayerFilesListsGlobalThenRepoLayers(t *testing.T) {
	dir := isolateGlobal(t)
	got := LayerFiles("/repo")
	want := []string{
		filepath.Join(dir, "treeman", "config.yaml"),
		"/repo/.treeman.yaml",
		"/repo/.treeman.local.yaml",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("LayerFiles = %v, want %v", got, want)
	}
}
