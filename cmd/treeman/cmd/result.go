package cmd

import (
	"fmt"
	"io"
	"reflect"

	"github.com/urfave/cli/v3"
)

// ResultSpec is the JSON a command prints with --json: one Document,
// unless a flag of one of its Variants is set.
type ResultSpec struct {
	Document reflect.Type
	Variants []ResultVariant
}

// ResultVariant is what a command prints with --json when Flag is set:
// one Document, or with Stream a JSON Lines stream of Documents.
type ResultVariant struct {
	Flag     string
	Document reflect.Type
	Stream   bool
}

const resultMetadataKey = "treeman.result"

// withResult declares that c prints a T with --json, or a variant's
// document when its flag is set.
func withResult[T any](c *cli.Command, variants ...ResultVariant) *cli.Command {
	if c.Metadata == nil {
		c.Metadata = map[string]any{}
	}
	c.Metadata[resultMetadataKey] = ResultSpec{Document: reflect.TypeFor[T](), Variants: variants}
	return c
}

// variant is the result of a command run with --flag: one T.
func variant[T any](flag string) ResultVariant {
	return ResultVariant{Flag: flag, Document: reflect.TypeFor[T]()}
}

// streamOf is the result of a command run with --flag: a JSON Lines
// stream of T.
func streamOf[T any](flag string) ResultVariant {
	return ResultVariant{Flag: flag, Document: reflect.TypeFor[T](), Stream: true}
}

// DeclaredResult is the result c declared, if it has one.
func DeclaredResult(c *cli.Command) (ResultSpec, bool) {
	spec, ok := c.Metadata[resultMetadataKey].(ResultSpec)
	return spec, ok
}

// printLines writes each line to w: the text form of a result that is
// a list of paths or names.
func printLines(w io.Writer, lines []string) {
	for _, l := range lines {
		_, _ = fmt.Fprintln(w, l)
	}
}

// deref is the text of an optional value: "" when absent.
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// noText is the text form of a result that only says something with
// --json: in the other modes its command reports on stderr alone.
func noText(io.Writer) {}
