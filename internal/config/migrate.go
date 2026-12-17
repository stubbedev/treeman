package config

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/yaml_patch"
)

// MigrateDatabase is one old `databases[]` entry as later token and
// patch references see it: its derived store id and its old raw name.
type MigrateDatabase struct {
	ID   string
	Name string
}

// MigrateContext names the old databases list that positional tokens
// and patch values refer to.
type MigrateContext struct {
	Databases []MigrateDatabase
}

// MigrateFile is one old config file body to convert.
type MigrateFile struct {
	Path string
	Body []byte
}

// MigratedFile is one converted config file: the new body, whether
// anything changed, and the warnings its conversion produced.
type MigratedFile struct {
	Path     string
	Body     []byte
	Changed  bool
	Warnings []string
}

type migrateDoc struct {
	path      string
	body      []byte
	doc       yaml.Node
	root      *yaml.Node
	mutated   bool
	warnings  []string
	ownIDs    []string
	ownDBNs   []MigrateDatabase
	haveDBs   bool
	storemaps map[string]*yaml.Node
	portAdds  []string
}

type migrator struct {
	docs []*migrateDoc
	ctx  MigrateContext
	seen map[*yaml.Node]bool
}

// MigrateYAML converts one old config body to the current shape. It
// parses YAML directly and never decodes into config.Config, so a file
// the current loader rejects still converts. changed is false and the
// original bytes are returned when the document already uses the
// current shape.
func MigrateYAML(body []byte) (out []byte, warnings []string, changed bool, err error) {
	files, err := MigrateFiles([]MigrateFile{{Path: "config.yaml", Body: body}})
	if err != nil {
		return nil, nil, false, err
	}
	return files[0].Body, files[0].Warnings, files[0].Changed, nil
}

// MigrateFiles converts a set of config files in merge order. The
// databases list of the last file that declares one is the effective
// one old tokens and patch values refer to; each file's own databases
// become its stores map. The input order is also the include merge
// order: includes precede the file that includes them.
func MigrateFiles(files []MigrateFile) ([]MigratedFile, error) {
	docs, effective, err := prepareMigrateDocs(files)
	if err != nil {
		return nil, err
	}
	for _, d := range docs {
		preExpandRenamed(d)
	}
	m := &migrator{docs: docs, seen: map[*yaml.Node]bool{}}
	if effective != nil {
		m.ctx.Databases = slices.Clone(effective.ownDBNs)
	}
	for _, d := range docs {
		if err := m.convertDatabases(d); err != nil {
			return nil, err
		}
	}
	if effective != nil {
		m.ctx.Databases = slices.Clone(effective.ownDBNs)
	}
	effectiveStores := map[string]storeTarget{}
	if effective != nil {
		for id, node := range effective.storemaps {
			effectiveStores[id] = storeTarget{doc: effective, node: node}
		}
	}
	for _, d := range docs {
		if err := m.convertMainWorktree(d, effectiveStores); err != nil {
			return nil, err
		}
	}
	for _, d := range docs {
		if err := m.convertHooks(d); err != nil {
			return nil, err
		}
		if err := m.convertFiles(d); err != nil {
			return nil, err
		}
		if err := applyPortAdds(d); err != nil {
			return nil, err
		}
	}
	for _, d := range docs {
		if err := m.convertTokensDoc(d); err != nil {
			return nil, err
		}
	}
	return renderMigrated(docs)
}

func prepareMigrateDocs(files []MigrateFile) ([]*migrateDoc, *migrateDoc, error) {
	docs := make([]*migrateDoc, len(files))
	for i, f := range files {
		d := &migrateDoc{path: f.Path, body: f.Body}
		if len(bytes.TrimSpace(f.Body)) > 0 {
			if err := yaml.Unmarshal(f.Body, &d.doc); err != nil {
				return nil, nil, fmt.Errorf("parse %s: %w", f.Path, err)
			}
			d.root = migrateRoot(&d.doc)
		}
		docs[i] = d
	}
	var effective *migrateDoc
	for _, d := range docs {
		if d.root == nil {
			continue
		}
		seq, ok := directSequence(d.root, "databases")
		if !ok {
			continue
		}
		names, err := oldDBRawNames(seq, d.path)
		if err != nil {
			return nil, nil, err
		}
		d.ownIDs = deriveStoreIDs(names)
		d.ownDBNs = make([]MigrateDatabase, len(names))
		for i, name := range names {
			d.ownDBNs[i] = MigrateDatabase{ID: d.ownIDs[i], Name: name}
		}
		d.haveDBs = true
		d.storemaps = make(map[string]*yaml.Node, len(names))
		effective = d
	}
	return docs, effective, nil
}

func renderMigrated(docs []*migrateDoc) ([]MigratedFile, error) {
	out := make([]MigratedFile, len(docs))
	for i, d := range docs {
		body := d.body
		if d.mutated {
			b, err := yaml_patch.Marshal(&d.doc)
			if err != nil {
				return nil, fmt.Errorf("encode %s: %w", d.path, err)
			}
			body = b
		}
		out[i] = MigratedFile{Path: d.path, Body: body, Changed: d.mutated, Warnings: d.warnings}
	}
	return out, nil
}

type storeTarget struct {
	doc  *migrateDoc
	node *yaml.Node
}

func migrateRoot(doc *yaml.Node) *yaml.Node {
	if doc == nil {
		return nil
	}
	root := dealias(doc)
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return nil
		}
		root = dealias(root.Content[0])
	}
	if root.Kind != yaml.MappingNode {
		return nil
	}
	return root
}

func directSequence(root *yaml.Node, key string) (*yaml.Node, bool) {
	idx := mappingIndex(root, key)
	if idx < 0 {
		return nil, false
	}
	v := dealias(root.Content[idx+1])
	if v.Kind != yaml.SequenceNode {
		return nil, false
	}
	return v, true
}

func mappingIndex(m *yaml.Node, key string) int {
	if m == nil {
		return -1
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if dealias(m.Content[i]).Value == key {
			return i
		}
	}
	return -1
}

