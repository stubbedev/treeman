package main

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/cmd/treeman/cmd"
	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/pkg/cli_out"
)

// codeMeanings says when each stable error code is returned.
var codeMeanings = map[cli_out.ErrorCode]string{
	cli_out.CodeUsage: "the command cannot run as given: an unknown flag (a removed spelling such as `--foreground` names its replacement), " +
		"an extra or missing argument, `--timeout` without `--wait`, or a picker or confirmation without a terminal. " +
		"Pickers name the argument to pass instead; confirmations name `--yes` and what needed confirming. Commands that are interactive by nature " +
		"(`tui`, `git add`, `git log`, `git fixup`, `git discard`, `git branch-delete`) say they need a terminal",
	cli_out.CodeNotFound:          "a name matches nothing: no such worktree (the message lists up to five close names), repo, generation or log",
	cli_out.CodeAmbiguous:         "a name matches several worktrees equally well; the message lists them",
	cli_out.CodeDaemonUnavailable: "the command needs treemand and it is not reachable: `daemon status --fail-if-down`, `--require-daemon`, or a command that only talks to the daemon (`daemon status --verbose`, `daemon reload`, `worktree sync`)",
	cli_out.CodeTimeout:           "a wait (`--wait --timeout`, `worktree wait --timeout`) gave up; the work may still be running",
	cli_out.CodeConflict: "a safety check refused, one that `--force` or `--yes` would pass: a declined confirmation, a worktree in use by another process " +
		"or the one you are in, a file `init` would overwrite, a repo with active worktrees",
	cli_out.CodeInterrupted: "SIGINT or SIGTERM stopped the command; a second signal stops it at once",
	cli_out.CodeFailed:      "the operation ran and failed: a hook exited non-zero, an engine refused",
}

// exitStatuses maps each stable error code to its process exit status.
func exitStatuses() map[cli_out.ErrorCode]int {
	exits := map[cli_out.ErrorCode]int{cli_out.CodeFailed: cli_err.ExitFailure}
	for _, k := range cli_err.Kinds() {
		exits[k.Code()] = k.ExitCode()
	}
	return exits
}

// meaningOf is the documented meaning of code.
func meaningOf(code cli_out.ErrorCode) string {
	meaning, ok := codeMeanings[code]
	if !ok {
		panic(fmt.Sprintf("error code %q has no documented meaning", code))
	}
	return meaning
}

// exitCodesSection is the Exit codes section of docs/cli.md: per exit
// status, the error codes that produce it.
func exitCodesSection() string {
	var b strings.Builder
	b.WriteString("## Exit codes\n\n")
	b.WriteString("A script can branch on the exit status alone:\n\n")
	b.WriteString("| Exit | Code | Meaning |\n|---|---|---|\n")
	b.WriteString("| 0 | | done — including informational results such as `daemon status` reporting the daemon down |\n")
	exits := exitStatuses()
	codes := slices.Clone(cli_out.ErrorCodes)
	slices.SortStableFunc(codes, func(a, b cli_out.ErrorCode) int { return exits[a] - exits[b] })
	for _, code := range codes {
		fmt.Fprintf(&b, "| %d | `%s` | %s |\n", exits[code], code, meaningOf(code))
	}
	b.WriteString("\n")
	return b.String()
}

// contractSection is the output contract every command follows, the
// first section of docs/cli.md.
func contractSection(jsonDoc string) string {
	var b strings.Builder
	b.WriteString(`## Output contract

**Streams.** stdout carries a command's result and nothing else.
Progress, spinners, status lines, hints, warnings and errors go to
stderr. A command whose result exists only as JSON (` + "`config set`" + `,
` + "`doctor`" + `, …) prints nothing on stdout without ` + "`--json`" + `.

**Modes.** Chosen by global flags, valid on every command:

- default: human text when stdout is a terminal, plain otherwise;
- ` + "`--plain`" + `: plain text — tables are tab-separated, one record per line,
  with no header, no rule lines, no colour and no truncation;
- ` + "`--json`" + `: one JSON document on stdout. A command that streams
  (` + "`logs tail --follow`" + `) prints JSON Lines instead, one object per
  line; its help says so. Commands that dispatch work to the daemon
  (` + "`db prepare`" + `, ` + "`db reset`" + `, ` + "`db save`" + `, ` + "`hook run`" + `, ` + "`snapshots prune|purge`" + `)
  run it to completion with ` + "`--json`" + ` so they can print its result.

` + "`--quiet`" + ` (` + "`-q`" + `) drops progress, status lines and hints from stderr;
errors still print.

**JSON shapes.** Keys are snake_case; an absent value is ` + "`null`" + `, never
` + "`0`" + ` or ` + "`\"\"`" + `, and an empty list is ` + "`[]`" + `. Every time is an RFC 3339
string in UTC with millisecond precision under a key ending in ` + "`_at`" + `;
every duration is integer milliseconds under a key ending in ` + "`_ms`" + `. A
worktree is the same object whichever command returns it. Every
document is described in [the JSON reference](` + jsonDoc + `).

**Errors.** A failing command exits non-zero (see [Exit codes](#exit-codes)).
With ` + "`--json`" + ` it writes one line to stderr and nothing to stdout:

    {"error": {"code": "not_found", "message": "no worktree matches \"x\" …"}}

A command acting on several targets (` + "`worktree delete a b`" + `,
` + "`worktree gc`" + `) prints its result for the targets it completed even when
others failed, and then exits non-zero. [Exit codes](#exit-codes) lists
every code with its exit status.

**Pager.** Nothing is paged by default. ` + "`--pager`" + ` pages the output of the
commands with long output (` + "`logs`" + `, ` + "`config show`" + `) through ` + "`$PAGER`" + `
(` + "`less -FRX`" + ` when unset) when stdout is a terminal.

**Colour.** ` + "`--color auto|always|never`" + ` and ` + "`NO_COLOR`" + ` decide, and plain and
JSON output are never coloured.

`)
	return b.String()
}

