//go:build e2e

package cli_surface_e2e

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/cmd/treeman/cmd"
	"github.com/stubbedev/treeman/internal/treeman_app"
)

func TestCommandHelpIsComplete(t *testing.T) {
	root := treeman_app.New()
	checkFlags := func(path string, c *cli.Command) {
		for _, f := range c.Flags {
			type docFlag interface{ GetUsage() string }
			df, ok := f.(docFlag)
			if !ok || strings.TrimSpace(df.GetUsage()) == "" {
				t.Errorf("%s: flag %v has no usage text", path, f.Names())
			}
		}
	}
	checkFlags("treeman", root)
	var walk func(c *cli.Command, path string)
	walk = func(c *cli.Command, path string) {
		for _, sub := range c.Commands {
			if sub.Hidden {
				continue
			}
			subPath := path + " " + sub.Name
			first, _ := utf8.DecodeRuneInString(sub.Usage)
			if strings.TrimSpace(sub.Usage) == "" || !unicode.IsUpper(first) {
				t.Errorf("%s: usage %q must be a summary that starts with an upper-case verb", subPath, sub.Usage)
			}
			if n := utf8.RuneCountInString(sub.Usage); n > 60 {
				t.Errorf("%s: usage %q is %d characters, want at most 60", subPath, sub.Usage, n)
			}
			if hasArgs := cmd.HasArgsSpec(sub); hasArgs != (sub.ArgsUsage != "") {
				t.Errorf("%s: ArgsUsage %q must be declared through one argsSpec (has spec: %v)", subPath, sub.ArgsUsage, hasArgs)
			}
			if sub.Action != nil && len(cmd.ExamplesOf(sub)) == 0 {
				t.Errorf("%s: command needs at least one example", subPath)
			}
			for _, example := range cmd.ExamplesOf(sub) {
				if strings.TrimSpace(example) == "" {
					t.Errorf("%s: empty example", subPath)
				}
			}
			for _, ref := range cmd.SeeAlsoOf(sub) {
				if !strings.HasPrefix(ref, "treeman ") || len(ref) <= len("treeman ") {
					t.Errorf("%s: see also %q must name a treeman command", subPath, ref)
				}
			}
			checkFlags(subPath, sub)
			walk(sub, subPath)
		}
	}
	walk(root, "treeman")
}