func mappingValueNode(m *yaml.Node, key string) *yaml.Node {
	idx := mappingIndex(m, key)
	if idx < 0 {
		return nil
	}
	return m.Content[idx+1]
}

func lookupValue(m *yaml.Node, key string) *yaml.Node {
	for _, e := range mappingEntries(dealias(m)) {
		if e.key.Value == key {
			return e.value
		}
	}
	return nil
}

func removeMappingKey(m *yaml.Node, key string) (*yaml.Node, bool) {
	idx := mappingIndex(m, key)
	if idx < 0 {
		return nil, false
	}
	v := m.Content[idx+1]
	m.Content = append(m.Content[:idx], m.Content[idx+2:]...)
	return v, true
}

func appendMappingPair(m *yaml.Node, key string, value *yaml.Node) {
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func setMappingValue(m *yaml.Node, key string, value *yaml.Node) bool {
	idx := mappingIndex(m, key)
	if idx < 0 {
		return false
	}
	m.Content[idx+1] = value
	return true
}

func insertMappingPairAfter(m *yaml.Node, idx int, key string, value *yaml.Node) {
	pos := min(idx+2, len(m.Content))
	m.Content = slices.Insert(m.Content, pos, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func insertMappingPairBefore(m *yaml.Node, idx int, key string, value *yaml.Node) {
	m.Content = slices.Insert(m.Content, idx, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func stringScalar(v string) *yaml.Node {
	n := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
	if strings.HasPrefix(v, "{") || strings.HasPrefix(v, "[") || strings.HasPrefix(v, "*") || strings.HasPrefix(v, "&") {
		n.Style = yaml.DoubleQuotedStyle
	}
	return n
}

func intScalar(v int) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(v)}
}

func boolScalar(v bool) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(v)}
}

func cloneNode(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.AliasNode {
		return &yaml.Node{
			Kind: yaml.AliasNode, Value: n.Value, Alias: n.Alias,
			HeadComment: n.HeadComment, LineComment: n.LineComment, FootComment: n.FootComment,
		}
	}
	c := *n
	c.Anchor = ""
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, child := range n.Content {
		c.Content[i] = cloneNode(child)
	}
	return &c
}

func expandMergedRenamed(m *yaml.Node, renamed map[string]bool, d *migrateDoc, line int) {
	if m == nil || m.Kind != yaml.MappingNode {
		return
	}
	hasMerge := false
	carries := false
	mergeLine := line
	for i := 0; i+1 < len(m.Content); i += 2 {
		if dealias(m.Content[i]).ShortTag() != mergeTag {
			continue
		}
		hasMerge = true
		mergeLine = m.Content[i].Line
		for _, e := range mergedMappingEntries(m.Content[i+1]) {
			if renamed[e.key.Value] {
				carries = true
				break
			}
		}
		if carries {
			break
		}
	}
	if !hasMerge || !carries {
		return
	}
	explicit := map[string]bool{}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if dealias(m.Content[i]).ShortTag() != mergeTag {
			explicit[dealias(m.Content[i]).Value] = true
		}
	}
	added := map[string]bool{}
	out := make([]*yaml.Node, 0, len(m.Content))
	for i := 0; i+1 < len(m.Content); i += 2 {
		key := m.Content[i]
		if dealias(key).ShortTag() == mergeTag {
			for _, e := range mergedMappingEntries(m.Content[i+1]) {
				if explicit[e.key.Value] || added[e.key.Value] {
					continue
				}
				added[e.key.Value] = true
				out = append(out, cloneNode(e.key), cloneNode(e.value))
			}
			continue
		}
		out = append(out, key, m.Content[i+1])
	}
	m.Content = out
	if d != nil {
		d.warnings = append(d.warnings, fmt.Sprintf("line %d: expanded YAML merge key (<<) because a merged field is renamed", mergeLine))
	}
}

func mergedMappingEntries(node *yaml.Node) []nodePair {
	node = dealias(node)
	if node.Kind == yaml.SequenceNode {
		out := make([]nodePair, 0, len(node.Content))
		for _, item := range node.Content {
			out = append(out, mappingEntries(dealias(item))...)
		}
		return out
	}
	return mappingEntries(node)
}

var defaultStoreRenamed = map[string]bool{
	"name_template": true, "key_prefix": true, "branch_scoped": true,
	"test_clones": true, "ephemeral_server": true,
}

var mainOverlayRenamed = map[string]bool{
	"name_template": true, "key_prefix": true, "test_clones": true, "fanout": true,
}

var hookTriggerRenamed = map[string]bool{
	"create-before-engines":    true,
	"on-create-before-engines": true,
	"create-after-engines":     true,
	"delete-before-engines":    true,
	"delete-after-engines":     true,
	"reset-after-engines":      true,
	"file-change":              true,
}

var migrateRenamedKeys = func() map[string]bool {
	out := map[string]bool{
		"databases": true, "patches": true, "links": true, "copies": true,
	}
	for _, set := range []map[string]bool{defaultStoreRenamed, mainOverlayRenamed, hookTriggerRenamed} {
		for k := range set {
			out[k] = true
		}
	}
	return out
}()

func preExpandRenamed(d *migrateDoc) {
	if d.root == nil {
		return
	}
	seen := map[*yaml.Node]bool{}
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil || n.Kind == yaml.AliasNode {
			return
		}
		n = dealias(n)
		if seen[n] {
			return
		}
		seen[n] = true
		switch n.Kind {
		case yaml.MappingNode:
			expandMergedRenamed(n, migrateRenamedKeys, d, n.Line)
			for i := 0; i+1 < len(n.Content); i += 2 {
				walk(n.Content[i+1])
			}
		case yaml.SequenceNode:
			for _, child := range n.Content {
				walk(child)
			}
		default:
		}
	}
	walk(d.root)
}

func oldDBRawNames(seq *yaml.Node, path string) ([]string, error) {
	names := make([]string, 0, len(seq.Content))
	for i, item := range seq.Content {
		m := dealias(item)
		if m.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%s: databases[%d] (line %d): want a mapping", path, i, m.Line)
		}
		names = append(names, oldDBRawName(m))
	}
	return names, nil
}

