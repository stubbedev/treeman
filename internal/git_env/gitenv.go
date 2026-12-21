// Package git_env resolves the main-repo root from any directory
// inside the repo — including linked worktrees, where the
// `.git` file is a gitlink pointing at the main repo's `.git/
// worktrees/<name>/` directory.
//
// `treeman` needs this because `.treeman.yaml` + the seed dump
// live in the main checkout, not in linked worktrees. A CLI run
// from inside `<main>/.worktrees/PROJ-1` must resolve `<main>` for
// config loading + dump path resolution.
package git_env

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/stubbedev/treeman/internal/git_cmd"
)

var ErrNoMainRoot = errors.New("no main repo found (no git-common-dir / .git / .treeman.yaml in any ancestor)")

// MainRoot returns the main-repo working directory, even when
// `start` is inside a linked worktree. Resolution order:
//
//  1. `git -C start rev-parse --git-common-dir` — gives `<main>/.git`
//     when start is a linked worktree; gives `<main>/.git` when
//     start is the main checkout. Strip the trailing `.git`.
//  2. Walk up looking for `.git` (regular repo / main checkout).
//  3. Walk up looking for `.treeman.yaml` (works for treeman-aware
//     repos that aren't git repos — rare).
//
// Returns "" + ErrNoMainRoot when none of these find a root.
func MainRoot(ctx context.Context, start string) (string, error) {
	if abs, err := filepath.Abs(start); err == nil {
		start = abs
	}

	// git-common-dir resolves linked worktrees → main repo's .git.
	common, err := git_cmd.String(ctx, start, "rev-parse", "--git-common-dir")
	if err == nil {
		if !filepath.IsAbs(common) {
			// `git rev-parse` returns relative paths inside the
			// repo when started from a non-toplevel dir. Resolve
			// against start.
			common = filepath.Join(start, common)
		}
		// Canonicalise (the gitdir for a linked worktree is
		// <main>/.git on disk; we want <main>).
		common, _ = filepath.EvalSymlinks(common)
		if before, ok := strings.CutSuffix(common, string(filepath.Separator)+".git"); ok {
			return before, nil
		}
		return common, nil
	}

	// Fallbacks for non-git dirs.
	dir := start
	for {
		if fi, err := os.Stat(filepath.Join(dir, ".treeman.yaml")); err == nil && !fi.IsDir() {
			return dir, nil
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("resolve the main repo of %s: %w", start, ErrNoMainRoot)
		}
		dir = parent
	}
}

// WorktreeTop returns the top-level directory of the working tree (main
// checkout or linked worktree) that contains dir.
func WorktreeTop(ctx context.Context, dir string) (string, error) {
	top, err := git_cmd.String(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("find the git worktree containing %s: %w", dir, err)
	}
	return top, nil
}

// IsLinkedWorktree returns true when `path` is a linked worktree
// (its `.git` is a regular file gitlink, not a directory).
func IsLinkedWorktree(path string) bool {
	fi, err := os.Stat(filepath.Join(path, ".git"))
	if err != nil {
		return false
	}
	return !fi.IsDir()
}

// IsGitWorktree returns true when `path` is any git working tree —
// the main checkout or a standalone clone (`.git` directory) or a
// linked worktree (`.git` gitlink file). A directory that merely
// holds leftovers from a torn-down worktree has no `.git` at all,
// which is exactly the case callers use this to reject.
func IsGitWorktree(path string) bool {
	_, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil
}

// statusEmpty runs `git status --porcelain=v1` with the given extra
// args and reports whether it printed nothing. Runs WITHOUT
// GIT_OPTIONAL_LOCKS=0 (readOnly=false) so git persists the refreshed
// index stat-cache — with it, every call re-lstats the entire tracked
// tree, which dominated repeated status checks on multi-GB worktrees.
func statusEmpty(ctx context.Context, path string, args ...string) (bool, error) {
	out, err := git_cmd.OutputRW(ctx, path, false, append([]string{"status", "--porcelain=v1"}, args...)...)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "", nil
}

