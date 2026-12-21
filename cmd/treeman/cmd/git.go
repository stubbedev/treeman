package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/git_workflow"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/worktree"
)

// GitCmd — `treeman git <verb>`. Ports the git workflow that used to
// live in the dotfiles zsh wrappers (commit with ticket prefix,
// protected-branch push guard, interactive stage/log/stash pickers,
// branch diffs) into the binary with a native TUI. Verbs operate on
// the CURRENT worktree (cwd's toplevel), not the main repo root —
// that's where the user's changes live.
func GitCmd() *cli.Command {
	return &cli.Command{
		Name:  "git",
		Usage: "Run common git workflow tasks",
		Commands: []*cli.Command{
			gitCommit(),
			gitPush(),
			needsTerminal(gitAdd()),
			gitDiff(),
			gitStatus(),
			gitSwitch(),
			gitPull(),
			gitFetch(),
			gitStash(),
			gitWipe(),
			needsTerminal(gitLog()),
			gitAmend(),
			gitUndo(),
			needsTerminal(gitDiscard()),
			needsTerminal(gitBranchDelete()),
			gitSyncBranch(),
			needsTerminal(gitFixup()),
		},
	}
}

// gitWorkdir is the directory git commands run in: the working
// directory, which the global -C has already moved. git resolves the
// enclosing repo itself and these verbs are repo-wide, so we don't pay
// a `rev-parse --show-toplevel` fork here — only gitAdd needs the
// toplevel (its porcelain paths are repo-root-relative) and resolves it
// directly.
func gitWorkdir() (string, error) {
	return os.Getwd()
}

