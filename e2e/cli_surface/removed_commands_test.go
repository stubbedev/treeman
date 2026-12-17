//go:build e2e

package cli_surface_e2e

import (
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/treeman_app"
)

func TestRemovedCommandsNameTheirReplacement(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	for old, replacement := range treeman_app.RemovedCommands() {
		t.Run(old, func(t *testing.T) {
			res := e.run(t, dir, strings.Fields(old)...)
			wantExit(t, res, cli_err.KindUsage.ExitCode())
			if !strings.Contains(res.stderr, `"`+old+`"`) {
				t.Errorf("stderr does not name the old command %q:\n%s", old, res.stderr)
			}
			if !strings.Contains(res.stderr, replacement) {
				t.Errorf("stderr does not name the replacement %q:\n%s", replacement, res.stderr)
			}
		})
	}
}