func oldDBRawName(m *yaml.Node) string {
	if v := lookupValue(m, "name_template"); v != nil {
		if s, ok := scalarString(v); ok && s != "" {
			return s
		}
	}
	if v := lookupValue(m, "key_prefix"); v != nil {
		if s, ok := scalarString(v); ok && s != "" {
			return s
		}
	}
	return ""
}

func scalarString(n *yaml.Node) (string, bool) {
	n = dealias(n)
	if n == nil || n.Kind != yaml.ScalarNode {
		return "", false
	}
	return n.Value, true
}

var slugTokenPattern = regexp.MustCompile(`_*-?\{slug(?:_dash)?\}_*`)

func deriveStoreIDs(names []string) []string {
	seen := map[string]int{}
	ids := make([]string, len(names))
	for i, name := range names {
		base := storeIDBase(name)
		seen[base]++
		if seen[base] == 1 {
			ids[i] = base
			continue
		}
		for n := seen[base]; ; n++ {
			cand := base + "_" + strconv.Itoa(n)
			if _, exists := seen[cand]; !exists {
				seen[cand] = 1
				ids[i] = cand
				break
			}
		}
	}
	return ids
}

func storeIDBase(name string) string {
	s := slugTokenPattern.ReplaceAllString(name, "")
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "store"
	}
	if out[0] < 'a' || out[0] > 'z' {
		out = "store_" + out
	}
	return out
}

func (m *migrator) convertDatabases(d *migrateDoc) error {
	if d.root == nil {
		return nil
	}
	idx := mappingIndex(d.root, "databases")
	if idx < 0 {
		return nil
	}
	seq := dealias(d.root.Content[idx+1])
	if seq.Kind != yaml.SequenceNode {
		return fmt.Errorf("%s: databases (line %d): want a sequence", d.path, seq.Line)
	}
	if len(seq.Content) != len(d.ownIDs) {
		return fmt.Errorf("%s: databases: internal id count %d does not match %d entries", d.path, len(d.ownIDs), len(seq.Content))
	}
	stores := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for i, item := range seq.Content {
		id := d.ownIDs[i]
		target := dealias(item)
		if target.Kind != yaml.MappingNode {
			return fmt.Errorf("%s: databases[%d] (line %d): want a mapping", d.path, i, target.Line)
		}
		if err := m.convertStoreMapping(d, target, id); err != nil {
			return err
		}
		key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: id}
		if item.HeadComment != "" {
			key.HeadComment = item.HeadComment
			item.HeadComment = ""
		}
		if item.LineComment != "" {
			key.LineComment = item.LineComment
			item.LineComment = ""
		}
		stores.Content = append(stores.Content, key, item)
		d.storemaps[id] = target
	}
	d.mutated = true
	storesIdx := mappingIndex(d.root, "stores")
	if storesIdx >= 0 && dealias(d.root.Content[storesIdx+1]).Kind == yaml.MappingNode {
		existing := dealias(d.root.Content[storesIdx+1])
		for i := 0; i+1 < len(stores.Content); i += 2 {
			if mappingIndex(existing, stores.Content[i].Value) < 0 {
				existing.Content = append(existing.Content, stores.Content[i], stores.Content[i+1])
			}
		}
		d.root.Content = append(d.root.Content[:idx], d.root.Content[idx+2:]...)
		return nil
	}
	d.root.Content[idx].Value = "stores"
	d.root.Content[idx+1] = stores
	return nil
}

func (m *migrator) convertStoreMapping(d *migrateDoc, s *yaml.Node, id string) error {
	if m.seen[s] {
		return nil
	}
	m.seen[s] = true
	expandMergedRenamed(s, defaultStoreRenamed, d, s.Line)
	oldName := oldDBRawName(s)
	renameStoreName(s, d)
	if err := convertBranchScoped(s, d, id); err != nil {
		return err
	}
	if err := convertTestClones(s, d, id, oldName); err != nil {
		return err
	}
	return convertEphemeralServer(s, d, id)
}

func renameStoreName(s *yaml.Node, d *migrateDoc) {
	ntIdx := mappingIndex(s, "name_template")
	kpIdx := mappingIndex(s, "key_prefix")
	switch {
	case ntIdx >= 0 && kpIdx >= 0:
		s.Content[ntIdx].Value = "name"
		s.Content = append(s.Content[:kpIdx], s.Content[kpIdx+2:]...)
		d.mutated = true
	case ntIdx >= 0:
		s.Content[ntIdx].Value = "name"
		d.mutated = true
	case kpIdx >= 0:
		s.Content[kpIdx].Value = "name"
		d.mutated = true
	}
}

func convertBranchScoped(s *yaml.Node, d *migrateDoc, id string) error {
	idx := mappingIndex(s, "branch_scoped")
	if idx < 0 {
		return nil
	}
	v := dealias(s.Content[idx+1])
	b, err := boolValue(v)
	if err != nil {
		return fmt.Errorf("%s: stores.%s.branch_scoped (line %d): %w", d.path, id, v.Line, err)
	}
	if b {
		s.Content[idx].Value = "per"
		v.Kind, v.Tag, v.Value, v.Style = yaml.ScalarNode, "!!str", "branch", 0
	} else {
		s.Content = append(s.Content[:idx], s.Content[idx+2:]...)
	}
	d.mutated = true
	return nil
}

func convertTestClones(s *yaml.Node, d *migrateDoc, id, oldName string) error {
	idx := mappingIndex(s, "test_clones")
	if idx < 0 {
		return nil
	}
	tc := dealias(s.Content[idx+1])
	if tc.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: stores.%s.test_clones (line %d): want a mapping", d.path, id, tc.Line)
	}
	var clonesKey, clonesVal, nameKey, nameVal *yaml.Node
	for _, e := range mappingEntries(tc) {
		switch e.key.Value {
		case "clones":
			clonesKey, clonesVal = e.key, e.value
		case "name_template":
			nameKey, nameVal = e.key, e.value
		}
	}
	nameTemplate, _ := scalarString(nameVal)
	defaultName := nameTemplate == "" || nameTemplate == oldName+"_test_{n}"
	s.Content[idx].Value = "workers"
	if defaultName {
		if clonesVal == nil {
			clonesVal = stringScalar("auto")
		}
		s.Content[idx+1] = clonesVal
	} else {
		s.Content[idx+1] = workersMapping(clonesKey, clonesVal, nameKey, nameVal)
	}
	d.mutated = true
	return nil
}

