package treeman_app

import (
	"context"
	"io"
	"maps"
	"testing"
	"unicode/utf8"

	"github.com/urfave/cli/v3"
)

func TestEveryFlagHasALongNameAndOneLetterShortAliases(t *testing.T) {
	root := New()
	inherited := map[string]string{"help": "treeman", "h": "treeman"}
	for _, f := range root.Flags {
		for _, name := range f.Names() {
			inherited[name] = "treeman"
		}
	}
	var walk func(c *cli.Command, path string)
	walk = func(c *cli.Command, path string) {
		own := maps.Clone(inherited)
		for _, f := range c.Flags {
			names := f.Names()
			if utf8.RuneCountInString(names[0]) < 2 {
				t.Errorf("%s: flag -%s has no long --name", path, names[0])
			}
			for _, alias := range names[1:] {
				if utf8.RuneCountInString(alias) != 1 {
					t.Errorf("%s --%s: alias %q is not a one-letter short option", path, names[0], alias)
				}
			}
			if c == root {
				continue
			}
			for _, name := range names {
				if owner, taken := own[name]; taken {
					t.Errorf("%s --%s: %q is already taken by %s", path, names[0], name, owner)
				}
				own[name] = path + " --" + names[0]
			}
		}
		for _, sub := range c.Commands {
			walk(sub, path+" "+sub.Name)
		}
	}
	walk(root, "treeman")
}

func TestShortOptionsBundle(t *testing.T) {
	var alpha, beta bool
	root := New()
	root.Writer, root.ErrWriter = io.Discard, io.Discard
	root.Commands = []*cli.Command{{
		Name: "leaf",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "alpha", Aliases: []string{"a"}},
			&cli.BoolFlag{Name: "beta", Aliases: []string{"b"}},
		},
		Action: func(_ context.Context, c *cli.Command) error {
			alpha, beta = c.Bool("alpha"), c.Bool("beta")
			return nil
		},
	}}
	explainUsageErrors(root)
	if err := root.Run(context.Background(), []string{"treeman", "leaf", "-qab"}); err != nil {
		t.Fatalf("-qab: %v", err)
	}
	if !alpha || !beta || !root.Bool("quiet") {
		t.Errorf("-qab set alpha=%v beta=%v quiet=%v; want all set", alpha, beta, root.Bool("quiet"))
	}
}
