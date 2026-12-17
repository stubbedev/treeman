package cmd

import (
	"context"
	"fmt"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/doctor"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/cliout"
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
	return withResult[[]cliout.DoctorCheck](&cli.Command{
		Name:  "doctor",
		Usage: "health-check the local treeman setup",
		Description: `Prints one line per check on stderr and a verdict; the checks are
the result (with --json, one array). Exits non-zero when a check
failed.`,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "fix",
				Usage: "auto-apply remediations: `daemon` (start via daemonctl), `config` (scaffold after confirm), `schema` (install), `registry` (repair), `snapshots` (drop orphans); re-runs the probe so the printed result reflects the post-fix state",
			},
			&cli.BoolFlag{
				Name:  "legacy-sweep",
				Usage: "with --fix: also list every template, durable, mysql restore-stage and test-clone namespace on each engine once to drop the leftovers created before treeman recorded pending creates and record the test clones of existing worktrees (reads the whole server; never runs otherwise)",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			repoRoot, repoErr := resolveRepo()
			results := doctor.Run(ctx, repoRoot, repoErr, doctorCommands)

			if c.Bool("fix") {
				var err error
				results, err = doctor.Fix(ctx, repoRoot, results, doctorCommands, doctor.FixOptions{
					Confirm:     func(prompt string) (bool, error) { return ui.Confirm(prompt, ui.AnswerNo) },
					LegacySweep: c.Bool("legacy-sweep"),
				})
				if err != nil {
					return err
				}
			}
			out := ui.OutputFrom(ctx)
			failed := reportDoctor(out, results, c.Bool("fix"))
			checks := make([]cliout.DoctorCheck, len(results))
			for i, r := range results {
				checks[i] = cliout.DoctorCheck{Name: r.Name, Status: string(r.Status), Detail: r.Detail, Hint: cliout.String(r.Hint)}
			}
			if err := out.Result(checks, noText); err != nil {
				return err
			}
			if failed > 0 {
				return fmt.Errorf("%d check(s) failed", failed)
			}
			return nil
		},
	})
}

// reportDoctor prints one line per check on stderr and a one-line
// verdict with the next step, and returns how many checks failed.
func reportDoctor(out *ui.Output, results []doctor.Result, fixed bool) int {
	failed, warned, fixable := 0, 0, 0
	for _, r := range results {
		switch r.Status {
		case doctor.StatusOK:
			out.Success("%s — %s", ui.Bold(r.Name), r.Detail)
		case doctor.StatusWarn:
			warned++
			if doctor.Fixable(r.Name) {
				fixable++
			}
			out.Warn("%s — %s", ui.Bold(r.Name), r.Detail)
			if r.Hint != "" {
				out.Hint("%s", r.Hint)
			}
		case doctor.StatusFail:
			failed++
			if doctor.Fixable(r.Name) {
				fixable++
			}
			out.Error("%s — %s", ui.Bold(r.Name), r.Detail)
			if r.Hint != "" {
				out.Hint("%s", r.Hint)
			}
		case doctor.StatusSkip:
			out.Info("%s — %s", ui.Bold(r.Name), r.Detail)
		}
	}
	switch {
	case failed > 0:
		out.Error("%d check(s) failed, %d warning(s)", failed, warned)
	case warned > 0:
		out.Warn("%d warning(s)", warned)
	default:
		out.Success("all checks passed")
	}
	if fixable > 0 && !fixed && failed+warned > 0 {
		out.Hint("auto-fixable: re-run with `--fix`")
	}
	return failed
}

var doctorCommands = doctor.Commands{
	Rerun:            "treeman doctor",
	Fix:              "treeman doctor --fix",
	DaemonStart:      "treeman daemon start (or `treeman daemon install` to auto-launch)",
	DaemonRestart:    "treeman daemon restart",
	Init:             "treeman init",
	SchemaInstall:    "treeman schema install [--global|--url]",
	FrameworksDetect: "`treeman frameworks detect`",
	Confirm:          "--" + ui.YesFlagName,
}
