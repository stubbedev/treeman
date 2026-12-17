package cmd

import (
	"context"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
)

const argsMetadataKey = "treeman.args"

var optionalPathSpec = argsSpec{usage: "[path]", max: 1}

type argsSpec struct {
	usage string
	min   int
	max   int
}

func withArgs(c *cli.Command, spec argsSpec) *cli.Command {
	c.ArgsUsage = spec.usage
	ensureMetadata(c)[argsMetadataKey] = spec
	action := c.Action
	if action == nil {
		return c
	}
	c.Action = func(ctx context.Context, cmd *cli.Command) error {
		if err := spec.validate(cmd); err != nil {
			return err
		}
		return action(ctx, cmd)
	}
	return c
}

func HasArgsSpec(c *cli.Command) bool {
	_, ok := c.Metadata[argsMetadataKey].(argsSpec)
	return ok
}

func (s argsSpec) validate(c *cli.Command) error {
	if c.NArg() < s.min {
		required := s.requiredUsage()
		if s.min > 1 {
			return cli_err.Usagef("%s are required", required)
		}
		return cli_err.Usagef("%s is required", required)
	}
	if s.max >= 0 && c.NArg() > s.max {
		if s.max == 1 {
			return cli_err.Usagef("unexpected argument %q: %s takes one %s", c.Args().Get(1), c.FullName(), s.usage)
		}
		return cli_err.Usagef("unexpected argument %q: %s takes at most %d arguments (%s)",
			c.Args().Get(s.max), c.FullName(), s.max, s.usage)
	}
	return nil
}

func (s argsSpec) requiredUsage() string {
	if s.min <= 0 {
		return ""
	}
	tokens := strings.Fields(s.usage)
	if len(tokens) > s.min {
		tokens = tokens[:s.min]
	}
	for i, token := range tokens {
		tokens[i] = strings.TrimSuffix(token, "...")
	}
	return strings.Join(tokens, " ")
}

func (s argsSpec) first(c *cli.Command) string {
	return c.Args().First()
}

func (s argsSpec) at(c *cli.Command, index int) string {
	return c.Args().Get(index)
}

func (s argsSpec) all(c *cli.Command) []string {
	return c.Args().Slice()
}
