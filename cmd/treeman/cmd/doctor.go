package cmd

import (
	"context"
	"fmt"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/doctor"
	"github.com/stubbedev/treeman/internal/ui"
)

// DoctorCmd — `treeman doctor` runs a short health probe over the
// pieces the CLI depends on and prints a fixable diff.
//
// Probes (each prints one line, colored by outcome):
//
//   - daemon reachability + version
//   - .treeman.yaml presence + parse-ability in the discovered repo
//   - schemas/treeman.schema.json presence (yaml-language-server hint)
//   - migration framework detection (non-empty)
//   - git worktree list ↔ SQLite registry consistency
//   - engine reachability + container liveness (crash-loop / restart)
//
// Non-zero exit when any blocking probe fails so CI can gate.
func DoctorCmd() *cli.Command {
	return &cli.Command{
		Name:  "doctor",
		Usage: "health-check the local treeman setup",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "json", Usage: "emit one JSON line per check"},
			&cli.BoolFlag{
				Name:  "fix",
				Usage: "auto-apply remediations: `daemon` (start via daemonctl), `config` (scaffold after confirm), `schema` (install), `registry` (repair), `snapshots` (drop orphans); re-runs the probe so the printed result reflects the post-fix state",
			},
			&cli.BoolFlag{Name: "yes", Usage: "with --fix: answer yes to fix-time confirms (e.g. the config scaffold)"},
			&cli.BoolFlag{
				Name:  "legacy-sweep",
				Usage: "with --fix: also list every template, durable, mysql restore-stage and test-clone namespace on each engine once to drop the leftovers created before treeman recorded pending creates and record the test clones of existing worktrees (reads the whole server; never runs otherwise)",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			repoRoot, repoErr := resolveRepo("")
			results := doctor.Run(ctx, repoRoot, repoErr, doctorCommands)

			if c.Bool("fix") {
				assumeYes := c.Bool("yes")
				results = doctor.Fix(ctx, repoRoot, results, doctorCommands, doctor.FixOptions{
					Confirm:     func(prompt string) bool { return assumeYes || ui.Confirm(prompt) },
					LegacySweep: c.Bool("legacy-sweep"),
				})
			}

			if c.Bool("json") {
				return jsonStream(results)
			}
			failed := 0
			warned := 0
			fixable := 0
			for _, r := range results {
				switch r.Status {
				case doctor.StatusOK:
					ui.Success("%s — %s", ui.Bold(r.Name), r.Detail)
				case doctor.StatusWarn:
					warned++
					if doctor.Fixable(r.Name) {
						fixable++
					}
					ui.Warn("%s — %s", ui.Bold(r.Name), r.Detail)
					if r.Hint != "" {
						ui.Hint("%s", r.Hint)
					}
				case doctor.StatusFail:
					failed++
					if doctor.Fixable(r.Name) {
						fixable++
					}
					ui.Error("%s — %s", ui.Bold(r.Name), r.Detail)
					if r.Hint != "" {
						ui.Hint("%s", r.Hint)
					}
				case doctor.StatusSkip:
					ui.Info("%s — %s", ui.Bold(r.Name), r.Detail)
				}
			}
			// One-line summary so the user knows the verdict + next step
			// without re-reading the per-check list.
			_, _ = fmt.Fprintln(ui.Out)
			switch {
			case failed > 0:
				ui.Error("%d check(s) failed, %d warning(s)", failed, warned)
				if fixable > 0 && !c.Bool("fix") {
					ui.Hint("auto-fixable: re-run with `--fix`")
				}
				return fmt.Errorf("%d check(s) failed", failed)
			case warned > 0:
				ui.Warn("%d warning(s)", warned)
				if fixable > 0 && !c.Bool("fix") {
					ui.Hint("auto-fixable: re-run with `--fix`")
				}
			default:
				ui.Success("all checks passed")
			}
			return nil
		},
	}
}

var doctorCommands = doctor.Commands{
	Rerun:            "treeman doctor",
	Fix:              "treeman doctor --fix",
	DaemonStart:      "treeman daemon start (or `treeman daemon install` to auto-launch)",
	DaemonRestart:    "treeman daemon restart",
	Init:             "treeman init",
	SchemaInstall:    "treeman schema install [--global|--url]",
	FrameworksDetect: "`treeman frameworks detect`",
	Confirm:          "--yes",
}
