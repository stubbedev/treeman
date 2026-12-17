package mcp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stubbedev/treeman/internal/migrations/framework"
)

const globalCustomFramework = "frameworks:\n  sequel:\n    markers: [Rakefile]\n    engine_hint: mysql\n    migrate_run: bundle exec rake db:migrate\n"

func useGlobalCustomFramework(t *testing.T, repo string) {
	t.Helper()
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	if err := os.MkdirAll(filepath.Join(cfgHome, "treeman"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgHome, "treeman", "config.yaml"), []byte(globalCustomFramework), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "Rakefile"), []byte("task :default\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFwDetectNamesGlobalCustomFramework(t *testing.T) {
	repo := newTempRepo(t)
	useGlobalCustomFramework(t, repo)

	_, out, err := fwDetectTool(context.Background(), nil, fwDetectIn{Repo: repo})
	if err != nil {
		t.Fatalf("fw_detect: %v", err)
	}
	if got := framework.Names(out.Migration); !slices.Equal(got, []string{"sequel"}) {
		t.Errorf("fw_detect migration = %v, want [sequel]", got)
	}
}

func TestInitRepoReportsGlobalCustomFramework(t *testing.T) {
	repo := newTempRepo(t)
	useGlobalCustomFramework(t, repo)

	_, out, err := initRepoTool(context.Background(), nil, initIn{Repo: repo})
	if err != nil {
		t.Fatalf("init_repo: %v", err)
	}
	if !slices.Equal(out.Detected, []string{"sequel"}) {
		t.Errorf("init_repo detected = %v, want [sequel]", out.Detected)
	}
}

func TestInitRepoSurfacesGlobalConfigError(t *testing.T) {
	repo := newTempRepo(t)
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	if err := os.MkdirAll(filepath.Join(cfgHome, "treeman"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgHome, "treeman", "config.yaml"), []byte("frameworks: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, _, err := initRepoTool(context.Background(), nil, initIn{Repo: repo}); err == nil {
		t.Fatal("init_repo must fail on an unparsable global config")
	}
	if _, err := os.Stat(filepath.Join(repo, ".treeman.yaml")); !os.IsNotExist(err) {
		t.Errorf("init_repo must not scaffold when the global config fails to load (stat err %v)", err)
	}
}
