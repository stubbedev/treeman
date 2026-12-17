package config

import (
	"fmt"
	"iter"
	"reflect"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"
)

// removedKeys maps the generic path of a key the config no longer
// accepts to what replaced it. A `*` segment matches any one key, and
// `[]` stands for any sequence index. Both the loader and `treeman
// doctor` report through this table.
var removedKeys = map[string]string{
	"hooks.on-create-before-engines":          migrateHint("replaced by setup: {<step>: ...}"),
	"hooks.create-before-engines":             migrateHint("replaced by setup: {<step>: ...}"),
	"hooks.create-after-engines":              migrateHint("renamed to hooks.ready"),
	"hooks.delete-before-engines":             migrateHint("renamed to hooks.delete"),
	"hooks.delete-after-engines":              migrateHint("renamed to hooks.deleted"),
	"hooks.reset-after-engines":               migrateHint("renamed to hooks.reset"),
	"hooks.file-change":                       migrateHint("renamed to hooks.change"),
	"paratest":                                migrateHint("renamed to stores.<id>.workers"),
	"env_scoping":                             migrateHint("renamed to env_sources"),
	"migrations":                              migrateHint("replaced by stores.<id>.inputs"),
	"hooks.*[].background":                    migrateHint("removed: hooks are always async"),
	"hooks.*[].steps":                         migrateHint("replaced by run: with a list of strings"),
	"hooks.*[].in_container":                  migrateHint("renamed to container"),
	"hooks.*[].engine":                        migrateHint("renamed to container_engine"),
	"databases":                               reworked("stores, a map keyed by store id"),
	"databases[].name_template":               reworked("stores.<id>.name"),
	"databases[].key_prefix":                  reworked("stores.<id>.name"),
	"databases[].branch_scoped":               reworked("stores.<id>.per: branch"),
	"databases[].test_clones":                 reworked("stores.<id>.workers"),
	"databases[].test_clones.clones":          reworked("stores.<id>.workers.count"),
	"databases[].test_clones.name_template":   reworked("stores.<id>.workers.name"),
	"databases[].ephemeral_server":            reworked("stores.<id>.server: private and stores.<id>.port"),
	"main_worktree.databases":                 reworked("stores.<id>.main"),
	"main_worktree.databases[].name_template": reworked("stores.<id>.main"),
	"main_worktree.databases[].key_prefix":    reworked("stores.<id>.main"),
	"main_worktree.databases[].test_clones":   migrateHint("dropped: the main worktree uses the store's workers"),
	"main_worktree.databases[].fanout":        migrateHint("dropped: the main worktree uses the store's fanout"),
	"stores.*.name_template":                  reworked("stores.<id>.name"),
	"stores.*.key_prefix":                     reworked("stores.<id>.name"),
	"stores.*.branch_scoped":                  reworked("stores.<id>.per: branch"),
	"stores.*.test_clones":                    reworked("stores.<id>.workers"),
	"stores.*.test_clones.clones":             reworked("stores.<id>.workers.count"),
	"stores.*.test_clones.name_template":      reworked("stores.<id>.workers.name"),
	"stores.*.ephemeral_server":               reworked("stores.<id>.server: private and stores.<id>.port"),
	"stores.*.watch":                          migrateHint("replaced by stores.<id>.inputs"),
	"stores.*.workers.clones":                 migrateHint("renamed to stores.<id>.workers.count"),
	"stores.*.workers.name_template":          migrateHint("renamed to stores.<id>.workers.name"),
	"worktrees.links":                         migrateHint("replaced by files: {<path>: link}"),
	"worktrees.copies":                        migrateHint("replaced by files: {<path>: copy}"),
	"patches":                                 migrateHint("replaced by files: {<path>: {copy: true, format: ..., set: ...}}"),
}

// migrateHint appends the command that converts a removed key to every
// hint the loader reports.
func migrateHint(hint string) string {
	return hint + "; run `treeman config migrate --write` to convert"
}

// reworked is the hint of a key the config rework (#274) replaced.
func reworked(replacement string) string {
	return migrateHint("replaced by " + replacement)
}

// removedKeyHint returns what replaced the key at generic path p, or ""
// when the key was never part of the config.
func removedKeyHint(p string) string {
	if hint, ok := removedKeys[p]; ok {
		return hint
	}
	for pattern, hint := range removedKeys {
		if strings.Contains(pattern, "*") && pathMatches(pattern, p) {
			return hint
		}
	}
	return ""
}

func pathMatches(pattern, p string) bool {
	ps, ss := strings.Split(pattern, "."), strings.Split(p, ".")
	if len(ps) != len(ss) {
		return false
	}
	for i, seg := range ps {
		rest, wild := strings.CutPrefix(seg, "*")
		if !wild {
			if seg != ss[i] {
				return false
			}
			continue
		}
		name, ok := strings.CutSuffix(ss[i], rest)
		if !ok || name == "" {
			return false
		}
	}
	return true
}

// UnknownKey is one mapping key a config document sets that the type
// decoding that mapping does not declare.
type UnknownKey struct {
	File  string
	Line  int
	Key   string
	Path  string
	Valid []string
	Hint  string
}