// jsonReference renders docs/cli-json.md: per command its --json
// document, then every type those documents are built from.
func jsonReference(app *cli.Command) string {
	var b strings.Builder
	b.WriteString("# JSON output reference\n\n")
	b.WriteString("Auto-generated from the `pkg/cli_out` types the commands declare.\n")
	b.WriteString("Run `just sync-docs` after changing a result to refresh. The\n")
	b.WriteString("conventions are in [the output contract](cli.md#output-contract).\n\n")
	b.WriteString("## Commands\n\n")
	types := map[reflect.Type]bool{}
	collectTypes(reflect.TypeFor[cli_out.Error](), types)
	walkResults(app, []string{app.Name}, func(path string, spec cmd.ResultSpec) {
		fmt.Fprintf(&b, "### %s\n\n", path)
		fmt.Fprintf(&b, "%s.\n\n", capitalize(typeName(spec.Document)))
		collectTypes(spec.Document, types)
		for _, v := range spec.Variants {
			shape := typeName(v.Document)
			if v.Stream {
				shape = "JSON Lines, one " + shape + " per line"
			}
			fmt.Fprintf(&b, "With `--%s`: %s.\n\n", v.Flag, shape)
			collectTypes(v.Document, types)
		}
	})
	b.WriteString("## Errors\n\n")
	b.WriteString("With `--json` a failed command writes one [Error](#error) line to stderr.\n\n")
	b.WriteString("## Types\n\n")
	b.WriteString("A field marked *or null* is `null` when the value is absent. `time` is an\n")
	b.WriteString("RFC 3339 string in UTC with millisecond precision.\n\n")
	for _, t := range sortedTypes(types) {
		renderType(&b, t)
	}
	return b.String()
}

// walkResults calls visit for every visible command that declares a
// result, in tree order.
func walkResults(c *cli.Command, parents []string, visit func(path string, spec cmd.ResultSpec)) {
	for _, sub := range c.Commands {
		if sub.Hidden {
			continue
		}
		full := append(append([]string{}, parents...), sub.Name)
		if spec, ok := cmd.DeclaredResult(sub); ok {
			visit(strings.Join(full, " "), spec)
		}
		walkResults(sub, full, visit)
	}
}

var timeType = reflect.TypeFor[cli_out.Time]()

// collectTypes adds every named struct type reachable from t.
func collectTypes(t reflect.Type, seen map[reflect.Type]bool) {
	switch t.Kind() { //nolint:exhaustive // only containers and structs lead to further named types
	case reflect.Pointer, reflect.Slice, reflect.Map:
		collectTypes(t.Elem(), seen)
	case reflect.Struct:
		if seen[t] {
			return
		}
		seen[t] = true
		for f := range t.Fields() {
			collectTypes(f.Type, seen)
		}
	}
}

func sortedTypes(seen map[reflect.Type]bool) []reflect.Type {
	return slices.SortedFunc(maps.Keys(seen), func(a, b reflect.Type) int { return strings.Compare(a.Name(), b.Name()) })
}

func renderType(b *strings.Builder, t reflect.Type) {
	fmt.Fprintf(b, "### %s\n\n", t.Name())
	b.WriteString("| Field | Type | Meaning |\n|---|---|---|\n")
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		fmt.Fprintf(b, "| `%s` | %s | %s |\n", name, typeName(f.Type), escapePipes(f.Tag.Get("jsonschema")))
	}
	b.WriteString("\n")
}

// typeName is how a field or document type reads in the reference,
// linking named types to their section.
func typeName(t reflect.Type) string {
	switch {
	case t == timeType:
		return "time"
	case t.Kind() == reflect.Pointer:
		return typeName(t.Elem()) + " *or null*"
	case t.Kind() == reflect.Slice:
		return "array of " + typeName(t.Elem())
	case t.Kind() == reflect.Map:
		return "object of " + typeName(t.Elem())
	case t.Kind() == reflect.Struct:
		return fmt.Sprintf("[%s](#%s)", t.Name(), strings.ToLower(t.Name()))
	case t.Kind() == reflect.Interface:
		return "any JSON value"
	case t.Kind() == reflect.Bool:
		return "boolean"
	case t.Kind() == reflect.String:
		return "string"
	default:
		return "integer"
	}
}

// anchor is the heading anchor a command path gets in the reference.
func anchor(path string) string {
	return strings.ReplaceAll(strings.ToLower(path), " ", "-")
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
