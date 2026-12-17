package treeman_app

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/ui"
)

// TestOutputModeFlagsAreGlobal pins that --json, --plain and --quiet
// are declared once, on the root, and that no command keeps a flag of
// its own for an output mode or the pager opt-out.
func TestOutputModeFlagsAreGlobal(t *testing.T) {
	global := map[string]bool{ui.JSONFlagName: true, ui.PlainFlagName: true, ui.QuietFlagName: true, "q": true}
	removed := map[string]bool{"tsv": true, "print-path": true, "no-pager": true}
	var walk func(c *cli.Command, path string)
	walk = func(c *cli.Command, path string) {
		for _, f := range c.Flags {
			for _, name := range f.Names() {
				if path != "treeman" && global[name] {
					t.Errorf("%s declares its own --%s; it is global", path, name)
				}
				if removed[name] {
					t.Errorf("%s still declares the removed --%s", path, name)
				}
			}
		}
		for _, sub := range c.Commands {
			walk(sub, path+" "+sub.Name)
		}
	}
	root := New()
	walk(root, "treeman")
	declared := map[string]bool{}
	for _, f := range root.Flags {
		for _, name := range f.Names() {
			declared[name] = true
		}
	}
	for name := range global {
		if !declared[name] {
			t.Errorf("the root command does not declare --%s", name)
		}
	}
}

// outputTree is a stand-in root with the real output flags and Before
// wiring, and one leaf recording the Output it ran with.
func outputTree(got **ui.Output) *cli.Command {
	root := New()
	root.Writer, root.ErrWriter = io.Discard, io.Discard
	root.Commands = []*cli.Command{{
		Name: "leaf",
		Action: func(ctx context.Context, _ *cli.Command) error {
			*got = ui.OutputFrom(ctx)
			return nil
		},
	}}
	explainUsageErrors(root)
	return root
}

func TestOutputModeFlags(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want ui.Mode
	}{
		{[]string{"treeman", "leaf"}, ui.ModePlain},
		{[]string{"treeman", "--json", "leaf"}, ui.ModeJSON},
		{[]string{"treeman", "leaf", "--json"}, ui.ModeJSON},
		{[]string{"treeman", "leaf", "--plain"}, ui.ModePlain},
	} {
		var got *ui.Output
		if err := outputTree(&got).Run(context.Background(), tc.argv); err != nil {
			t.Fatalf("%v: %v", tc.argv, err)
		}
		if got.Mode() != tc.want {
			t.Errorf("%v: mode = %v, want %v", tc.argv, got.Mode(), tc.want)
		}
	}
	var got *ui.Output
	err := outputTree(&got).Run(context.Background(), []string{"treeman", "leaf", "--json", "--plain"})
	if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
		t.Errorf("--json --plain: err = %v, want a usage error", err)
	}
}

func TestRemovedOutputFlagsNameTheirReplacement(t *testing.T) {
	for flag, want := range map[string]string{
		"--print-path": "stdout carries only the result",
		"--tsv":        "--plain",
		"--no-pager":   "--pager",
	} {
		var got *ui.Output
		err := outputTree(&got).Run(context.Background(), []string{"treeman", "leaf", flag})
		if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want a usage error naming %q", flag, err, want)
		}
	}
}