func (k UnknownKey) String() string {
	where := "at top level"
	if k.Path != "" {
		where = "in " + k.Path
	}
	hint := ""
	if k.Hint != "" {
		hint = " (" + k.Hint + ")"
	}
	return fmt.Sprintf("%s:%d: unknown key %q %s%s; valid keys: %s",
		k.File, k.Line, k.Key, where, hint, strings.Join(k.Valid, ", "))
}

// UnknownKeysError carries every unknown key of one config document.
type UnknownKeysError struct {
	Keys []UnknownKey
}

func (e *UnknownKeysError) Error() string {
	lines := make([]string, len(e.Keys))
	for i, k := range e.Keys {
		lines[i] = k.String()
	}
	return strings.Join(lines, "\n")
}

// keyPath locates a node twice: concretely for the message
// (`files.app.set`) and generically for the removedKeys lookup
// (`stores.*.name_template`).
type keyPath struct {
	concrete string
	generic  string
}

func (p keyPath) key(name string) keyPath {
	if p.concrete == "" {
		return keyPath{concrete: name, generic: name}
	}
	return keyPath{concrete: p.concrete + "." + name, generic: p.generic + "." + name}
}

func (p keyPath) index(i int) keyPath {
	return keyPath{concrete: p.concrete + "[" + strconv.Itoa(i) + "]", generic: p.generic + "[]"}
}

// keyWalker checks every mapping of a document against the Go type that
// decodes it and records the keys that type does not declare.
type keyWalker struct {
	file  string
	found []UnknownKey
}

// keyShaper is implemented by every config type that decodes its node
// by hand (a custom UnmarshalYAML accepting more than one YAML shape):
// it tells the walker which of its shapes is a mapping and which plain
// type declares that mapping's keys.
type keyShaper interface {
	walkKeys(w *keyWalker, node *yaml.Node, at keyPath)
}

// unknownKeys walks a parsed document against Config.
func unknownKeys(file string, doc *yaml.Node) []UnknownKey {
	w := &keyWalker{file: file}
	w.walk(doc, reflect.TypeFor[Config](), keyPath{})
	return w.found
}

func (w *keyWalker) walk(node *yaml.Node, t reflect.Type, at keyPath) {
	node = dealias(node)
	if node.Kind == yaml.DocumentNode {
		for _, child := range node.Content {
			w.walk(child, t, at)
		}
		return
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch v := reflect.New(t).Interface().(type) {
	case keyShaper:
		v.walkKeys(w, node, at)
		return
	case yaml.Unmarshaler:
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		w.mapping(node, t, at)
	case reflect.Slice, reflect.Array:
		if node.Kind != yaml.SequenceNode {
			return
		}
		for i, child := range node.Content {
			w.walk(child, t.Elem(), at.index(i))
		}
	case reflect.Map:
		if node.Kind != yaml.MappingNode {
			return
		}
		for key, value := range mappingPairs(node) {
			w.walk(value, t.Elem(), at.key(key.Value))
		}
	default:
	}
}

// mapping checks a mapping node against the keys struct type t
// declares and recurses into each declared field.
func (w *keyWalker) mapping(node *yaml.Node, t reflect.Type, at keyPath) {
	if node.Kind != yaml.MappingNode {
		return
	}
	keys, openEnded := yamlKeys(t)
	fields := make(map[string]reflect.Type, len(keys))
	for _, k := range keys {
		fields[k.Name] = k.Field.Type
	}
	for key, value := range mappingPairs(node) {
		ft, ok := fields[key.Value]
		if ok {
			w.walk(value, ft, at.key(key.Value))
			continue
		}
		if !openEnded {
			w.unknown(key, at, keys)
		}
	}
}

func (w *keyWalker) unknown(key *yaml.Node, at keyPath, valid []yamlKey) {
	names := make([]string, len(valid))
	for i, k := range valid {
		names[i] = k.Name
	}
	w.found = append(w.found, UnknownKey{
		File:  w.file,
		Line:  key.Line,
		Key:   key.Value,
		Path:  at.concrete,
		Valid: names,
		Hint:  removedKeyHint(at.key(key.Value).generic),
	})
}

// walkMapping is the keyShaper body of a hand-decoded type whose
// mapping form decodes into plain type T.
func walkMapping[T any](w *keyWalker, node *yaml.Node, at keyPath) {
	w.mapping(dealias(node), reflect.TypeFor[T](), at)
}

// mappingPairs yields a mapping's key/value pairs with `<<` merge keys
// expanded into the pairs of the mappings they merge, the way the
// decoder applies them.
func mappingPairs(node *yaml.Node) iter.Seq2[*yaml.Node, *yaml.Node] {
	return func(yield func(*yaml.Node, *yaml.Node) bool) {
		yieldPairs(node, yield)
	}
}

func yieldPairs(node *yaml.Node, yield func(*yaml.Node, *yaml.Node) bool) bool {
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], dealias(node.Content[i+1])
		if key.ShortTag() != mergeTag {
			if !yield(key, value) {
				return false
			}
			continue
		}
		merged := []*yaml.Node{value}
		if value.Kind == yaml.SequenceNode {
			merged = value.Content
		}
		for _, m := range merged {
			if m = dealias(m); m.Kind == yaml.MappingNode && !yieldPairs(m, yield) {
				return false
			}
		}
	}
	return true
}

const mergeTag = "!!merge"

func dealias(node *yaml.Node) *yaml.Node {
	for node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	return node
}
