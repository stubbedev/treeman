// Command treeman-gen-docs walks the urfave/cli v3 command tree
// declared by treeman.App() and emits a markdown CLI reference to
// `docs/cli.md`, and the JSON every command prints with --json, from
// the pkg/cliout types the commands declare, to `docs/cli-json.md`.
// Wired into `just sync-docs` so PRs catch doc drift.
//
// The output is intentionally human-curated-looking (collapsible
// `<details>` per command, code-fenced flag tables) so the file
// remains readable when viewed on GitHub.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/cmd/treeman/cmd"
	"github.com/stubbedev/treeman/internal/treemanapp"
)

// shellIntegrationSection is appended to docs/cli.md so the
// generated reference also documents completions and the cd shims.
var shellIntegrationSection = strings.Join([]string{
	"",
	"## Shell integration",
	"",
	"### Completions",
	"",
	"urfave/cli ships a `completion` generator; treeman keeps it visible and",
	"every `[worktree]` argument completes the repo's worktree branches, then",
	"their slugs:",
	"",
	"    source <(treeman completion zsh)     # zsh",
	"    source <(treeman completion bash)    # bash",
	"    treeman completion fish | source     # fish",
	"    treeman completion pwsh | Out-String | Invoke-Expression   # pwsh",
	"",
	"### cd helpers",
	"",
	"`worktree go` and `worktree back` print resolved paths on stdout, so a",
	"shell function can `cd` for you. Ready-made shims per shell:",
	"",
	"| Shell | File | Install |",
	"|---|---|---|",
	"| zsh | `contrib/tm.zsh` | `source /path/to/treeman/contrib/tm.zsh` in `~/.zshrc` |",
	"| bash | `contrib/tm.bash` | `source /path/to/treeman/contrib/tm.bash` in `~/.bashrc` |",
	"| fish | `contrib/tm.fish` | `source /path/to/treeman/contrib/tm.fish` in `config.fish` |",
	"",
	"All three expose the same `tm` usage matrix:",
	"",
	"    tm proj-123          # cd into existing worktree (or report missing)",
	"    tm proj-123 -c       # create + cd to new worktree",
	"    tm new proj-123      # same as `tm proj-123 -c`",
	"    tm -                 # cd back to main repo",
	"    tm - --remove        # cd back + drop current worktree if clean",
	"    tm list              # passthrough to `treeman worktree list`",
	"",
	"## Exit codes",
	"",
	"Scripts can rely on the following process exit codes:",
	"",
	"| Code | Meaning |",
	"|---|---|",
	"| 0 | Command succeeded — including informational results like `daemon status` reporting the daemon down (a status, not a failure) |",
	"| 1 | Command failed: unreachable engine, denied confirmation, a worktree name that matches several worktrees, any hard error |",
	"| 2 | Usage: an unknown flag (a removed spelling such as `--repo` names its replacement), an extra argument, or a picker or confirmation was needed without a terminal. Pickers name the argument to pass instead; confirmations name `--yes` and what needed confirming. Commands that are interactive by nature (`tui`, `git add`, `git log`, `git fixup`, `git discard`, `git branch-delete`) say they need a terminal |",
	"| 3 | Daemon unavailable: `daemon status --fail-if-down` with the daemon down, or a command that only talks to the daemon (`daemon state`, `daemon reload`, `sync`) while it is not reachable |",
	"| 4 | Not found: a `[worktree]` (or `-w`) that matches no registered worktree; the message lists up to five close names |",
	"| 5 | Timeout: a wait (`worktree wait`, `worktree delete --foreground`) gave up; the work may still be running |",
	"| 6 | Conflict: refused by a safety check — a destroy confirmation was declined, or the worktree is in use by another process |",
	"",
	"",
}, "\n")