// currentBranch returns the branch checked out in the worktree that
// contains dir — dir may be any subdirectory of it — or "" on a
// detached HEAD. It asks git rather than reading <dir>/.git/HEAD,
// which exists only at the worktree root.
func currentBranch(ctx context.Context, dir string) (string, error) {
	out, err := git_cmd.String(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD")
	if err == nil {
		return out, nil
	}
	if ge, ok := errors.AsType[*git_cmd.Error](err); ok && ge.ExitCode == 1 {
		return "", nil
	}
	return "", fmt.Errorf("read current branch in %s: %w", dir, err)
}

// std wires a git subprocess to the terminal.
func runGit(ctx context.Context, dir string, args ...string) error {
	return git_cmd.RunInteractive(ctx, dir, os.Stdin, os.Stdout, os.Stderr, args...)
}

// runGitOnPaths runs one git command over all of paths, fed on stdin so
// their number is not bounded by the argument-list limit. No paths, no
// run.
func runGitOnPaths(ctx context.Context, dir string, paths []string, args ...string) error {
	if len(paths) == 0 {
		return nil
	}
	return git_cmd.RunInteractive(ctx, dir, strings.NewReader(strings.Join(paths, "\x00")), os.Stdout, os.Stderr,
		append(args, "--pathspec-from-file=-", "--pathspec-file-nul")...)
}

// gitCommit — `treeman git commit` (was gcm). Prompts for a message,
// auto-prefixes the branch ticket key, and opens $EDITOR when the
// message ends with a trailing backslash.
func gitCommit() *cli.Command {
	cmd := &cli.Command{
		Name:  "commit",
		Usage: "Commit with a branch ticket prefix",
		Action: func(ctx context.Context, c *cli.Command) error {
			messageWords := gitCommitSpec.all(c)
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			branch, err := currentBranch(ctx, dir)
			if err != nil {
				return err
			}
			prefix := git_workflow.TicketPrefix(branch)

			// No terminal (script / agent): the args ARE the message —
			// commit directly, same ticket-prefix treatment, no TUI.
			if !tui.Interactive() && len(messageWords) > 0 {
				return runGit(ctx, dir, "commit", "-m", git_workflow.ApplyTicketPrefix(strings.Join(messageWords, " "), prefix))
			}

			label := "commit message"
			if prefix != "" {
				label = "commit message [" + prefix + "]"
			}
			in, err := tui.Input(tui.InputOptions{
				Argument: "<message>",
				Prompt:   label,
				Initial:  strings.Join(messageWords, " "),
			})
			if err != nil || in.Outcome != tui.OutcomeAccept {
				return err
			}
			msg := in.Value

			editor := strings.HasSuffix(msg, `\`)
			if editor {
				msg = strings.TrimRight(strings.TrimSuffix(msg, `\`), " ")
			}
			if msg == "" && !editor {
				return nil // empty message, no editor → abort quietly
			}
			final := git_workflow.ApplyTicketPrefix(msg, prefix)

			args := []string{"commit"}
			if editor {
				args = append(args, "-e")
			}
			// `git commit -e -m ""` seeds a blank first line; drop -m when
			// there's nothing to seed and we're opening the editor.
			if !editor || final != "" {
				args = append(args, "-m", final)
			}
			return runGit(ctx, dir, args...)
		},
	}
	return withSeeAlso(withExamples(withArgs(cmd, gitCommitSpec),
		`treeman git commit PROJ-1234 fix the bug`,
		`treeman git commit "fix the bug"`,
	), "treeman git amend", "treeman git push")
}

var gitCommitSpec = argsSpec{usage: "[initial message words...]", max: -1}

// gitPush — `treeman git push` (was gp). Warns before pushing a
// protected branch or when upstream is ahead.
func gitPush() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "push",
		Usage: "Push the current branch to origin",
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			branch, err := currentBranch(ctx, dir)
			if err != nil {
				return err
			}
			if branch == "" {
				return errors.New("detached HEAD; nothing to push")
			}
			if reason := git_workflow.ProtectedPush(branch, gpProtectedGlobs(ctx, dir)); reason != "" {
				if err := ui.RequireConfirmation("Push: "+reason+" — continue?", ui.AnswerYes); err != nil {
					return err
				}
			}
			// Divergence: upstream ahead → push will be rejected without --force.
			if n, _ := git_cmd.String(ctx, dir, "rev-list", "--count", "HEAD..@{u}"); n != "" && n != "0" {
				if err := ui.RequireConfirmation(
					fmt.Sprintf("Push: upstream is ahead by %s commit(s) — continue?", n),
					ui.AnswerYes,
				); err != nil {
					return err
				}
			}
			return runGit(ctx, dir, "push", "-u", "origin", branch)
		},
	}, `treeman git push`), "treeman git pull", "treeman git sync-branch")
}

// gpProtectedGlobs reads repo-local `gp.protected` globs (repeatable
// via `git config --add gp.protected '<glob>'`).
func gpProtectedGlobs(ctx context.Context, dir string) []string {
	out, err := git_cmd.String(ctx, dir, "config", "--get-all", "gp.protected")
	if err != nil || out == "" {
		return nil
	}
	var globs []string
	for l := range strings.SplitSeq(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			globs = append(globs, l)
		}
	}
	return globs
}

// gitAdd — `treeman git add` (was ga). Interactive multi-select stage:
// modified → `add -p`, deleted/untracked → `add`.
func gitAdd() *cli.Command {
	cmd := &cli.Command{
		Name:  "add",
		Usage: "Stage files interactively",
		Action: func(ctx context.Context, c *cli.Command) error {
			preStage := gitAddSpec.all(c)
			base, err := gitWorkdir()
			if err != nil {
				return err
			}
			// Stage from the worktree root: `git status --porcelain` paths
			// are repo-root-relative, so `git add` must run there to resolve
			// them (a subdir cwd would misinterpret them).
			dir, err := git_env.WorktreeTop(ctx, base)
			if err != nil {
				return err
			}
			if len(preStage) > 0 { // pre-stage explicit paths, like the zsh `ga <path>`
				if err := runGit(ctx, dir, append([]string{"add"}, preStage...)...); err != nil {
					return err
				}
			}
			rows, err := stageRows(ctx, dir)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				ui.OutputFrom(ctx).Notice("Nothing to stage.")
				return nil
			}
			sortStageRows(rows)
			items := make([]string, len(rows))
			for i, r := range rows {
				items[i] = r.Kind.String() + "  " + r.Path
			}
			res, err := tui.MultiSelect(items, tui.Options{
				Prompt: "stage",
				Header: "[M]odified → patch  [D]eleted → removal  [A]dded → untracked",
			})
			if err != nil || res.Outcome != tui.OutcomeAccept {
				return err
			}
			var whole []string // deleted and untracked files have no hunks to choose from
			for _, idx := range res.Indices {
				if r := rows[idx]; r.Kind != git_workflow.StageModified {
					whole = append(whole, r.Path)
				}
			}
			if err := runGitOnPaths(ctx, dir, whole, "add"); err != nil {
				return err
			}
			for _, idx := range res.Indices {
				r := rows[idx]
				if r.Kind != git_workflow.StageModified {
					continue
				}
				if err := runGit(ctx, dir, "add", "-p", r.Path); err != nil {
					return err
				}
			}
			return runGit(ctx, dir, "status", "--short")
		},
	}
	return withSeeAlso(withExamples(withArgs(cmd, gitAddSpec),
		`treeman git add`,
		`treeman git add internal/ cmd/`,
	), "treeman git commit", "treeman git discard")
}

var gitAddSpec = argsSpec{usage: "[paths to pre-stage...]", max: -1}

// sortStageRows orders rows by kind marker then path — the stable
// A/D/M grouping the zsh stager showed.
func sortStageRows(rows []git_workflow.StageRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Kind != rows[j].Kind {
			return rows[i].Kind < rows[j].Kind
		}
		return rows[i].Path < rows[j].Path
	})
}

// stageRows lists the worktree's stageable changes, untracked
// directories expanded into their files.
func stageRows(ctx context.Context, dir string) ([]git_workflow.StageRow, error) {
	out, err := git_cmd.Output(ctx, dir, "status", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	return expandStageRows(dir, git_workflow.StageRows(string(out))), nil
}

// expandStageRows walks untracked directories into their contained
// files so each is an individually-stageable row (zsh globbed
// `${dir}**/*`).
func expandStageRows(dir string, rows []git_workflow.StageRow) []git_workflow.StageRow {
	var out []git_workflow.StageRow
	for _, r := range rows {
		if !r.ExpandDir {
			out = append(out, r)
			continue
		}
		root := filepath.Join(dir, r.Path)
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d == nil || d.IsDir() {
				return nil //nolint:nilerr // skip unreadable entries, keep walking
			}
			if rel, err := filepath.Rel(dir, p); err == nil {
				out = append(out, git_workflow.StageRow{Kind: git_workflow.StageAdded, Path: rel})
			}
			return nil
		})
	}
	return out
}

// gitDiff — `treeman git diff` (was gsd/gd/gcd). No arg → working-tree
// diff. Branch arg (or --pick) → three-dot diff since fork point.
// --patch writes the diff to `<cur>--<target>.diff` instead of paging.
func gitDiff() *cli.Command {
	cmd := &cli.Command{
		Name:  "diff",
		Usage: "Diff the worktree or compare a branch",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "pick", Aliases: []string{"p"}, Usage: "pick the comparison branch interactively"},
			&cli.BoolFlag{Name: "patch", Usage: "write the diff to <cur>--<target>.diff instead of paging"},
		},
		ShellComplete: branchArgComplete,
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			target := gitDiffSpec.first(c)
			if target == "" && c.Bool("pick") {
				target, err = pickBranch(allBranches(dir), tui.Options{Argument: branchArgument, Prompt: "diff against"})
				if err != nil {
					return err
				}
				if target == "" {
					return nil
				}
			}
			if target == "" {
				if c.Bool("patch") {
					return cli_err.Usagef("--patch needs a comparison branch (pass one or use --pick)")
				}
				// plain working-tree diff; git pages itself
				return runGit(ctx, dir, "diff")
			}
			// A typed-new picker entry (or a typo) isn't a ref — catch it
			// here instead of surfacing git's raw revision error. Prefer
			// the local ref; fall back to origin/<target> (remote-only).
			if !git_cmd.Exists(ctx, dir, target) {
				if !git_cmd.Exists(ctx, dir, "origin/"+target) {
					return fmt.Errorf("no branch %q", target)
				}
				target = "origin/" + target
			}
			cur, err := currentBranch(ctx, dir)
			if err != nil {
				return err
			}
			cur = cmp.Or(cur, "HEAD")
			spec := cur + "..." + target
			if c.Bool("patch") {
				out, err := git_cmd.Output(ctx, dir, "diff", spec)
				if err != nil {
					return err
				}
				name := git_workflow.PatchFilename(cur, target)
				if err := os.WriteFile(filepath.Join(dir, name), out, 0o644); err != nil {
					return err
				}
				ui.OutputFrom(ctx).Success("patch written: %s", name)
				return nil
			}
			return runGit(ctx, dir, "diff", spec)
		},
	}
	return withSeeAlso(withExamples(withArgs(cmd, gitDiffSpec),
		`treeman git diff`,
		`treeman git diff main`,
		`treeman git diff main --patch`,
	), "treeman git status", "treeman git log")
}

var gitDiffSpec = argsSpec{usage: "[branch]", max: 1}

// gitStatus — `treeman git status` (was gst).
func gitStatus() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "status",
		Usage: "Show a short git status",
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			return runGit(ctx, dir, "status", "--short")
		},
	}, `treeman git status`), "treeman git diff", "treeman worktree show")
}

// gitSwitch — `treeman git switch` (was gcb). Switches the CURRENT
// worktree to another branch in place, creating it off the current one
// when neither a local nor an origin branch has that name; `treeman go`
// is the command that moves to a branch's own worktree. No arg → picker
// over the branches no worktree has checked out, where Ctrl+C or Enter
// on an unmatched query creates the typed branch.
func gitSwitch() *cli.Command {
	cmd := &cli.Command{
		Name:          "switch",
		Usage:         "Switch this worktree to a branch, creating it if needed",
		ShellComplete: branchArgComplete,
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			branch := gitSwitchSpec.first(c)
			if branch == "" {
				branch, err = pickSwitchTarget(dir)
				if err != nil || branch == "" {
					return err
				}
			}
			return switchBranch(ctx, dir, branch)
		},
	}
	return withSeeAlso(withExamples(withArgs(cmd, gitSwitchSpec),
		`treeman git switch`,
		`treeman git switch develop`,
		`treeman git switch feature/KON-1234-new-thing`,
	), "treeman go", "treeman git pull")
}

var gitSwitchSpec = argsSpec{usage: "[branch]", max: 1}

func pickSwitchTarget(dir string) (string, error) {
	branches := switchableBranches(dir)
	res, err := tui.Select(branches, tui.Options{
		Argument: branchArgument, Prompt: "switch to", Secondary: &tui.Secondary{Hint: "create"},
	})
	if err != nil {
		return "", err
	}
	switch res.Outcome {
	case tui.OutcomeAccept:
		return branches[res.Index], nil
	case tui.OutcomeSecondary:
		return strings.TrimSpace(res.Query), nil
	case tui.OutcomeQuit:
	}
	return "", nil
}

func switchBranch(ctx context.Context, dir, branch string) error {
	if worktree.RefExistsLocal(ctx, dir, branch) || worktree.RefExistsRemote(ctx, dir, branch) {
		return runGit(ctx, dir, "switch", branch)
	}
	base, err := currentBranch(ctx, dir)
	if err != nil {
		return err
	}
	if err := runGit(ctx, dir, "switch", "-c", branch); err != nil {
		return err
	}
	git_cmd.RecordBranchBase(ctx, dir, branch, base)
	return nil
}

// gitPull — `treeman git pull` (was gg / ggo). --all pulls all
// branches; --pick pulls a selected origin branch; --base pulls the
// origin branch the current branch was forked off.
func gitPull() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "pull",
		Usage: "Pull the current branch from origin",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "all", Aliases: []string{"a"}, Usage: "pull all branches"},
			&cli.BoolFlag{Name: "pick", Aliases: []string{"p"}, Usage: "pull a selected origin branch"},
			&cli.BoolFlag{Name: "base", Aliases: []string{"b"}, Usage: "pull the origin branch the current branch was forked off"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			if c.Bool("base") {
				if c.Bool("all") || c.Bool("pick") {
					return cli_err.Usagef("--base cannot be combined with --all or --pick")
				}
				base, err := currentBranchBase(ctx, dir)
				if err != nil {
					return err
				}
				return runGit(ctx, dir, "pull", "origin", base)
			}
			if c.Bool("pick") {
				branch, err := pickBranch(allBranches(dir), tui.Options{Prompt: "select branch to pull from origin"})
				if err != nil || branch == "" {
					return err
				}
				return runGit(ctx, dir, "pull", "origin", branch)
			}
			// Ensure an upstream so a bare `git pull` works on a fresh branch.
			branch, err := currentBranch(ctx, dir)
			if err != nil {
				return err
			}
			if branch != "" {
				if git_cmd.RunOptional(ctx, dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}") != nil {
					_ = git_cmd.Run(ctx, dir, "branch", "--set-upstream-to=origin/"+branch)
				}
			}
			if c.Bool("all") {
				return runGit(ctx, dir, "pull", "--all")
			}
			return runGit(ctx, dir, "pull")
		},
	}, `treeman git pull`, `treeman git pull --all`, `treeman git pull --base`), "treeman git fetch", "treeman git push")
}

func currentBranchBase(ctx context.Context, dir string) (string, error) {
	branch, err := currentBranch(ctx, dir)
	if err != nil {
		return "", err
	}
	if branch == "" {
		return "", errors.New("detached HEAD: no current branch to resolve a base branch for")
	}
	if base := git_cmd.ResolveBranchBase(ctx, dir, branch); base != "" {
		return base, nil
	}
	base, err := git_cmd.ForkParent(ctx, dir, branch, defaultBranch(ctx, dir))
	if err != nil {
		return "", fmt.Errorf("infer the base branch of %q: %w", branch, err)
	}
	if base == "" {
		return "", fmt.Errorf("no base branch found for %q: no other origin branch shares its history (use --pick)", branch)
	}
	return base, nil
}

// gitFetch — `treeman git fetch` (was gf).
func gitFetch() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "fetch",
		Usage: "Fetch from origin or every remote",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "all", Aliases: []string{"a"}, Usage: "fetch from every remote"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			if c.Bool("all") {
				return runGit(ctx, dir, "fetch", "--all")
			}
			return runGit(ctx, dir, "fetch")
		},
	}, `treeman git fetch`, `treeman git fetch --all`), "treeman git pull", "treeman worktree sync")
}

// gitStash — `treeman git stash` (was gsa) with `pop` (gsp) and
// `clear` (gcs) subcommands.
func gitStash() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "stash",
		Usage: "Stash all local changes",
		Commands: []*cli.Command{
			withSeeAlso(withExamples(&cli.Command{
				Name:  "pop",
				Usage: "Pop a selected stash",
				Action: func(ctx context.Context, c *cli.Command) error {
					dir, err := gitWorkdir()
					if err != nil {
						return err
					}
					list, _ := git_cmd.String(ctx, dir, "stash", "list")
					if strings.TrimSpace(list) == "" {
						ui.OutputFrom(ctx).Notice("No stashes found.")
						return nil
					}
					lines := strings.Split(list, "\n")
					res, err := tui.Select(lines, tui.Options{Prompt: "pop stash"})
					if err != nil || res.Outcome != tui.OutcomeAccept {
						return err
					}
					ref, _, _ := strings.Cut(lines[res.Index], ":")
					return runGit(ctx, dir, "stash", "pop", ref)
				},
			}, `treeman git stash pop`), "treeman git stash", "treeman git wipe"),
			withSeeAlso(withExamples(&cli.Command{
				Name:  "clear",
				Usage: "Drop the entire stash stack",
				Action: func(ctx context.Context, c *cli.Command) error {
					dir, err := gitWorkdir()
					if err != nil {
						return err
					}
					list, _ := git_cmd.String(ctx, dir, "stash", "list")
					if strings.TrimSpace(list) == "" {
						ui.OutputFrom(ctx).Notice("Stash is empty.")
						return nil
					}
					n := len(strings.Split(list, "\n"))
					if err := ui.RequireConfirmation(fmt.Sprintf("Drop all %d stash(es)?", n), ui.AnswerYes); err != nil {
						return err
					}
					return runGit(ctx, dir, "stash", "clear")
				},
			}, `treeman git stash clear`), "treeman git stash", "treeman git wipe"),
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			return runGit(ctx, dir, "stash")
		},
	}, `treeman git stash`), "treeman git stash pop", "treeman git wipe")
}

// gitWipe — `treeman git wipe` (was gw). Stash + drop local changes.
// --all also clears the entire stash stack.
func gitWipe() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "wipe",
		Usage: "Wipe local changes and drop them",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "all", Aliases: []string{"a"}, Usage: "also clear the entire stash stack"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			if c.Bool("all") {
				if err := ui.RequireConfirmation("Wipe working changes + entire stash stack?", ui.AnswerYes); err != nil {
					return err
				}
				if err := git_cmd.Run(ctx, dir, "stash", "push", "-u"); err != nil {
					return err
				}
				return git_cmd.Run(ctx, dir, "stash", "clear")
			}
			dirty, err := git_env.HasWorkingTreeChanges(ctx, dir)
			if err != nil {
				return err
			}
			if !dirty {
				return nil
			}
			if err := ui.RequireConfirmation("Wipe non-pushed changes on local branch?", ui.AnswerYes); err != nil {
				return err
			}
			wiped, err := wipeChanges(ctx, dir)
			if err != nil {
				return err
			}
			if !wiped {
				ui.OutputFrom(ctx).Notice("Nothing git stash can wipe (e.g. only submodule changes).")
			}
			return nil
		},
	}, `treeman git wipe`, `treeman git wipe --all`), "treeman git stash", "treeman git discard")
}

func wipeChanges(ctx context.Context, dir string) (bool, error) {
	before, err := stashTip(ctx, dir)
	if err != nil {
		return false, err
	}
	if err := git_cmd.Run(ctx, dir, "stash", "push", "-u"); err != nil {
		return false, err
	}
	after, err := stashTip(ctx, dir)
	if err != nil {
		return false, err
	}
	if after == before {
		return false, nil
	}
	return true, git_cmd.Run(ctx, dir, "stash", "drop", "--quiet", "stash@{0}")
}

func stashTip(ctx context.Context, dir string) (string, error) {
	out, err := git_cmd.String(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/stash")
	if err == nil {
		return out, nil
	}
	if ge, ok := errors.AsType[*git_cmd.Error](err); ok && ge.ExitCode == 1 {
		return "", nil
	}
	return "", fmt.Errorf("read stash tip in %s: %w", dir, err)
}

// gitLog — `treeman git log` (was gl). Interactive multi-select log;
// Enter shows a commit, Ctrl+X cherry-picks the marked set, Ctrl+R
// reverts them, Ctrl+Y copies the highlighted hash.
func gitLog() *cli.Command {
	cmd := &cli.Command{
		Name:  "log",
		Usage: "Browse commits with cherry-pick and revert",
		Flags: []cli.Flag{
			// The picker holds the whole list in memory (fzf streamed;
			// we don't) — cap it so huge histories stay instant.
			&cli.IntFlag{Name: "limit", Aliases: []string{"n"}, Value: 300, Usage: "number of commits to load"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			out, err := git_cmd.String(ctx, dir, "log", "--oneline", "--no-color",
				"-n", strconv.Itoa(c.Int("limit")))
			if err != nil {
				return err
			}
			if strings.TrimSpace(out) == "" {
				ui.OutputFrom(ctx).Notice("No commits.")
				return nil
			}
			lines := strings.Split(out, "\n")
			res, err := tui.MultiSelect(lines, tui.Options{
				Prompt: "show",
				Query:  strings.Join(gitLogSpec.all(c), " "), // zsh gl prefilled the filter
				Actions: []tui.Action{
					{Key: "ctrl+x", Name: "cherry-pick", Hint: "cherry-pick", NeedsSelection: true},
					{Key: "ctrl+r", Name: "revert", Hint: "revert", NeedsSelection: true},
					{Key: "ctrl+y", Name: "copy", Hint: "copy hash", NeedsSelection: true},
				},
			})
			if err != nil || res.Outcome != tui.OutcomeAccept {
				return err
			}
			hashOf := func(idx int) string {
				h, _, _ := strings.Cut(lines[idx], " ")
				return h
			}
			switch res.Action {
			case "copy":
				if err := copyClipboard(hashOf(res.Index)); err != nil {
					ui.OutputFrom(ctx).Warn("copy failed: %v", err)
					return nil
				}
				ui.OutputFrom(ctx).Success("copied %s", hashOf(res.Index))
				return nil
			case "cherry-pick", "revert":
				// git log is newest-first; replay oldest-first so history
				// applies forward.
				var hashes []string
				for _, idx := range slices.Backward(res.Indices) {
					hashes = append(hashes, hashOf(idx))
				}
				verb := "cherry-pick"
				if res.Action == "revert" {
					verb = "revert"
				}
				return runGit(ctx, dir, append([]string{verb}, hashes...)...)
			default: // Enter → show the highlighted commit
				return runGit(ctx, dir, "show", "--stat", "--patch", hashOf(res.Index))
			}
		},
	}
	return withSeeAlso(withExamples(withArgs(cmd, gitLogSpec),
		`treeman git log`,
		`treeman git log PROJ-1234`,
	), "treeman git amend", "treeman git undo")
}

var gitLogSpec = argsSpec{usage: "[filter words...]", max: -1}

// copyClipboard writes s to the system clipboard via whichever tool is
// on PATH (wl-copy / xclip / pbcopy). No clipboard dependency — the
// zsh wrapper shelled out the same way.
func copyClipboard(s string) error {
	tools := [][]string{{"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"pbcopy"}}
	for _, t := range tools {
		if _, err := exec.LookPath(t[0]); err != nil {
			continue
		}
		cmd := exec.Command(t[0], t[1:]...) //nolint:noctx // fire-and-forget clipboard write
		cmd.Stdin = strings.NewReader(s)
		return cmd.Run()
	}
	return errors.New("no clipboard tool found (install wl-copy, xclip, or pbcopy)")
}
