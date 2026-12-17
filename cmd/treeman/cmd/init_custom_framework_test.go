package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/ui"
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

	c := newCapturedOutput(t, ui.ModeHuman)
	if err := InitCmd().Run(c.ctx, []string{"init"}); err != nil {
		t.Fatalf("init: %v", err)
	}
	if out := c.stderr.String(); !strings.Contains(out, "detected: sequel") {
		t.Errorf("init output does not name the custom framework:\n%s", out)
	}
}
