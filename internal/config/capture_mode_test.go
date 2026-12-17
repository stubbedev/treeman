package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/invopop/jsonschema"
	"go.yaml.in/yaml/v4"
)

func TestCaptureModeParsesAtTheBoundary(t *testing.T) {
	var dbs []StoreConfig
	body := `
- {engine: mongodb, name: "a_{slug}", per: branch}
- {engine: mongodb, name: "b_{slug}", per: branch, capture: always}
- {engine: mongodb, name: "c_{slug}", per: branch, capture: append-only}
`
	if err := yaml.Unmarshal([]byte(body), &dbs); err != nil {
		t.Fatal(err)
	}
	want := []CaptureMode{CaptureAlways, CaptureAlways, CaptureAppendOnly}
	for i, d := range dbs {
		if d.Capture != want[i] {
			t.Errorf("stores[%d].Capture = %q, want %q", i, d.Capture, want[i])
		}
	}
}

func TestCaptureModeRejectsUnknownValue(t *testing.T) {
	var dbs []StoreConfig
	err := yaml.Unmarshal([]byte(`- {engine: mongodb, capture: appendonly}`), &dbs)
	if err == nil || !strings.Contains(err.Error(), `"appendonly"`) {
		t.Fatalf("a mistyped capture mode must fail the load naming the value, got %v", err)
	}
}

func TestValidateCapture(t *testing.T) {
	cases := []struct {
		name string
		d    StoreConfig
		want []string
	}{
		{
			name: "append-only on a per-branch mongodb store",
			d:    StoreConfig{Engine: "mongodb", Name: "app_{slug}", Per: PerBranch, Capture: CaptureAppendOnly},
		},
		{
			name: "always on any engine",
			d:    StoreConfig{Engine: "mysql", Name: "app_{slug}", Capture: CaptureAlways},
		},
		{
			name: "append-only on another engine",
			d:    StoreConfig{Engine: "s3", Name: "myapp-{slug}", Per: PerBranch, Capture: CaptureAppendOnly},
			want: []string{"stores.app: capture: append-only is mongodb-only"},
		},
		{
			name: "append-only without per: branch",
			d:    StoreConfig{Engine: "mongodb", Name: "app_{slug}", Capture: CaptureAppendOnly},
			want: []string{"stores.app: capture: append-only needs per: branch"},
		},
		{
			name: "append-only on an unscoped postgres database",
			d:    StoreConfig{Engine: "postgres", Name: "app_{slug}", Capture: CaptureAppendOnly},
			want: []string{"is mongodb-only", "needs per: branch"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := (&Config{Stores: map[string]StoreConfig{"app": c.d}}).Validate()
			if len(c.want) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected an error containing %q, got nil", c.want)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q should contain %q", err, w)
				}
			}
		})
	}
}

func TestSchemaCaptureEnumMatchesParser(t *testing.T) {
	r := &jsonschema.Reflector{Anonymous: true, ExpandedStruct: true, FieldNameTag: "yaml", CommentMap: CommentMap()}
	defs := r.Reflect(&Config{}).Definitions
	def, ok := defs["StoreConfig"]
	if !ok {
		t.Fatal("schema has no StoreConfig definition")
	}
	prop, ok := def.Properties.Get("capture")
	if !ok {
		t.Fatal("StoreConfig schema has no capture property")
	}
	if prop.Ref != "#/$defs/CaptureMode" {
		t.Fatalf("capture property = %+v, want a reference to the CaptureMode definition", prop)
	}
	enum := defs["CaptureMode"].Enum
	parsed := make([]CaptureMode, 0, len(enum))
	for _, v := range enum {
		name, ok := v.(string)
		if !ok {
			t.Fatalf("schema capture enum value %v is not a string", v)
		}
		var m CaptureMode
		if err := yaml.Unmarshal([]byte(name), &m); err != nil {
			t.Fatalf("schema enum value %q is rejected by the parser: %v", name, err)
		}
		parsed = append(parsed, m)
	}
	if want := []CaptureMode{CaptureAlways, CaptureAppendOnly}; !slices.Equal(parsed, want) {
		t.Errorf("schema capture enum parses to %q, want %q", parsed, want)
	}
}
