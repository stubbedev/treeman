package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/git_workflow"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
)

// runGitEnv runs a terminal-wired git command with extra env entries.
func runGitEnv(ctx context.Context, dir string, env []string, args ...string) error {
	return git_cmd.RunInteractiveEnv(ctx, dir, env, os.Stdin, os.Stdout, os.Stderr, args...)
}

// gitAmend — `treeman git amend`. Amend the last commit; --no-edit
// folds the staged changes in without reopening the message.
func gitAmend() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "amend",
		Usage: "Amend the last commit",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "no-edit", Usage: "keep the existing message; just fold in staged changes"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			args := []string{"commit", "--amend"}
			if c.Bool("no-edit") {
				args = append(args, "--no-edit")
			}
			return runGit(ctx, dir, args...)
		},
	}, `treeman git amend`, `treeman git amend --no-edit`), "treeman git undo", "treeman git fixup")
}

// gitUndo — `treeman git undo`. Uncommit the last commit, keeping its
// changes staged (`reset --soft HEAD~1`).
func gitUndo() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "undo",
		Usage: "Undo the last commit, keeping changes staged",
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			subject, _ := git_cmd.String(ctx, dir, "log", "-1", "--format=%h %s")
			if err := runGit(ctx, dir, "reset", "--soft", "HEAD~1"); err != nil {
				return err
			}
			if subject != "" {
				ui.OutputFrom(ctx).Success("undid %s — changes kept staged", subject)
			}
			return nil
		},
	}, `treeman git undo`), "treeman git amend", "treeman git fixup")
}

// gitDiscard — `treeman git discard`. Interactive picker to throw away
// working-tree changes on selected files (per-file complement to
// `git wipe`). Modified/deleted → `git restore`; untracked → delete.
func gitDiscard() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "discard",
		Usage: "Discard changes on selected files",
		Action: func(ctx context.Context, c *cli.Command) error {
			base, err := gitWorkdir()
			if err != nil {
				return err
			}
			dir, err := git_env.WorktreeTop(ctx, base) // porcelain paths are root-relative
			if err != nil {
				return err
			}
			rows, err := stageRows(ctx, dir)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				ui.OutputFrom(ctx).Notice("Nothing to discard.")
				return nil
			}
			sortStageRows(rows)
			items := make([]string, len(rows))
			for i, r := range rows {
				items[i] = r.Kind.String() + "  " + r.Path
			}
			res, err := tui.MultiSelect(items, tui.Options{
				Prompt: "discard",
				Header: "[M]odified / [D]eleted → restore   [A]dded → delete untracked",
			})
			if errors.Is(err, tui.ErrCanceled) {
				return nil
			}
			if err != nil {
				return err
			}
			if len(res.Indices) == 0 {
				return nil
			}
			if err := ui.RequireConfirmation(
				"Discard changes on "+plural(len(res.Indices), "file", "files")+" (irreversible)?",
				ui.AnswerNo,
			); err != nil {
				return err
			}
			for _, idx := range res.Indices {
				r := rows[idx]
				switch r.Kind {
				case git_workflow.StageAdded: // untracked → remove from disk
					if err := os.RemoveAll(filepath.Join(dir, r.Path)); err != nil {
						ui.OutputFrom(ctx).Warn("rm %s: %v", r.Path, err)
					}
				default: // StageModified, StageDeleted → restore from index
					if err := git_cmd.Run(ctx, dir, "restore", "--", r.Path); err != nil {
						ui.OutputFrom(ctx).Warn("restore %s: %v", r.Path, err)
					}
				}
			}
			return runGit(ctx, dir, "status", "--short")
		},
	}, `treeman git discard`), "treeman git wipe", "treeman git add")
}

