package schema

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/engine"
)

func TestRenderProducesObjectSchema(t *testing.T) {
	b, err := Render()
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("rendered schema is not valid JSON: %v", err)
	}
	if s["$schema"] == nil {
		t.Errorf("missing $schema declaration")
	}
}

// renderedEngineEnum digs `properties.stores → $defs.StoreConfig
// → properties.engine → enum` out of the rendered schema.
func renderedEngineEnum(t *testing.T) []string {
	t.Helper()
	b, err := Render()
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Defs struct {
			StoreConfig struct {
				Properties struct {
					Engine struct {
						Enum []string `json:"enum"`
					} `json:"engine"`
				} `json:"properties"`
			} `json:"StoreConfig"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("rendered schema is not valid JSON: %v", err)
	}
	return s.Defs.StoreConfig.Properties.Engine.Enum
}

// TestEngineEnumTracksEngineKnown pins the schema's engine enum to
// engine.Known so the two can't drift — a new alias added to Known
// lands in schemas/treeman.schema.json on the next sync-schema with no
// hand edit, and a config-side hand edit can't desync from validation.
func TestEngineEnumTracksEngineKnown(t *testing.T) {
	got := renderedEngineEnum(t)
	if !reflect.DeepEqual(got, engine.Known) {
		t.Errorf("schema engine enum diverges from engine.Known:\nschema: %v\nKnown:  %v", got, engine.Known)
	}
}

// TestEngineEnumOverwritesReflectedValue proves the enum is injected
// (not appended to a stale literal): whatever the reflector starts
// from ends up exactly engine.Known.
func TestEngineEnumOverwritesReflectedValue(t *testing.T) {
	s := Reflect()
	dbDef, ok := s.Definitions["StoreConfig"]
	if !ok {
		t.Fatal("no StoreConfig definition in reflected schema")
	}
	engineProp, ok := dbDef.Properties.Get("engine")
	if !ok {
		t.Fatal("no engine property on StoreConfig")
	}
	engineProp.Enum = []any{"stale-alias", engine.Known[0]}
	injectEngineEnum(s)
	got := make([]string, 0, len(engine.Known))
	for _, v := range engineProp.Enum {
		s, ok := v.(string)
		if !ok {
			t.Fatalf("enum entry is %T, want string", v)
		}
		got = append(got, s)
	}
	if !reflect.DeepEqual(got, engine.Known) {
		t.Errorf("injected enum diverges from engine.Known: %v", got)
	}
}

// TestStoresSchemaShape pins the `stores:` map: its keys follow the id
// pattern validation enforces, its values are StoreConfig, and the
// StoreConfig definition carries the new keys and none of the removed
// ones.
func TestStoresSchemaShape(t *testing.T) {
	b, err := Render()
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Properties struct {
			Stores struct {
				Type          string `json:"type"`
				PropertyNames struct {
					Pattern string `json:"pattern"`
				} `json:"propertyNames"`
				AdditionalProperties struct {
					AnyOf []struct {
						Ref  string `json:"$ref"`
						Type string `json:"type"`
					} `json:"anyOf"`
				} `json:"additionalProperties"`
			} `json:"stores"`
			Ports struct {
				PropertyNames struct {
					Pattern string `json:"pattern"`
				} `json:"propertyNames"`
			} `json:"ports"`
		} `json:"properties"`
		Defs struct {
			StoreConfig struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"StoreConfig"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("rendered schema is not valid JSON: %v", err)
	}
	stores := s.Properties.Stores
	if stores.Type != "object" {
		t.Errorf("stores type = %q, want object", stores.Type)
	}
	if stores.PropertyNames.Pattern != config.IDPattern.String() {
		t.Errorf("stores propertyNames pattern = %q, want %q", stores.PropertyNames.Pattern, config.IDPattern)
	}
	if got := s.Properties.Ports.PropertyNames.Pattern; got != config.IDPattern.String() {
		t.Errorf("ports propertyNames pattern = %q, want %q", got, config.IDPattern)
	}
	if got := stores.AdditionalProperties.AnyOf; len(got) != 2 || got[0].Ref != "#/$defs/StoreConfig" || got[1].Type != "null" {
		t.Errorf("stores values = %+v, want #/$defs/StoreConfig or null", got)
	}
	props := s.Defs.StoreConfig.Properties
	for _, k := range []string{"engine", "name", "main", "per", "workers", "server", "port", "capture"} {
		if _, ok := props[k]; !ok {
			t.Errorf("StoreConfig schema missing %q", k)
		}
	}
	for _, k := range []string{"name_template", "key_prefix", "branch_scoped", "test_clones", "ephemeral_server"} {
		if _, ok := props[k]; ok {
			t.Errorf("StoreConfig schema still carries removed %q", k)
		}
	}
}

func TestServicesSchemaShape(t *testing.T) {
	s := Reflect()
	services, ok := s.Properties.Get("services")
	if !ok {
		t.Fatal("schema has no services property")
	}
	if services.PropertyNames == nil || services.PropertyNames.Pattern != config.ServiceIDPattern.String() {
		t.Errorf("services propertyNames = %+v, want pattern %q", services.PropertyNames, config.ServiceIDPattern)
	}
	if services.AdditionalProperties == nil || len(services.AdditionalProperties.AnyOf) != 2 ||
		services.AdditionalProperties.AnyOf[0].Ref != "#/$defs/ServiceConfig" ||
		services.AdditionalProperties.AnyOf[1].Type != "null" {
		t.Errorf("services values = %+v, want #/$defs/ServiceConfig or null", services.AdditionalProperties)
	}
	def, ok := s.Definitions["ServiceConfig"]
	if !ok {
		t.Fatal("schema has no ServiceConfig definition")
	}
	for _, k := range []string{"run", "port", "with", "idle", "ready", "stop", "cwd", "env"} {
		if _, ok := def.Properties.Get(k); !ok {
			t.Errorf("ServiceConfig schema missing %q", k)
		}
	}
	idle, ok := def.Properties.Get("idle")
	if !ok {
		t.Fatal("ServiceConfig schema has no idle property")
	}
	if idle.Ref != "" {
		ref := idle.Ref
		idle, ok = s.Definitions[strings.TrimPrefix(ref, "#/$defs/")]
		if !ok {
			t.Fatalf("idle ref %q has no definition", ref)
		}
	}
	var never, duration bool
	for _, alt := range idle.OneOf {
		for _, v := range alt.Enum {
			if v == "never" {
				never = true
			}
		}
		if alt.Pattern != "" {
			duration = true
		}
	}
	if !never || !duration {
		t.Errorf("idle schema = %+v, want oneOf never and a positive duration", idle)
	}
}

// scopedKeys renders the scoped schema and returns its top-level
// property names as a set.
func scopedKeys(t *testing.T, scope Scope) map[string]bool {
	t.Helper()
	b, err := RenderScoped(scope)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("scoped schema not valid JSON: %v", err)
	}
	out := make(map[string]bool, len(s.Properties))
	for k := range s.Properties {
		out[k] = true
	}
	return out
}

func TestReflectScopedGlobalDropsRepoOnlyKeys(t *testing.T) {
	g := scopedKeys(t, ScopeGlobal)
	// Global-only + both keys present.
	for _, k := range []string{"daemon", "snapshots", "logs", "status", "notifications", "connections", "auto_fetch"} {
		if !g[k] {
			t.Errorf("global schema missing expected key %q", k)
		}
	}
	// Repo-only keys dropped.
	for _, k := range []string{"stores", "files", "setup", "hooks", "services", "main_worktree", "env_sources"} {
		if g[k] {
			t.Errorf("global schema should not contain repo-only key %q", k)
		}
	}
}

func TestReflectScopedRepoDropsGlobalOnlyKeys(t *testing.T) {
	r := scopedKeys(t, ScopeRepo)
	// Repo-only + both keys present.
	for _, k := range []string{"stores", "files", "setup", "hooks", "services", "main_worktree", "env_sources", "connections", "worktrees"} {
		if !r[k] {
			t.Errorf("repo schema missing expected key %q", k)
		}
	}
	// Global-only keys dropped.
	for _, k := range []string{"daemon", "snapshots", "logs", "status", "notifications"} {
		if r[k] {
			t.Errorf("repo schema should not contain global-only key %q", k)
		}
	}
}

func TestReflectScopedFullEqualsReflect(t *testing.T) {
	full := scopedKeys(t, ScopeFull)
	if want := len(config.FieldScopes()); len(full) != want {
		t.Errorf("full scope = %d top-level keys, want %d", len(full), want)
	}
}

func TestInstallGlobalWritesScopedSchemaAndModeline(t *testing.T) {
	// Point the global config dir at a temp location so the install
	// doesn't touch the real ~/.config.
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	// Seed a global config so the modeline has a file to land in.
	globalCfg := filepath.Join(cfgDir, "treeman", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(globalCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(globalCfg, []byte("daemon:\n  log_level: info\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resolved, _, err := Install("", TargetGlobal)
	if err != nil {
		t.Fatal(err)
	}
	// Installed schema is global-scoped (no repo-only keys).
	b, err := os.ReadFile(resolved)
	if err != nil {
		t.Fatalf("read installed schema: %v", err)
	}
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Properties["stores"]; ok {
		t.Errorf("global-installed schema must not contain repo-only 'stores'")
	}
	if _, ok := s.Properties["daemon"]; !ok {
		t.Errorf("global-installed schema missing 'daemon'")
	}
	// Modeline landed in the GLOBAL config, not a repo file.
	out, _ := os.ReadFile(globalCfg)
	if !strings.Contains(string(out), "$schema="+resolved) {
		t.Errorf("global config modeline not pointed at installed schema:\n%s", out)
	}
}

func TestSetModelineInsertsWhenMissing(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, ".treeman.yaml")
	body := "repo:\n  name: foo\n"
	if err := os.WriteFile(repo, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := SetModeline(dir, "/tmp/schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Error("changed=false on insert")
	}
	out, _ := os.ReadFile(repo)
	if !strings.HasPrefix(string(out), "# yaml-language-server: $schema=/tmp/schema.json\n") {
		t.Errorf("modeline not prepended:\n%s", out)
	}
}

func TestSetModelineReplacesExisting(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, ".treeman.yaml")
	body := "# yaml-language-server: $schema=old\nrepo:\n  name: foo\n"
	if err := os.WriteFile(repo, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := SetModeline(dir, "new")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Error("changed=false on replace")
	}
	out, _ := os.ReadFile(repo)
	if !strings.Contains(string(out), "$schema=new") {
		t.Errorf("modeline not replaced:\n%s", out)
	}
	if strings.Contains(string(out), "$schema=old") {
		t.Errorf("old modeline left behind:\n%s", out)
	}
}

func TestSetModelineNoChangeWhenIdentical(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, ".treeman.yaml")
	body := "# yaml-language-server: $schema=same\nrepo:\n  name: foo\n"
	if err := os.WriteFile(repo, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := SetModeline(dir, "same")
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Error("changed=true when modeline already matches")
	}
}

func TestSetModelineMissingFileIsNoop(t *testing.T) {
	dir := t.TempDir()
	changed, err := SetModeline(dir, "x")
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Error("changed=true with no .treeman.yaml")
	}
}

func TestReadModeline(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, ".treeman.yaml")
	_ = os.WriteFile(repo, []byte("# yaml-language-server: $schema=https://example.com/s.json\n"), 0o644)
	got := ReadModeline(dir)
	if got != "https://example.com/s.json" {
		t.Errorf("ReadModeline = %q, want https://example.com/s.json", got)
	}
}

func TestInstallTargetURLSkipsFileWrite(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeman.yaml"), []byte("repo: {}\n"), 0o644)
	resolved, _, err := Install(dir, TargetURL)
	if err != nil {
		t.Fatal(err)
	}
	if resolved != URL {
		t.Errorf("resolved = %q, want %q", resolved, URL)
	}
	// File-write path should be empty for URL target.
	if _, err := os.Stat(filepath.Join(dir, "schemas")); err == nil {
		t.Errorf("schemas dir created for TargetURL")
	}
}

func TestInstallTargetRepoWritesFile(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeman.yaml"), []byte("repo: {}\n"), 0o644)
	resolved, _, err := Install(dir, TargetRepo)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "schemas", "treeman.schema.json")
	if resolved != want {
		t.Errorf("resolved = %q, want %q", resolved, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Errorf("schema file not written: %v", err)
	}
}

func TestFileRuleSchemaShape(t *testing.T) {
	b, err := Render()
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Properties struct {
			Files struct {
				Type                 string `json:"type"`
				AdditionalProperties struct {
					AnyOf []struct {
						Ref  string `json:"$ref"`
						Type string `json:"type"`
					} `json:"anyOf"`
				} `json:"additionalProperties"`
			} `json:"files"`
		} `json:"properties"`
		Defs struct {
			FileRule struct {
				OneOf []struct {
					Type                 string                     `json:"type"`
					Enum                 []string                   `json:"enum"`
					Properties           map[string]json.RawMessage `json:"properties"`
					AdditionalProperties json.RawMessage            `json:"additionalProperties"`
				} `json:"oneOf"`
			} `json:"FileRule"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("rendered schema is not valid JSON: %v", err)
	}
	files := s.Properties.Files
	if files.Type != "object" || len(files.AdditionalProperties.AnyOf) != 2 ||
		files.AdditionalProperties.AnyOf[0].Ref != "#/$defs/FileRule" ||
		files.AdditionalProperties.AnyOf[1].Type != "null" {
		t.Fatalf("files schema = %+v, want object of FileRule or null", files)
	}
	forms := s.Defs.FileRule.OneOf
	if len(forms) != 2 {
		t.Fatalf("FileRule schema has %d forms, want scalar + mapping", len(forms))
	}
	if forms[0].Type != "string" || !reflect.DeepEqual(forms[0].Enum, []string{"link", "copy"}) {
		t.Errorf("FileRule scalar form = %+v, want string enum link/copy", forms[0])
	}
	if forms[1].Type != "object" {
		t.Errorf("FileRule mapping form = %+v, want object", forms[1])
	}
	for _, k := range []string{"copy", "format", "set"} {
		if _, ok := forms[1].Properties[k]; !ok {
			t.Errorf("FileRule mapping form missing %q", k)
		}
	}
	if string(forms[1].AdditionalProperties) != "false" {
		t.Errorf("FileRule mapping allows unknown keys: %s", forms[1].AdditionalProperties)
	}
}
