package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestIncludeMergesFragment pins the #78 acceptance criteria: a repo
// config with `include: [shared/dbs.yaml]` loads IDENTICAL stores
// to an inlined copy, the including file's own store of the same id
// overrides the fields it sets while keeping the fragment's others,
// other ids add to it, includes merge before the file's keys, and a
// cycle errors instead of looping.
func TestIncludeMergesFragment(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	frag := `stores:
  app:
    engine: mysql
    name: fleet_{slug}
    per: branch
`
	write("shared/dbs.yaml", frag)

	// Included form.
	write(".treeman.yaml", "include: [shared/dbs.yaml]\n")
	included, err := LoadLayered(dir)
	if err != nil {
		t.Fatalf("LoadLayered with include: %v", err)
	}
	if len(included.Stores) != 1 || included.Stores["app"].Name != "fleet_{slug}" {
		t.Fatalf("included stores = %+v, want the fragment's store", included.Stores)
	}

	// Inlined form must produce the identical stores.
	write(".treeman.yaml", frag)
	inlined, err := LoadLayered(dir)
	if err != nil {
		t.Fatalf("LoadLayered inlined: %v", err)
	}
	if !reflect.DeepEqual(included.Stores, inlined.Stores) {
		t.Errorf("included != inlined:\n%+v\n%+v", included.Stores, inlined.Stores)
	}

	// The including file overrides fields of the fragment's store of
	// the same id; a store under another id is added beside it.
	write(
		".treeman.yaml",
		"include: [shared/dbs.yaml]\nstores:\n  app:\n    engine: postgres\n    name: override_{slug}\n  cache:\n    engine: redis\n    name: cache_{slug}\n",
	)
	overridden, err := LoadLayered(dir)
	if err != nil {
		t.Fatalf("LoadLayered override: %v", err)
	}
	if got := overridden.Stores["app"]; got.Engine != "postgres" || got.Name != "override_{slug}" || got.Per != PerBranch {
		t.Errorf("including file should merge into the fragment's app store, got %+v", got)
	}
	if got := overridden.StoreIDs(); !reflect.DeepEqual(got, []string{"app", "cache"}) {
		t.Errorf("store ids = %v, want [app cache]", got)
	}
}

// TestIncludeCycleErrors pins the cycle guard: a file including itself
// (directly or transitively) must error, not loop.
func TestIncludeCycleErrors(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".treeman.yaml", "include: [b.yaml]\n")
	write("b.yaml", "include: [.treeman.yaml]\n")

	if _, err := LoadLayered(dir); err == nil {
		t.Fatal("mutual include should error")
	}
}