func workersMapping(clonesKey, clonesVal, nameKey, nameVal *yaml.Node) *yaml.Node {
	w := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if clonesKey == nil {
		clonesKey = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "count"}
	} else {
		clonesKey.Value = "count"
	}
	if clonesVal == nil {
		clonesVal = stringScalar("auto")
	}
	w.Content = append(w.Content, clonesKey, clonesVal)
	if nameKey == nil {
		nameKey = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "name"}
	} else {
		nameKey.Value = "name"
	}
	w.Content = append(w.Content, nameKey, nameVal)
	return w
}

func convertEphemeralServer(s *yaml.Node, d *migrateDoc, id string) error {
	idx := mappingIndex(s, "ephemeral_server")
	if idx < 0 {
		return nil
	}
	v := dealias(s.Content[idx+1])
	b, err := boolValue(v)
	if err != nil {
		return fmt.Errorf("%s: stores.%s.ephemeral_server (line %d): %w", d.path, id, v.Line, err)
	}
	if b {
		slot := id + "_server"
		s.Content[idx].Value = "server"
		v.Kind, v.Tag, v.Value, v.Style = yaml.ScalarNode, "!!str", "private", 0
		insertMappingPairAfter(s, idx, "port", stringScalar(slot))
		d.portAdds = append(d.portAdds, slot)
		d.warnings = append(d.warnings, fmt.Sprintf(
			"line %d: stores.%s: ephemeral_server became server: private with port: %s; review the new ports.%s range",
			v.Line, id, slot, slot))
	} else {
		s.Content = append(s.Content[:idx], s.Content[idx+2:]...)
	}
	d.mutated = true
	return nil
}

func boolValue(n *yaml.Node) (bool, error) {
	n = dealias(n)
	if n == nil || n.Kind != yaml.ScalarNode {
		return false, errors.New("want true or false")
	}
	b, err := strconv.ParseBool(n.Value)
	if err != nil {
		return false, fmt.Errorf("want true or false, got %q", n.Value)
	}
	return b, nil
}

func (m *migrator) convertMainWorktree(d *migrateDoc, stores map[string]storeTarget) error {
	if d.root == nil {
		return nil
	}
	idx := mappingIndex(d.root, "main_worktree")
	if idx < 0 {
		return nil
	}
	mw := dealias(d.root.Content[idx+1])
	if mw.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: main_worktree (line %d): want a mapping", d.path, mw.Line)
	}
	dbIdx := mappingIndex(mw, "databases")
	if dbIdx < 0 {
		return nil
	}
	seq := dealias(mw.Content[dbIdx+1])
	if seq.Kind != yaml.SequenceNode {
		return fmt.Errorf("%s: main_worktree.databases (line %d): want a sequence", d.path, seq.Line)
	}
	for i, item := range seq.Content {
		if err := m.applyMainOverlay(d, stores, i, item); err != nil {
			return err
		}
	}
	mw.Content = append(mw.Content[:dbIdx], mw.Content[dbIdx+2:]...)
	d.mutated = true
	if len(mw.Content) == 0 {
		d.root.Content = append(d.root.Content[:idx], d.root.Content[idx+2:]...)
	}
	return nil
}

func (m *migrator) applyMainOverlay(d *migrateDoc, stores map[string]storeTarget, i int, item *yaml.Node) error {
	if i >= len(m.ctx.Databases) {
		return fmt.Errorf("%s: main_worktree.databases[%d] (line %d): no matching store (only %d declared)",
			d.path, i, item.Line, len(m.ctx.Databases))
	}
	db := m.ctx.Databases[i]
	target, ok := stores[db.ID]
	if !ok {
		return fmt.Errorf("%s: main_worktree.databases[%d] (line %d): store %q has no databases entry to overlay",
			d.path, i, item.Line, db.ID)
	}
	ov := dealias(item)
	if ov.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: main_worktree.databases[%d] (line %d): want a mapping", d.path, i, ov.Line)
	}
	expandMergedRenamed(ov, mainOverlayRenamed, d, ov.Line)
	mainName := m.applyOverlayMainName(target, ov)
	if tcVal := lookupValue(ov, "test_clones"); tcVal != nil {
		if err := applyOverlayTestClones(d, i, db, tcVal, mainName, target); err != nil {
			return err
		}
	}
	if foVal := lookupValue(ov, "fanout"); foVal != nil {
		applyOverlayFanout(d, i, db.ID, foVal, target.node)
	}
	return nil
}

func (m *migrator) applyOverlayMainName(target storeTarget, ov *yaml.Node) string {
	keys := []string{"name_template", "key_prefix"}
	if storeIsPrefixScoped(target.node) {
		keys = []string{"key_prefix", "name_template"}
	}
	var node *yaml.Node
	for _, key := range keys {
		if (storeIsPrefixScoped(target.node) && key != "key_prefix") ||
			(!storeIsPrefixScoped(target.node) && key == "key_prefix" && lookupValue(ov, "name_template") != nil) {
			continue
		}
		if v := lookupValue(ov, key); v != nil {
			node = v
			break
		}
	}
	if node != nil {
		if idx := mappingIndex(target.node, "main"); idx >= 0 {
			target.node.Content[idx+1] = node
		} else {
			appendMappingPair(target.node, "main", node)
		}
		target.doc.mutated = true
		return scalarStringOrEmpty(node)
	}
	if v := mappingValueNode(target.node, "main"); v != nil {
		return scalarStringOrEmpty(v)
	}
	return scalarStringOrEmpty(mappingValueNode(target.node, "name"))
}