// IsWorktreeClean reports whether TRACKED files have no uncommitted
// changes (`-uno`: untracked files deliberately don't count — the
// dirty definition the daemon's merge-safety check uses, and matches
// what blocks a checkout / fast-forward). Callers that destroy or
// display state (wipe, delete confirms, dirty markers) want
// HasWorkingTreeChanges instead.
func IsWorktreeClean(ctx context.Context, path string) (bool, error) {
	return statusEmpty(ctx, path, "-uno")
}

// HasWorkingTreeChanges reports whether the worktree differs from HEAD
// in ANY way, including untracked files. This is the destructive-op
// definition: wiping or deleting a worktree with untracked files loses
// them, so those guards must count.
func HasWorkingTreeChanges(ctx context.Context, path string) (bool, error) {
	clean, err := statusEmpty(ctx, path)
	return !clean, err
}

// HasUnpushedCommits returns true when the worktree's HEAD has
// commits not reachable from its upstream tracking branch. Used to
// avoid silently dropping work on auto-remove.
func HasUnpushedCommits(ctx context.Context, path string) (bool, error) {
	ref, err := git_cmd.String(ctx, path, "symbolic-ref", "-q", "HEAD")
	if gerr, ok := errors.AsType[*git_cmd.Error](err); ok && gerr.ExitCode == 1 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the branch of %s: %w", path, err)
	}
	upstream, err := git_cmd.String(ctx, path, "for-each-ref", "--format=%(upstream)", ref)
	if err != nil {
		return false, fmt.Errorf("read the upstream of %s in %s: %w", ref, path, err)
	}
	if upstream == "" {
		return false, nil
	}
	err = git_cmd.RunOptional(ctx, path, "rev-parse", "--verify", "--quiet", upstream)
	if gerr, ok := errors.AsType[*git_cmd.Error](err); ok && gerr.ExitCode == 1 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check that upstream %s of %s exists in %s: %w", upstream, ref, path, err)
	}
	count, err := git_cmd.String(ctx, path, "rev-list", upstream+"..HEAD", "--count")
	if err != nil {
		return false, fmt.Errorf("count commits of %s ahead of %s in %s: %w", ref, upstream, path, err)
	}
	return count != "0", nil
}

// HeadPath returns the absolute path of a working tree's HEAD file,
// following the `gitdir:` gitlink redirect when `.git` is a regular
// file (linked worktrees). This is a plain file read — `git
// symbolic-ref` / `branch --show-current` forks are replaceable by it
// everywhere the branch name of a known worktree is needed.
func HeadPath(worktree string) (string, error) {
	dotGit := filepath.Join(worktree, ".git")
	fi, err := os.Stat(dotGit)
	if err != nil {
		return "", fmt.Errorf("stat .git: %w", err)
	}
	if fi.IsDir() {
		return filepath.Join(dotGit, "HEAD"), nil
	}
	body, err := os.ReadFile(dotGit)
	if err != nil {
		return "", fmt.Errorf("read gitlink: %w", err)
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(body)), "gitdir: ")
	if !ok {
		return "", fmt.Errorf("gitlink missing %q prefix", "gitdir: ")
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(worktree, gitdir)
	}
	return filepath.Join(gitdir, "HEAD"), nil
}

// IndexLock names the file in a git dir that git holds while it
// rewrites the index.
const IndexLock = "index.lock"

// GitDir returns the git directory of a working tree, where its HEAD,
// index and merge or rebase state live. For a linked worktree that is
// the admin dir under <common>/worktrees/<name>/, not the repo's shared
// common dir.
func GitDir(worktree string) (string, error) {
	headPath, err := HeadPath(worktree)
	if err != nil {
		return "", err
	}
	return filepath.Dir(headPath), nil
}

// DetectBranch reads the HEAD of a worktree (handles gitlink files
// for linked worktrees). Returns "" if detached HEAD or unreadable.
func DetectBranch(_ context.Context, worktree string) string {
	headPath, err := HeadPath(worktree)
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(headPath)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(b))
	const prefix = "ref: refs/heads/"
	if after, ok := strings.CutPrefix(line, prefix); ok {
		return after
	}
	return ""
}