// namingSection documents the worktree selector every [worktree]
// argument takes; commands that take one link here.
var namingSection = strings.Join([]string{
	"## Naming a worktree",
	"",
	"Every command whose object is a worktree takes it as an optional",
	"`[worktree]` argument (`worktree delete` takes several), and `-w` on the",
	"log commands accepts the same words. All of them are resolved by one",
	"function, in the repo of the current directory (see `-C`):",
	"",
	"| Selector | Meaning |",
	"|---|---|",
	"| empty or `.` | the worktree containing the current directory |",
	"| `-` | the previously visited worktree of the repo |",
	"| `main` | the repo's main worktree, unless a worktree has the branch `main` (the branch wins) |",
	"| `#<id>` | the registry id, as `worktree list` and `worktree show` print it |",
	"| a path: absolute, or starting with `./`, `../` or `~/` | the registered worktree containing that directory |",
	"| anything else | a name: an exact branch, else an exact slug, else a directory basename |",
	"",
	"A selector that matches nothing exits 4 with the closest names; a name",
	"that matches several worktrees at the same rank exits 1 listing them",
	"with their paths. A name is never read as a path. `prepare`, `db`,",
	"`hook run`, `worktree finalize` and `worktree delete` also accept a",
	"directory (or `main`) whose checkout is not registered yet.",
	"",
	"Run a command for another repo, or from outside one, with the global",
	"`-C <dir>`, as with git. `--repo` remains only where it filters a",
	"command that spans every registered repo (`status`, `worktree list`,",
	"`worktree gc`, `logs purge`, `daemon reload`).",
	"",
	"",
}, "\n")

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: treeman-gen-docs <cli.md> <cli-json.md>")
		os.Exit(2)
	}
	app := treemanapp.New()
	var b strings.Builder
	b.WriteString("# CLI reference\n\n")
	b.WriteString("Auto-generated from the `treeman` binary's command tree.\n")
	b.WriteString("Run `just sync-docs` after touching any subcommand to refresh.\n\n")
	b.WriteString(contractSection(filepath.Base(os.Args[2])))
	b.WriteString("## Global flags\n\n")
	b.WriteString("Valid on every command, before or after the subcommand.\n\n")
	renderFlags(&b, visibleFlags(app))
	b.WriteString(namingSection)
	b.WriteString("## Commands\n\n")

	for _, sub := range app.Commands {
		if sub.Hidden {
			continue
		}
		renderCommand(&b, sub, []string{app.Name})
	}
	b.WriteString(shellIntegrationSection)

	write(os.Args[1], b.String())
	write(os.Args[2], jsonReference(app))
}

func write(path, body string) {
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", path, err)
		os.Exit(1)
	}
	fmt.Println("wrote", path)
}

func renderCommand(b *strings.Builder, c *cli.Command, parents []string) {
	full := make([]string, 0, len(parents)+1)
	full = append(full, parents...)
	full = append(full, c.Name)
	path := strings.Join(full, " ")

	fmt.Fprintf(b, "### `%s`\n\n", path)
	if len(c.Aliases) > 0 {
		fmt.Fprintf(b, "Aliases: %s\n\n", "`"+strings.Join(c.Aliases, "`, `")+"`")
	}
	if c.Usage != "" {
		fmt.Fprintf(b, "%s\n\n", c.Usage)
	}
	if c.ArgsUsage != "" {
		fmt.Fprintf(b, "Usage: `%s %s`\n\n", path, c.ArgsUsage)
	}
	if cmd.TakesWorktree(c) {
		b.WriteString("The worktree is named as in [Naming a worktree](#naming-a-worktree).\n\n")
	}
	if c.Description != "" {
		fmt.Fprintf(b, "```\n%s\n```\n\n", strings.TrimSpace(c.Description))
	}
	if _, ok := cmd.DeclaredResult(c); ok {
		fmt.Fprintf(b, "`--json`: see [%s](cli-json.md#%s).\n\n", path, anchor(path))
	}

	renderFlags(b, visibleFlags(c))

	for _, sub := range c.Commands {
		if sub.Hidden {
			continue
		}
		renderCommand(b, sub, full)
	}
}

// renderFlags writes the flag table of flags, nothing when there are
// none.
func renderFlags(b *strings.Builder, flags []cli.Flag) {
	if len(flags) == 0 {
		return
	}
	b.WriteString("| Flag | Usage |\n|---|---|\n")
	for _, f := range flags {
		names := f.Names()
		sort.Slice(names, func(i, j int) bool { return len(names[i]) < len(names[j]) })
		labels := make([]string, len(names))
		for i, n := range names {
			if len(n) == 1 {
				labels[i] = "`-" + n + "`"
			} else {
				labels[i] = "`--" + n + "`"
			}
		}
		fmt.Fprintf(b, "| %s | %s |\n", strings.Join(labels, ", "), escapePipes(flagUsage(f)))
	}
	b.WriteString("\n")
}

// visibleFlags returns user-facing flags only (drops `--help`).
func visibleFlags(c *cli.Command) []cli.Flag {
	var out []cli.Flag
	for _, f := range c.Flags {
		names := f.Names()
		if len(names) > 0 && (names[0] == "help" || names[0] == "h") {
			continue
		}
		out = append(out, f)
	}
	return out
}

// flagUsage extracts the user-facing usage string from any cli.Flag
// implementation by reflecting on the embedded `Usage` field. urfave
// flags all expose this through their public struct fields.
func flagUsage(f cli.Flag) string {
	// All cli.Flag impls satisfy the docGenerationFlag interface
	// (GetUsage) — use that when available.
	type docFlag interface{ GetUsage() string }
	if df, ok := f.(docFlag); ok {
		return df.GetUsage()
	}
	return f.String()
}

func escapePipes(s string) string {
	return strings.ReplaceAll(s, "|", `\|`)
}