func storeIsPrefixScoped(store *yaml.Node) bool {
	eng, ok := scalarString(mappingValueNode(store, "engine"))
	if !ok {
		return false
	}
	fam, known := engine.Canonical(eng)
	return known && fam.Scope() == engine.ScopePrefix
}

func scalarStringOrEmpty(n *yaml.Node) string {
	s, _ := scalarString(n)
	return s
}

func applyOverlayTestClones(d *migrateDoc, i int, db MigrateDatabase, tcVal *yaml.Node, mainName string, target storeTarget) error {
	tc := dealias(tcVal)
	if tc.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: main_worktree.databases[%d].test_clones (line %d): want a mapping", d.path, i, tc.Line)
	}
	var clonesVal, nameVal *yaml.Node
	for _, e := range mappingEntries(tc) {
		switch e.key.Value {
		case "clones":
			clonesVal = e.value
		case "name_template":
			nameVal = e.value
		}
	}
	overlayName, _ := scalarString(nameVal)
	derived, storeCountNode := derivedWorkersName(target.node, mainName)
	nameDiffers := overlayName != "" && overlayName != derived
	if nameDiffers {
		setOverlayWorkersName(target, clonesVal, nameVal)
		target.doc.mutated = true
		d.warnings = append(d.warnings, fmt.Sprintf(
			"line %d: main_worktree.databases[%d].test_clones.name_template differs from the store's workers; kept as stores.%s.workers.name",
			nameVal.Line,
			i,
			db.ID,
		))
	}
	overlayCount, _ := scalarString(clonesVal)
	storeCount, _ := scalarString(storeCountNode)
	if overlayCount != "" && storeCount != "" && overlayCount != storeCount {
		d.warnings = append(d.warnings, fmt.Sprintf(
			"line %d: main_worktree.databases[%d].test_clones.clones (%s) differs from stores.%s.workers.count (%s); dropped, the main worktree uses the store's workers",
			clonesVal.Line,
			i,
			overlayCount,
			db.ID,
			storeCount,
		))
	}
	return nil
}

func derivedWorkersName(store *yaml.Node, mainName string) (string, *yaml.Node) {
	derived := mainName + "_test_{n}"
	workersVal := mappingValueNode(store, "workers")
	if workersVal == nil {
		return derived, nil
	}
	w := dealias(workersVal)
	if w.Kind != yaml.MappingNode {
		return derived, w
	}
	if nv := mappingValueNode(w, "name"); nv != nil {
		if ns, ok := scalarString(nv); ok && ns != "" && ns != DefaultWorkersName {
			derived = strings.ReplaceAll(ns, "{name}", mainName)
		}
	}
	return derived, mappingValueNode(w, "count")
}

func setOverlayWorkersName(target storeTarget, clonesVal, nameVal *yaml.Node) {
	workersVal := mappingValueNode(target.node, "workers")
	if workersVal == nil {
		w := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		if clonesVal == nil {
			clonesVal = stringScalar("auto")
		}
		w.Content = append(w.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "count"}, clonesVal)
		w.Content = append(w.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "name"}, cloneNode(nameVal))
		appendMappingPair(target.node, "workers", w)
		return
	}
	w := dealias(workersVal)
	if w.Kind != yaml.MappingNode {
		wm := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		wm.Content = append(wm.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "count"}, w)
		wm.Content = append(wm.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "name"}, cloneNode(nameVal))
		setMappingValue(target.node, "workers", wm)
		return
	}
	if idx := mappingIndex(w, "name"); idx >= 0 {
		w.Content[idx+1] = cloneNode(nameVal)
	} else {
		appendMappingPair(w, "name", cloneNode(nameVal))
	}
}

func applyOverlayFanout(d *migrateDoc, i int, id string, foVal *yaml.Node, store *yaml.Node) {
	overlayFo, _ := scalarString(foVal)
	storeFo := "0"
	if sv := mappingValueNode(store, "fanout"); sv != nil {
		storeFo, _ = scalarString(sv)
	}
	if overlayFo != storeFo {
		d.warnings = append(d.warnings, fmt.Sprintf(
			"line %d: main_worktree.databases[%d].fanout (%s) differs from stores.%s.fanout (%s); dropped, the main worktree uses the store's fanout",
			foVal.Line,
			i,
			overlayFo,
			id,
			storeFo,
		))
	}
}

var hookTriggerRenames = map[string]string{
	"create-after-engines":  "ready",
	"delete-before-engines": "delete",
	"delete-after-engines":  "deleted",
	"reset-after-engines":   "reset",
	"file-change":           "change",
}

var knownSetupTools = map[string]bool{
	"composer": true, "npm": true, "pnpm": true, "yarn": true,
	"bundle": true, "pip": true, "go": true, "cargo": true,
}

func (m *migrator) convertHooks(d *migrateDoc) error {
	if d.root == nil {
		return nil
	}
	idx := mappingIndex(d.root, "hooks")
	if idx < 0 {
		return nil
	}
	hooks := dealias(d.root.Content[idx+1])
	if hooks.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: hooks (line %d): want a mapping", d.path, hooks.Line)
	}
	expandMergedRenamed(hooks, hookTriggerRenamed, d, hooks.Line)
	if err := moveLegacySetup(d, hooks); err != nil {
		return err
	}
	for oldKey, newKey := range hookTriggerRenames {
		oIdx := mappingIndex(hooks, oldKey)
		if oIdx < 0 {
			continue
		}
		if nIdx := mappingIndex(hooks, newKey); nIdx >= 0 {
			oldSeq := dealias(hooks.Content[oIdx+1])
			newSeq := dealias(hooks.Content[nIdx+1])
			if oldSeq.Kind == yaml.SequenceNode && newSeq.Kind == yaml.SequenceNode {
				newSeq.Content = append(newSeq.Content, oldSeq.Content...)
				hooks.Content = append(hooks.Content[:oIdx], hooks.Content[oIdx+2:]...)
				d.mutated = true
				continue
			}
		}
		hooks.Content[oIdx].Value = newKey
		d.mutated = true
	}
	if len(hooks.Content) == 0 {
		if hIdx := mappingIndex(d.root, "hooks"); hIdx >= 0 {
			d.root.Content = append(d.root.Content[:hIdx], d.root.Content[hIdx+2:]...)
			d.mutated = true
		}
	}
	return nil
}

