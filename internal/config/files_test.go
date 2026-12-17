package config

import (
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestFileRuleDecodeForms(t *testing.T) {
	cfg, err := Parse([]byte(`files:
  vendor: link
  .env: copy
  .env.testing:
    set:
      DB_DATABASE: "app_{slug}"
  phpunit.xml:
    format: phpunit
    set:
      DB_DATABASE: "app_{slug}"
  .env.local:
    copy: true
    format: dotenv
    set:
      APP_ENV: local
`), "c.yaml")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cases := []struct {
		path   string
		mode   FileMode
		format string
		set    map[string]string
	}{
		{"vendor", FileLink, "", nil},
		{".env", FileCopy, "", nil},
		{".env.testing", FilePatch, "", map[string]string{"DB_DATABASE": "app_{slug}"}},
		{"phpunit.xml", FilePatch, "phpunit", map[string]string{"DB_DATABASE": "app_{slug}"}},
		{".env.local", FileCopy, "dotenv", map[string]string{"APP_ENV": "local"}},
	}
	for _, c := range cases {
		rule, ok := cfg.Files[c.path]
		if !ok {
			t.Fatalf("files.%s missing", c.path)
		}
		if rule.Mode != c.mode || rule.Format != c.format {
			t.Errorf("files.%s = mode %q format %q, want %q %q", c.path, rule.Mode, rule.Format, c.mode, c.format)
		}
		if len(rule.Set) != len(c.set) {
			t.Errorf("files.%s set = %v, want %v", c.path, rule.Set, c.set)
			continue
		}
		for k, want := range c.set {
			if rule.Set[k] != want {
				t.Errorf("files.%s set[%s] = %q, want %q", c.path, k, rule.Set[k], want)
			}
		}
	}
}

func TestFileRuleRejectsInvalidForms(t *testing.T) {
	for _, tc := range []struct{ name, doc, want string }{
		{"unknown bare string", "files:\n  .env: patch\n", `want "link", "copy"`},
		{"empty mapping", "files:\n  .env: {}\n", "needs copy: true or a non-empty set"},
		{"format without set", "files:\n  .env: {copy: true, format: dotenv}\n", "format needs set"},
		{"unknown mapping key", "files:\n  .env: {copy: true, sett: {A: b}}\n", `unknown key "sett" in files..env`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.doc), "c.yaml")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestFilesAccessorsSplitAndSort(t *testing.T) {
	cfg := Config{Files: map[string]FileRule{
		"z-link":     {Mode: FileLink},
		"a-link":     {Mode: FileLink},
		"z-copy":     {Mode: FileCopy},
		"a-copy":     {Mode: FileCopy},
		"m-copy-set": {Mode: FileCopy, Set: map[string]string{"K": "v"}},
		"b-patch":    {Mode: FilePatch, Set: map[string]string{"K": "v"}},
		"a-patch":    {Mode: FilePatch, Set: map[string]string{"K": "v"}},
	}}
	if got, want := cfg.LinkPaths(), []string{"a-link", "z-link"}; !slices.Equal(got, want) {
		t.Errorf("LinkPaths = %v, want %v", got, want)
	}
	if got, want := cfg.CopyPaths(), []string{"a-copy", "m-copy-set", "z-copy"}; !slices.Equal(got, want) {
		t.Errorf("CopyPaths = %v, want %v", got, want)
	}
	rules := cfg.PatchRules()
	files := make([]string, len(rules))
	for i, r := range rules {
		files[i] = r.File
	}
	if want := []string{"a-patch", "b-patch", "m-copy-set"}; !slices.Equal(files, want) {
		t.Errorf("PatchRules files = %v, want %v", files, want)
	}
	if rules[2].Mode != FileCopy || rules[2].Set["K"] != "v" {
		t.Errorf("copy-then-patch rule = %+v, want its copy mode and set", rules[2])
	}
}

func TestFileGlobWithSetIsRejected(t *testing.T) {
	cfg, err := Parse([]byte(`files:
  "config/*.json":
    set:
      database.name: "app_{slug}"
`), "c.yaml")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	err = cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "glob path cannot use set") {
		t.Fatalf("Validate() = %v, want glob-with-set refusal", err)
	}
	ok, err := Parse([]byte(`files:
  "config/*.json": copy
  "vendor/**": link
`), "c.yaml")
	if err != nil {
		t.Fatalf("parse glob link/copy: %v", err)
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("glob link/copy should be valid: %v", err)
	}
}

func TestFileRuleMarshalsBackToItsWrittenShape(t *testing.T) {
	body := `files:
  vendor: link
  .env: copy
  .env.local:
    copy: true
    format: dotenv
    set:
      APP_ENV: local
  .env.testing:
    set:
      DB_DATABASE: "app_{slug}"
`
	cfg, err := Parse([]byte(body), "c.yaml")
	if err != nil {
		t.Fatal(err)
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"vendor: link", ".env: copy", "copy: true", "format: dotenv", "APP_ENV: local"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("marshalled config missing %q:\n%s", want, out)
		}
	}
	back, err := Parse(out, "roundtrip.yaml")
	if err != nil {
		t.Fatalf("re-parse marshalled config: %v\n%s", err, out)
	}
	for path, rule := range cfg.Files {
		got, ok := back.Files[path]
		if !ok {
			t.Errorf("round trip dropped files.%s", path)
			continue
		}
		if got.Mode != rule.Mode || got.Format != rule.Format || len(got.Set) != len(rule.Set) {
			t.Errorf("round trip files.%s = %+v, want %+v", path, got, rule)
		}
	}
}
