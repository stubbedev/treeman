package cmd

import (
	"slices"

	"github.com/urfave/cli/v3"
)

const (
	examplesMetadataKey = "treeman.examples"
	seeAlsoMetadataKey  = "treeman.seeAlso"
)

func ensureMetadata(c *cli.Command) map[string]any {
	if c.Metadata == nil {
		c.Metadata = map[string]any{}
	}
	return c.Metadata
}

func withExamples(c *cli.Command, examples ...string) *cli.Command {
	ensureMetadata(c)[examplesMetadataKey] = slices.Clone(examples)
	return c
}

func ExamplesOf(c *cli.Command) []string {
	examples, _ := c.Metadata[examplesMetadataKey].([]string)
	return examples
}

func withSeeAlso(c *cli.Command, commands ...string) *cli.Command {
	ensureMetadata(c)[seeAlsoMetadataKey] = slices.Clone(commands)
	return c
}

func SeeAlsoOf(c *cli.Command) []string {
	commands, _ := c.Metadata[seeAlsoMetadataKey].([]string)
	return commands
}