func moveLegacySetup(d *migrateDoc, hooks *yaml.Node) error {
	var setup *yaml.Node
	for _, oldKey := range []string{"create-before-engines", "on-create-before-engines"} {
		val, ok := removeMappingKey(hooks, oldKey)
		if !ok {
			continue
		}
		seq := dealias(val)
		if seq.Kind != yaml.SequenceNode {
			return fmt.Errorf("%s: hooks.%s (line %d): want a sequence", d.path, oldKey, seq.Line)
		}
		if setup == nil {
			setup = setupMapping(d.root)
			d.mutated = true
		}
		for i, action := range seq.Content {
			name := uniqueSetupName(setup, setupStepName(action, i+1))
			key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}
			if action.HeadComment != "" {
				key.HeadComment = action.HeadComment
				action.HeadComment = ""
			}
			if action.LineComment != "" {
				key.LineComment = action.LineComment
				action.LineComment = ""
			}
			setup.Content = append(setup.Content, key, action)
		}
		d.mutated = true
	}
	return nil
}

func setupMapping(root *yaml.Node) *yaml.Node {
	if existing := mappingValueNode(root, "setup"); existing != nil && dealias(existing).Kind == yaml.MappingNode {
		return dealias(existing)
	}
	setup := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	hIdx := mappingIndex(root, "hooks")
	if hIdx >= 0 {
		insertMappingPairBefore(root, hIdx, "setup", setup)
	} else {
		appendMappingPair(root, "setup", setup)
	}
	return setup
}

func setupStepName(action *yaml.Node, ordinal int) string {
	fallback := fmt.Sprintf("step_%d", ordinal)
	m := dealias(action)
	if m.Kind != yaml.MappingNode {
		return fallback
	}
	run := lookupValue(m, "run")
	if run == nil {
		return fallback
	}
	fields := strings.Fields(firstRunCommand(dealias(run)))
	if len(fields) == 0 {
		return fallback
	}
	first := strings.ToLower(fields[0])
	if !knownSetupTools[first] {
		return fallback
	}
	return first
}

func firstRunCommand(run *yaml.Node) string {
	switch run.Kind {
	case yaml.ScalarNode:
		return run.Value
	case yaml.SequenceNode:
		for _, c := range run.Content {
			if c = dealias(c); c.Kind == yaml.ScalarNode {
				return c.Value
			}
		}
		return ""
	default:
		return ""
	}
}

func uniqueSetupName(setup *yaml.Node, name string) string {
	if mappingIndex(setup, name) < 0 {
		return name
	}
	for n := 2; ; n++ {
		cand := name + "_" + strconv.Itoa(n)
		if mappingIndex(setup, cand) < 0 {
			return cand
		}
	}
}

func (m *migrator) convertFiles(d *migrateDoc) error {
	if d.root == nil {
		return nil
	}
	wtIdx := mappingIndex(d.root, "worktrees")
	var linksVal, copiesVal *yaml.Node
	wtOriginallyEmpty := false
	if wtIdx >= 0 {
		wt := dealias(d.root.Content[wtIdx+1])
		if wt.Kind == yaml.MappingNode {
			linksVal, _ = removeMappingKey(wt, "links")
			copiesVal, _ = removeMappingKey(wt, "copies")
			if (linksVal != nil || copiesVal != nil) && len(wt.Content) == 0 {
				wtOriginallyEmpty = true
			}
		}
	}
	patchesIdx := mappingIndex(d.root, "patches")
	var patchesVal *yaml.Node
	if patchesIdx >= 0 {
		patchesVal = d.root.Content[patchesIdx+1]
	}
	if linksVal == nil && copiesVal == nil && patchesVal == nil {
		return nil
	}
	files := ensureFilesMapping(d, wtIdx, wtOriginallyEmpty, patchesIdx)
	if linksVal != nil {
		if err := addFileListEntries(d, files, linksVal, "link"); err != nil {
			return err
		}
	}
	if copiesVal != nil {
		if err := addFileListEntries(d, files, copiesVal, "copy"); err != nil {
			return err
		}
	}
	if patchesVal != nil {
		if err := m.addPatches(d, files, patchesVal); err != nil {
			return err
		}
		if patchesIdx >= 0 && mappingIndex(d.root, "files") != patchesIdx && mappingIndex(d.root, "patches") >= 0 {
			pIdx := mappingIndex(d.root, "patches")
			d.root.Content = append(d.root.Content[:pIdx], d.root.Content[pIdx+2:]...)
			d.mutated = true
		}
	}
	removeEmptyWorktrees(d)
	return nil
}

func removeEmptyWorktrees(d *migrateDoc) {
	wIdx := mappingIndex(d.root, "worktrees")
	if wIdx < 0 {
		return
	}
	wt := dealias(d.root.Content[wIdx+1])
	if wt.Kind == yaml.MappingNode && len(wt.Content) == 0 {
		d.root.Content = append(d.root.Content[:wIdx], d.root.Content[wIdx+2:]...)
		d.mutated = true
	}
}

func ensureFilesMapping(d *migrateDoc, wtIdx int, wtOriginallyEmpty bool, patchesIdx int) *yaml.Node {
	filesIdx := mappingIndex(d.root, "files")
	switch {
	case filesIdx >= 0 && dealias(d.root.Content[filesIdx+1]).Kind == yaml.MappingNode:
		return dealias(d.root.Content[filesIdx+1])
	case patchesIdx >= 0 && filesIdx < 0:
		files := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		d.root.Content[patchesIdx].Value = "files"
		d.root.Content[patchesIdx+1] = files
		d.mutated = true
		return files
	default:
		files := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		insertAt := len(d.root.Content)
		switch {
		case wtIdx >= 0 && wtOriginallyEmpty:
			insertAt = wtIdx
		case wtIdx >= 0:
			insertAt = wtIdx + 2
		}
		insertAt = min(insertAt, len(d.root.Content))
		d.root.Content = slices.Insert(d.root.Content, insertAt,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "files"}, files)
		d.mutated = true
		return files
	}
}