// gitBranchDelete — `treeman git branch-delete`. Multi-select picker to
// delete local branches; branches already merged into HEAD are marked
// so it's obvious which are safe.
func gitBranchDelete() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "branch-delete",
		Usage: "Delete local branches from a picker",
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			current, err := currentBranch(ctx, dir)
			if err != nil {
				return err
			}
			merged := mergedBranches(ctx, dir)
			var names, items []string
			for _, b := range listGitBranches(dir, false) {
				if b == current {
					continue // can't delete the checked-out branch
				}
				label := b
				if merged[b] {
					label += ui.Dim(" (merged)")
				}
				names = append(names, b)
				items = append(items, label)
			}
			if len(names) == 0 {
				ui.OutputFrom(ctx).Notice("No other local branches to delete.")
				return nil
			}
			// Rows carry a dim " (merged)" marker; match the raw names.
			res, err := tui.MultiSelect(items, tui.Options{Prompt: "delete branches", Values: names})
			if errors.Is(err, tui.ErrCanceled) {
				return nil
			}
			if err != nil {
				return err
			}
			if len(res.Indices) == 0 {
				return nil
			}
			if err := ui.RequireConfirmation(
				"Delete "+plural(len(res.Indices), "local branch", "local branches")+"?",
				ui.AnswerNo,
			); err != nil {
				return err
			}
			for _, idx := range res.Indices {
				// -D (force): the user explicitly picked these, and the
				// (merged) marker already flags the unmerged ones.
				if err := git_cmd.Run(ctx, dir, "branch", "-D", names[idx]); err != nil {
					ui.OutputFrom(ctx).Warn("delete %s: %v", names[idx], err)
				} else {
					ui.OutputFrom(ctx).Success("deleted %s", names[idx])
				}
			}
			return nil
		},
	}, `treeman git branch-delete`), "treeman git push", "treeman go")
}

// gitSyncBranch — `treeman git sync-branch`. Bring the current branch
// up to date with its base: fetch, then merge (or --rebase) the base in.
func gitSyncBranch() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "sync-branch",
		Usage: "Update the branch from its base",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "base", Aliases: []string{"b"}, Usage: "base branch (default: repo default branch)"},
			&cli.BoolFlag{Name: "rebase", Usage: "rebase onto the base instead of merging"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			base := c.String("base")
			if base == "" {
				base = defaultBranch(ctx, dir)
			}
			if base == "" {
				return errors.New("could not determine a base branch (pass --base)")
			}
			if err := runGit(ctx, dir, "fetch", "origin", base); err != nil {
				return err
			}
			if c.Bool("rebase") {
				return runGit(ctx, dir, "rebase", "origin/"+base)
			}
			return runGit(ctx, dir, "merge", "origin/"+base)
		},
	}, `treeman git sync-branch`, `treeman git sync-branch --rebase`), "treeman git pull", "treeman git push")
}

// gitFixup — `treeman git fixup`. Commit the staged changes as a
// `fixup!` of a picked commit, then autosquash-rebase so it folds in
// (unless --no-rebase).
func gitFixup() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:  "fixup",
		Usage: "Fold staged changes into a picked commit",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "no-rebase", Usage: "create the fixup! commit but skip the autosquash rebase"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			dir, err := gitWorkdir()
			if err != nil {
				return err
			}
			out, err := git_cmd.String(ctx, dir, "log", "--oneline", "-n", "50", "--no-color")
			if err != nil || strings.TrimSpace(out) == "" {
				return errors.New("no commits to fix up")
			}
			lines := strings.Split(out, "\n")
			res, err := tui.Select(lines, tui.Options{Prompt: "fixup target"})
			if errors.Is(err, tui.ErrCanceled) {
				return nil
			}
			if err != nil {
				return err
			}
			if res.Index < 0 {
				return nil
			}
			hash, _, _ := strings.Cut(lines[res.Index], " ")
			if err := runGit(ctx, dir, "commit", "--fixup="+hash); err != nil {
				return err
			}
			if c.Bool("no-rebase") {
				ui.OutputFrom(ctx).Hint("run `git rebase -i --autosquash %s^` to fold it in", hash)
				return nil
			}
			// Non-interactive autosquash: GIT_SEQUENCE_EDITOR=true accepts
			// the generated todo list as-is (the fixup! line is already
			// marked), GIT_EDITOR=true guards any incidental message edit.
			return runGitEnv(ctx, dir,
				[]string{"GIT_SEQUENCE_EDITOR=true", "GIT_EDITOR=true"},
				"rebase", "-i", "--autosquash", hash+"^")
		},
	}, `treeman git fixup`, `treeman git fixup --no-rebase`), "treeman git commit", "treeman git amend")
}

// mergedBranches returns the set of local branches already merged into
// the current HEAD (safe to delete).
func mergedBranches(ctx context.Context, dir string) map[string]bool {
	out, err := git_cmd.String(ctx, dir, "branch", "--merged", "--format=%(refname:short)")
	if err != nil {
		return nil
	}
	set := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		if b := strings.TrimSpace(line); b != "" {
			set[b] = true
		}
	}
	return set
}

// plural renders "<n> <noun>" picking the singular or plural noun.
func plural(n int, singular, many string) string {
	noun := many
	if n == 1 {
		noun = singular
	}
	return fmt.Sprintf("%d %s", n, noun)
}
