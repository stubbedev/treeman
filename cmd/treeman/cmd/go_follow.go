package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
)

const shellEnvName = "SHELL"

func requireFollowTerminal(ctx context.Context) error {
	if ui.OutputFrom(ctx).Mode() == ui.ModeJSON {
		return cli_err.Usagef("--%s and --%s are mutually exclusive", followFlagName, ui.JSONFlagName)
	}
	if !tui.Interactive() || !ui.IsStdoutTTY() {
		return cli_err.Usagef(
			"--%s needs a terminal; use cd \"$(treeman go ...)\" or the tm function from `treeman shell-init`",
			followFlagName,
		)
	}
	return nil
}

func followShell(getenv func(string) string, lookPath func(string) (string, error)) (string, error) {
	shell := getenv(shellEnvName)
	if shell == "" {
		return "", cli_err.Usagef("--%s opens $%s, which is not set", followFlagName, shellEnvName)
	}
	path, err := lookPath(shell)
	if err != nil {
		return "", fmt.Errorf("find the shell $%s=%s: %w", shellEnvName, shell, err)
	}
	return path, nil
}

func followEnv(environ []string, oldDir, dir string) []string {
	env := slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		return strings.HasPrefix(kv, "PWD=") || strings.HasPrefix(kv, "OLDPWD=")
	})
	return append(env, "PWD="+dir, "OLDPWD="+oldDir)
}

func followInto(ctx context.Context, dir string) error {
	shell, err := followShell(os.Getenv, exec.LookPath)
	if err != nil {
		return err
	}
	oldDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("read the current directory: %w", err)
	}
	if err := os.Chdir(dir); err != nil {
		return fmt.Errorf("enter %s: %w", dir, err)
	}
	ui.OutputFrom(ctx).Notice("opening %s in %s; exit it to return", shell, dir)
	if err := syscall.Exec(shell, []string{shell}, followEnv(os.Environ(), oldDir, dir)); err != nil {
		return fmt.Errorf("open the shell %s in %s: %w", shell, dir, err)
	}
	return nil
}
