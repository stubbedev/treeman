package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/doctor"
	"github.com/stubbedev/treeman/internal/migrations/framework"
	"github.com/stubbedev/treeman/internal/migrations/test_framework"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/cli_out"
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
	return withSeeAlso(withExamples(withResult[cli_out.Doctor](&cli.Command{
		Name:  "doctor",
		Usage: "Check the local treeman setup and report fixes",
		Description: `Prints one line per check on stderr and a verdict; the checks,
the framework diagnostic and the current worktree's slug are the result
with --json. Exits non-zero when a check failed.`,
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
			doc := cli_out.Doctor{Checks: make([]cli_out.DoctorCheck, len(results))}
			for i, r := range results {
				doc.Checks[i] = cli_out.DoctorCheck{Name: r.Name, Status: string(r.Status), Detail: r.Detail, Hint: cli_out.String(r.Hint)}
			}
			if repoErr == nil {
				if fw, ferr := frameworkDiagnostic(repoRoot); ferr == nil {
					doc.Framework = &fw
				}
			}
			slug, err := slugDiagnostic(ctx)
			if err != nil {
				return err
			}
			doc.Slug = &slug
			if err := out.Result(doc, noText); err != nil {
				return err
			}
			if failed > 0 {
				return fmt.Errorf("%d check(s) failed", failed)
			}
			return nil
		},
	}), `treeman doctor`, `treeman doctor --fix`), "treeman daemon status", "treeman config validate")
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
			out.Notice("%s — %s", ui.Bold(r.Name), r.Detail)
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
	SchemaInstall:    "treeman config schema --install [--global|--url]",
	FrameworksDetect: "`treeman doctor --json`",
	Confirm:          "--" + ui.YesFlagName,
}

func frameworkDiagnostic(repoRoot string) (cli_out.Frameworks, error) {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return cli_out.Frameworks{}, fmt.Errorf("load the config of %s for framework detection: %w", repoRoot, err)
	}
	doc := cli_out.Frameworks{
		Repo:            repoRoot,
		Migration:       []cli_out.MigrationFramework{},
		Test:            []cli_out.TestFramework{},
		AutoCloneTarget: test_framework.DetectedCloneCount(repoRoot),
	}
	for _, sp := range framework.RegistryFor(&cfg).DetectAll(repoRoot) {
		doc.Migration = append(doc.Migration, cli_out.MigrationFramework{
			Name: sp.Name, OnModify: string(sp.OnModify), MigrationDirs: cli_out.Strings(sp.MigrationDirs), Migrate: sp.MigrateRun,
		})
	}
	for _, t := range test_framework.DetectAll(repoRoot) {
		doc.Test = append(doc.Test, cli_out.TestFramework{
			Name: t.Name, Language: t.Language, Strategy: string(t.Strategy), WorkerIndex: string(t.WorkerIndex), WorkerEnv: t.WorkerEnv,
		})
	}
	return doc, nil
}

func slugDiagnostic(ctx context.Context) (cli_out.Slug, error) {
	path, err := os.Getwd()
	if err != nil {
		return cli_out.Slug{}, fmt.Errorf("resolve the current directory to derive its slug: %w", err)
	}
	branch := detectBranchOfWorktree(path)
	sl, window, err := slugForPath(ctx, path, branch)
	if err != nil {
		return cli_out.Slug{}, err
	}
	q, ca := sl.RedisIndices(window)
	return cli_out.Slug{Slug: sl.Value, Path: path, Branch: cli_out.String(branch), RedisQueueIndex: q, RedisCacheIndex: ca}, nil
}
