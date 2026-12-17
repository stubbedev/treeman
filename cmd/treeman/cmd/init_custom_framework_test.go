package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const globalCustomFramework = "frameworks:\n  sequel:\n    markers: [Rakefile]\n    engine_hint: mysql\n    migrate_run: bundle exec rake db:migrate\n"

func TestInitHintNamesGlobalCustomFramework(t *testing.T) {
	repo, _ := newGitRepo(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("TREEMAN_CONFIG", "")
	if err := os.MkdirAll(filepath.Join(cfgHome, "treeman"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(cfgHome, "treeman", "config.yaml"), globalCustomFramework)
	writeFile(t, filepath.Join(repo, "Rakefile"), "task :default\n")
	t.Chdir(repo)

	var runErr error
	out := captureOut(t, func() {
		runErr = InitCmd().Run(context.Background(), []string{"init"})
	})
	if runErr != nil {
		t.Fatalf("init: %v", runErr)
	}
	if !strings.Contains(out, "detected: sequel") {
		t.Errorf("init output does not name the custom framework:\n%s", out)
	}
}
