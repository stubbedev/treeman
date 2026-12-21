package worktree

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/template"
)

// checkoutPendingMarker names the file in a worktree's git dir that
// says its tracked files were left for FinishCheckout to write. It
// survives a daemon restart, and tells such a worktree apart from one
// the user added with `git worktree add --no-checkout`.
const checkoutPendingMarker = "treeman-checkout-pending"

const postCheckoutHook = "post-checkout"

// DeferredCheckout is the part of a create that writes the worktree's
// files, left for the caller to run off the create's latency path.
type DeferredCheckout struct {
	cfg      *config.Config
	repoRoot string
	wtPath   string
	tplCtx   template.Context
}

// Apply writes the tracked files, then the `files:` patches, so the
// tree is clean as soon as it is complete.
func (d DeferredCheckout) Apply(ctx context.Context, sink Sink) error {
	if err := FinishCheckout(ctx, d.wtPath); err != nil {
		return err
	}
	frontloadPatches(ctx, d.cfg, d.repoRoot, d.wtPath, d.tplCtx, sink)
	return nil
}

func markCheckoutPending(wtPath string) error {
	gitDir, err := git_env.GitDir(wtPath)
	if err != nil {
		return fmt.Errorf("mark the checkout of %s as pending: %w", wtPath, err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, checkoutPendingMarker), nil, 0o644); err != nil {
		return fmt.Errorf("mark the checkout of %s as pending: %w", wtPath, err)
	}
	return nil
}

// FinishCheckout writes the tracked files of a worktree created with a
// deferred checkout and runs its post-checkout hook, as `git worktree
// add` would have. It does nothing in any other worktree, nor once the
// worktree has an index: its files are there then, and may carry the
// user's edits. The caller must hold the worktree's finalize claim.
func FinishCheckout(ctx context.Context, wtPath string) error {
	gitDir, err := git_env.GitDir(wtPath)
	if err != nil {
		return fmt.Errorf("check out the files of %s: %w", wtPath, err)
	}
	marker := filepath.Join(gitDir, checkoutPendingMarker)
	if _, err := os.Stat(marker); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("check whether the checkout of %s is pending: %w", wtPath, err)
	}
	_, err = os.Stat(filepath.Join(gitDir, "index"))
	if err == nil {
		return clearCheckoutPending(marker)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check whether %s has an index: %w", wtPath, err)
	}
	// An interrupted earlier attempt leaves its lock behind.
	if err := os.Remove(filepath.Join(gitDir, git_env.IndexLock)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the stale index lock of %s: %w", wtPath, err)
	}
	if _, err := git_cmd.OutputRW(ctx, wtPath, false, "reset", "--hard", "--quiet", "--no-recurse-submodules"); err != nil {
		return fmt.Errorf("check out the files of %s: %w", wtPath, err)
	}
	if err := clearCheckoutPending(marker); err != nil {
		return err
	}
	return runPostCheckoutHook(ctx, wtPath)
}

func clearCheckoutPending(marker string) error {
	if err := os.Remove(marker); err != nil {
		return fmt.Errorf("record the checkout as finished: %w", err)
	}
	return nil
}

func runPostCheckoutHook(ctx context.Context, wtPath string) error {
	head, err := git_cmd.String(ctx, wtPath, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("read the checked out commit of %s: %w", wtPath, err)
	}
	noPrevious := strings.Repeat("0", len(head))
	if _, err := git_cmd.OutputRW(ctx, wtPath, false,
		"hook", "run", "--ignore-missing", postCheckoutHook, "--", noPrevious, head, "1"); err != nil {
		return fmt.Errorf("run the %s hook in %s: %w", postCheckoutHook, wtPath, err)
	}
	return nil
}
