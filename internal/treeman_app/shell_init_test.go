package treeman_app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShellInitPrintsTheContribShim(t *testing.T) {
	for _, shell := range []string{"zsh", "bash", "fish"} {
		t.Run(shell, func(t *testing.T) {
			var out bytes.Buffer
			root := New()
			root.Writer = &out
			root.ErrWriter = &out
			if err := root.Run(t.Context(), []string{"treeman", "shell-init", shell}); err != nil {
				t.Fatalf("shell-init %s: %v", shell, err)
			}
			contrib, err := os.ReadFile(filepath.Join("..", "..", "contrib", "tm."+shell))
			if err != nil {
				t.Fatal(err)
			}
			if out.String() != string(contrib) {
				t.Errorf("shell-init %s output differs from contrib/tm.%s; run `just sync-docs`", shell, shell)
			}
			for _, want := range []string{"treeman go", "worktree", "status", "--help"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("shell-init %s shim lacks %q:\n%s", shell, want, out.String())
				}
			}
		})
	}
}