func addFileListEntries(d *migrateDoc, files *yaml.Node, val *yaml.Node, mode string) error {
	seq := dealias(val)
	if seq.Kind != yaml.SequenceNode {
		return fmt.Errorf("%s: files list (line %d): want a sequence of paths", d.path, seq.Line)
	}
	for _, item := range seq.Content {
		path, ok := scalarString(item)
		if !ok {
			return fmt.Errorf("%s: worktrees.%ss entry (line %d): want a path string", d.path, mode, item.Line)
		}
		if mappingIndex(files, path) >= 0 {
			continue
		}
		key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: path}
		if item.HeadComment != "" {
			key.HeadComment = item.HeadComment
		}
		if item.LineComment != "" {
			key.LineComment = item.LineComment
		}
		files.Content = append(files.Content, key, stringScalar(mode))
		d.mutated = true
	}
	return nil
}

func (m *migrator) addPatches(d *migrateDoc, files *yaml.Node, val *yaml.Node) error {
	seq := dealias(val)
	if seq.Kind != yaml.SequenceNode {
		return fmt.Errorf("%s: patches (line %d): want a sequence", d.path, seq.Line)
	}
	nameRefs := map[string]string{}
	for _, db := range m.ctx.Databases {
		if db.Name != "" {
			if _, ok := nameRefs[db.Name]; !ok {
				nameRefs[db.Name] = db.ID
			}
		}
	}
	for _, item := range seq.Content {
		if err := addPatch(d, files, item, nameRefs); err != nil {
			return err
		}
	}
	return nil
}

func addPatch(d *migrateDoc, files *yaml.Node, item *yaml.Node, nameRefs map[string]string) error {
	pm := dealias(item)
	if pm.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: patches entry (line %d): want a mapping", d.path, pm.Line)
	}
	fileNode, fields := splitPatchEntry(pm)
	if fileNode == nil {
		return fmt.Errorf("%s: patches entry (line %d): file is required", d.path, pm.Line)
	}
	path, ok := scalarString(fileNode)
	if !ok || path == "" {
		return fmt.Errorf("%s: patches entry (line %d): file must be a path string", d.path, fileNode.Line)
	}
	rule := patchRule(files, item, path)
	for _, e := range fields {
		if err := mergePatchField(d, rule, path, e, nameRefs); err != nil {
			return err
		}
	}
	d.mutated = true
	return nil
}

func splitPatchEntry(pm *yaml.Node) (*yaml.Node, []nodePair) {
	var fileNode *yaml.Node
	var fields []nodePair
	for _, e := range mappingEntries(pm) {
		if e.key.Value == "file" {
			fileNode = e.value
			continue
		}
		fields = append(fields, e)
	}
	return fileNode, fields
}

func patchRule(files *yaml.Node, item *yaml.Node, path string) *yaml.Node {
	if existingIdx := mappingIndex(files, path); existingIdx >= 0 {
		ev := dealias(files.Content[existingIdx+1])
		if ev.Kind == yaml.MappingNode {
			return ev
		}
		rule := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		if ev.Kind == yaml.ScalarNode && ev.Value == "copy" {
			rule.Content = append(rule.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "copy"}, boolScalar(true))
		}
		files.Content[existingIdx+1] = rule
		return rule
	}
	rule := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if copyGlobCovers(files, path) {
		rule.Content = append(rule.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "copy"}, boolScalar(true))
	}
	key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: path}
	if item.HeadComment != "" {
		key.HeadComment = item.HeadComment
	}
	if item.LineComment != "" {
		key.LineComment = item.LineComment
	}
	files.Content = append(files.Content, key, rule)
	return rule
}

func mergePatchField(d *migrateDoc, rule *yaml.Node, path string, e nodePair, nameRefs map[string]string) error {
	switch e.key.Value {
	case "format":
		if idx := mappingIndex(rule, "format"); idx >= 0 {
			rule.Content[idx+1] = cloneNode(e.value)
		} else {
			rule.Content = append(rule.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "format"}, cloneNode(e.value))
		}
		return nil
	case "set":
		setVal := dealias(e.value)
		if setVal.Kind != yaml.MappingNode {
			return fmt.Errorf("%s: patches %s set (line %d): want a mapping", d.path, path, setVal.Line)
		}
		mergePatchSet(rule, convertPatchSetTokens(setVal, nameRefs))
		return nil
	default:
		return fmt.Errorf("%s: patches %s (line %d): unknown key %q", d.path, path, e.key.Line, e.key.Value)
	}
}

func mergePatchSet(rule, setVals *yaml.Node) {
	if idx := mappingIndex(rule, "set"); idx >= 0 && dealias(rule.Content[idx+1]).Kind == yaml.MappingNode {
		dest := dealias(rule.Content[idx+1])
		for k := 0; k+1 < len(setVals.Content); k += 2 {
			if di := mappingIndex(dest, dealias(setVals.Content[k]).Value); di >= 0 {
				dest.Content[di+1] = setVals.Content[k+1]
			} else {
				dest.Content = append(dest.Content, setVals.Content[k], setVals.Content[k+1])
			}
		}
		return
	}
	if idx := mappingIndex(rule, "set"); idx >= 0 {
		rule.Content[idx+1] = setVals
		return
	}
	rule.Content = append(rule.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "set"}, setVals)
}

func copyGlobCovers(files *yaml.Node, path string) bool {
	for i := 0; i+1 < len(files.Content); i += 2 {
		key := dealias(files.Content[i]).Value
		val := dealias(files.Content[i+1])
		if !HasGlobMeta(key) || val.Kind != yaml.ScalarNode || val.Value != "copy" {
			continue
		}
		if ok, err := doublestar.Match(key, path); err == nil && ok {
			return true
		}
	}
	return false
}

