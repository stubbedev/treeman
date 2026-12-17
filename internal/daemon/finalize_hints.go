package daemon

import (
	"errors"
	"fmt"

	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/shell_env"
)

// setupFailure adds the hint matching why the setup step failed. When
// the hook environment never loaded, no hook ran, so the contract hint
// about database-touching hooks would mislead (#198).
func setupFailure(err error) error {
	if de, ok := errors.AsType[*shell_env.DirenvError](err); ok {
		return fmt.Errorf("%w\nhint: %s", err, envLoadHint(de))
	}
	// Setup steps run BEFORE the engine databases exist (deps must
	// install so migrate can find them) — a hook that boots the app and
	// queries the DB here hits "Unknown database" (#18).
	return fmt.Errorf(
		"%w\nhint: %s steps run before this worktree's databases exist; move any app-boot / DB-touching step to %s. Retry this worktree with `treeman worktree setup`",
		err,
		hooks.Setup,
		hooks.Ready,
	)
}

func envLoadHint(de *shell_env.DirenvError) string {
	noHookRan := fmt.Sprintf("loading this worktree's direnv environment failed before any %s step ran", hooks.Setup)
	switch de.Failure {
	case shell_env.DirenvTimedOut:
		return noHookRan + "; a cold `use flake` build keeps running in the nix daemon after the timeout. Once `direnv exec . true` returns promptly in the worktree, retry with `treeman worktree setup`"
	case shell_env.DirenvInterrupted:
		return noHookRan + " because the run was stopped; retry with `treeman worktree setup`"
	default:
		return noHookRan + "; fix the `.envrc` (or run `direnv allow` in the worktree), then retry with `treeman worktree setup`"
	}
}