func convertPatchSetTokens(setVal *yaml.Node, refs map[string]string) *yaml.Node {
	if len(refs) == 0 {
		return setVal
	}
	out := cloneNode(setVal)
	out.Anchor = setVal.Anchor
	for i := 0; i+1 < len(out.Content); i += 2 {
		val := out.Content[i+1]
		raw, ok := scalarString(val)
		if !ok {
			continue
		}
		if id, matched := refs[raw]; matched {
			out.Content[i+1] = stringScalar("{store." + id + ".name}")
		}
	}
	return out
}

func applyPortAdds(d *migrateDoc) error {
	if len(d.portAdds) == 0 || d.root == nil {
		return nil
	}
	portsIdx := mappingIndex(d.root, "ports")
	var ports *yaml.Node
	if portsIdx >= 0 {
		ports = dealias(d.root.Content[portsIdx+1])
		if ports.Kind != yaml.MappingNode {
			return fmt.Errorf("%s: ports (line %d): want a mapping", d.path, ports.Line)
		}
	} else {
		ports = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		appendMappingPair(d.root, "ports", ports)
		d.mutated = true
	}
	type interval struct{ lo, hi int }
	var occupied []interval
	for i := 0; i+1 < len(ports.Content); i += 2 {
		pv := dealias(ports.Content[i+1])
		if lo, hi, ok := parsePortRangeNode(pv); ok {
			occupied = append(occupied, interval{lo, hi})
		}
		if main, ok := portMainNode(pv); ok {
			occupied = append(occupied, interval{main, main})
		}
	}
	for _, slot := range d.portAdds {
		if mappingIndex(ports, slot) >= 0 {
			continue
		}
		start := 0
		for cand := 20000; cand+99 <= 65535; cand += 100 {
			overlaps := false
			for _, iv := range occupied {
				if cand <= iv.hi && cand+99 >= iv.lo {
					overlaps = true
					break
				}
			}
			if !overlaps {
				start = cand
				break
			}
		}
		if start == 0 {
			return fmt.Errorf("%s: ports.%s: no free 100-port range left for the private server", d.path, slot)
		}
		seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle}
		seq.Content = append(seq.Content, intScalar(start), intScalar(start+99))
		appendMappingPair(ports, slot, seq)
		occupied = append(occupied, interval{start, start + 99})
		d.mutated = true
	}
	return nil
}

func portMainNode(n *yaml.Node) (int, bool) {
	n = dealias(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return 0, false
	}
	m := mappingValueNode(n, "main")
	if m == nil {
		return 0, false
	}
	return scalarInt(m)
}

func parsePortRangeNode(n *yaml.Node) (lo, hi int, ok bool) {
	n = dealias(n)
	switch n.Kind {
	case yaml.SequenceNode:
		if len(n.Content) != 2 {
			return 0, 0, false
		}
		a, ok1 := scalarInt(n.Content[0])
		b, ok2 := scalarInt(n.Content[1])
		if !ok1 || !ok2 {
			return 0, 0, false
		}
		return a, b, true
	case yaml.MappingNode:
		if r := mappingValueNode(n, "range"); r != nil {
			return parsePortRangeNode(r)
		}
	default:
	}
	return 0, 0, false
}

func scalarInt(n *yaml.Node) (int, bool) {
	n = dealias(n)
	if n == nil || n.Kind != yaml.ScalarNode {
		return 0, false
	}
	v, err := strconv.Atoi(n.Value)
	if err != nil {
		return 0, false
	}
	return v, true
}

func (m *migrator) convertTokensDoc(d *migrateDoc) error {
	if d.root == nil {
		return nil
	}
	return m.convertTokensNode(d, d.root)
}

func (m *migrator) convertTokensNode(d *migrateDoc, n *yaml.Node) error {
	n = dealias(n)
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if err := m.convertTokensNode(d, n.Content[i+1]); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for _, child := range n.Content {
			if err := m.convertTokensNode(d, child); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		if !strings.ContainsAny(n.Value, "{}") {
			return nil
		}
		converted, err := convertTokenString(n.Value, m.ctx)
		if err != nil {
			return fmt.Errorf("%s: line %d: %w", d.path, n.Line, err)
		}
		if converted != n.Value {
			n.Value = converted
			if strings.HasPrefix(converted, "{") && n.Style == 0 {
				n.Style = yaml.DoubleQuotedStyle
			}
			d.mutated = true
		}
	case yaml.AliasNode:
	default:
	}
	return nil
}

func convertTokenString(s string, ctx MigrateContext) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	changed := false
	for i := 0; i < len(s); {
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			end := strings.IndexByte(s[i+2:], '}')
			if end >= 0 {
				b.WriteString(s[i : i+2+end+1])
				i += 2 + end + 1
				continue
			}
		}
		if s[i] == '{' {
			end := strings.IndexByte(s[i+1:], '}')
			if end >= 0 {
				key := s[i+1 : i+1+end]
				repl, ok, err := replacedToken(key, ctx)
				if err != nil {
					return "", err
				}
				if ok {
					b.WriteByte('{')
					b.WriteString(repl)
					b.WriteByte('}')
					i += 2 + end
					changed = true
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	if !changed {
		return s, nil
	}
	return b.String(), nil
}

func replacedToken(key string, ctx MigrateContext) (string, bool, error) {
	switch key {
	case "target_db":
		return "name", true, nil
	case "target_host":
		return "host", true, nil
	case "target_port":
		return "port", true, nil
	}
	if slot, ok := strings.CutPrefix(key, "port_"); ok && slot != "" {
		return "port." + slot, true, nil
	}
	for _, p := range []struct {
		prefix string
		field  string
	}{
		{"db_host:", "host"},
		{"db_port:", "port"},
		{"db:", "name"},
	} {
		idxStr, ok := strings.CutPrefix(key, p.prefix)
		if !ok {
			continue
		}
		idx, err := strconv.Atoi(idxStr)
		if err != nil {
			return "", false, fmt.Errorf("token {%s}: %q is not a database index", key, idxStr)
		}
		if idx < 0 || idx >= len(ctx.Databases) {
			return "", false, fmt.Errorf("token {%s}: databases has %d entries", key, len(ctx.Databases))
		}
		return "store." + ctx.Databases[idx].ID + "." + p.field, true, nil
	}
	return "", false, nil
}
