package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/cli_err"
)

func TestShellInitPrintsTheContribShim(t *testing.T) {
	for _, shell := range []string{"zsh", "bash", "fish"} {
		t.Run(shell, func(t *testing.T) {
			var out bytes.Buffer
			cmd := ShellInitCmd()
			cmd.Writer = &out
			cmd.ErrWriter = &out
			if err := cmd.Run(t.Context(), []string{"shell-init", shell}); err != nil {
				t.Fatalf("shell-init %s: %v", shell, err)
			}
			contrib, err := os.ReadFile(filepath.Join("..", "..", "..", "contrib", "tm."+shell))
			if err != nil {
				t.Fatal(err)
			}
			if out.String() != string(contrib) {
				t.Errorf("shell-init %s output differs from contrib/tm.%s; run `just sync-docs`", shell, shell)
			}
			if got := out.String(); !strings.Contains(got, "treeman go") {
				t.Errorf("shell-init %s shim does not call treeman go:\n%s", shell, got)
			}
		})
	}
}

func TestShellInitRejectsMissingAndUnknownShell(t *testing.T) {
	for _, args := range [][]string{
		{"shell-init"},
		{"shell-init", "tcsh"},
		{"shell-init", "bash", "extra"},
	} {
		w := &bytes.Buffer{}
		cmd := ShellInitCmd()
		cmd.Writer = w
		cmd.ErrWriter = w
		err := cmd.Run(t.Context(), args)
		if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
			t.Errorf("%v: err = %v (exit %d), want a usage error", args, err, cli_err.ExitCode(err))
		}
	}
}

func TestShellShimsPassSyntaxChecks(t *testing.T) {
	root := filepath.Join("..", "..", "..", "contrib")
	checks := []struct {
		name string
		tool string
		args func(path string) []string
	}{
		{"bash -n", "bash", func(p string) []string { return []string{"-n", p} }},
		{"zsh -n", "zsh", func(p string) []string { return []string{"-n", p} }},
		{"shellcheck", "shellcheck", func(p string) []string { return []string{p} }},
		{"fish -n", "fish", func(p string) []string { return []string{"-n", p} }},
	}
	files := map[string]string{
		"bash -n":    filepath.Join(root, "tm.bash"),
		"zsh -n":     filepath.Join(root, "tm.zsh"),
		"shellcheck": filepath.Join(root, "tm.bash"),
		"fish -n":    filepath.Join(root, "tm.fish"),
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			bin, err := exec.LookPath(tc.tool)
			if err != nil {
				t.Skipf("%s not available: %v", tc.tool, err)
			}
			if out, err := exec.Command(bin, tc.args(files[tc.name])...).CombinedOutput(); err != nil {
				t.Fatalf("%s %s: %v\n%s", tc.tool, files[tc.name], err, out)
			}
		})
	}
}

func TestShellShimsTmDashCdsToPrevious(t *testing.T) {
	shimDir := t.TempDir()
	fakeBin := filepath.Join(shimDir, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(shimDir, "target")
	previous := filepath.Join(shimDir, "previous")
	for _, d := range []string{target, previous} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$TM_FAKE_LOG"
case "$1" in
  go)
    case "$2" in
      -) printf '%s\n' "$TM_FAKE_PREVIOUS" ;;
      main) printf '%s\n' "$TM_FAKE_MAIN" ;;
      .) printf '%s\n' "$TM_FAKE_CURRENT" ;;
      *) printf '%s\n' "$TM_FAKE_TARGET" ;;
    esac
    ;;
  worktree)
    printf 'listed\n'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(fakeBin, "treeman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	baseEnv := append(os.Environ(),
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TM_FAKE_LOG="+filepath.Join(shimDir, "argv.log"),
		"TM_FAKE_TARGET="+target,
		"TM_FAKE_PREVIOUS="+previous,
		"TM_FAKE_MAIN="+filepath.Join(shimDir, "main"),
		"TM_FAKE_CURRENT="+target,
	)
	shells := []struct {
		name string
		args []string
		path string
	}{
		{"bash", []string{"--noprofile", "--norc"}, filepath.Join("..", "..", "..", "contrib", "tm.bash")},
		{"zsh", []string{"-f"}, filepath.Join("..", "..", "..", "contrib", "tm.zsh")},
		{"fish", []string{"--no-config"}, filepath.Join("..", "..", "..", "contrib", "tm.fish")},
	}
	for _, sh := range shells {
		t.Run(sh.name, func(t *testing.T) {
			bin, err := exec.LookPath(sh.name)
			if err != nil {
				t.Skipf("%s not available: %v", sh.name, err)
			}
			shim, err := filepath.Abs(sh.path)
			if err != nil {
				t.Fatal(err)
			}
			var cmdLine string
			if sh.name == "fish" {
				cmdLine = "source $TM_SHIM; cd $TM_START; tm -; pwd"
			} else {
				cmdLine = ". \"$TM_SHIM\"; cd \"$TM_START\"; tm -; pwd"
			}
			cmd := exec.Command(bin, append(sh.args, "-c", cmdLine)...)
			cmd.Env = append(append([]string{}, baseEnv...), "TM_SHIM="+shim, "TM_START="+target)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s shim: %v\n%s", sh.name, err, out)
			}
			if got := strings.TrimSpace(string(out)); got != previous {
				t.Errorf("tm - landed in %q, want %q\n%s", got, previous, out)
			}
			logged, err := os.ReadFile(filepath.Join(shimDir, "argv.log"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(logged), "go -") {
				t.Errorf("tm - did not call `treeman go -`; log:\n%s", logged)
			}
		})
	}
}

func TestShellShimsTmRmDeletesCurrentThenCdsMain(t *testing.T) {
	shimDir := t.TempDir()
	fakeBin := filepath.Join(shimDir, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(shimDir, "current")
	main := filepath.Join(shimDir, "main")
	for _, d := range []string{current, main} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(shimDir, "argv.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$TM_FAKE_LOG"
case "$1" in
  go)
    case "$2" in
      main) printf '%s\n' "$TM_FAKE_MAIN" ;;
      .) printf '%s\n' "$TM_FAKE_CURRENT" ;;
    esac
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(fakeBin, "treeman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	baseEnv := append(os.Environ(),
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TM_FAKE_LOG="+logPath,
		"TM_FAKE_CURRENT="+current,
		"TM_FAKE_MAIN="+main,
	)
	shells := []struct {
		name string
		args []string
		path string
	}{
		{"bash", []string{"--noprofile", "--norc"}, filepath.Join("..", "..", "..", "contrib", "tm.bash")},
		{"zsh", []string{"-f"}, filepath.Join("..", "..", "..", "contrib", "tm.zsh")},
		{"fish", []string{"--no-config"}, filepath.Join("..", "..", "..", "contrib", "tm.fish")},
	}
	for _, sh := range shells {
		t.Run(sh.name, func(t *testing.T) {
			bin, err := exec.LookPath(sh.name)
			if err != nil {
				t.Skipf("%s not available: %v", sh.name, err)
			}
			shim, err := filepath.Abs(sh.path)
			if err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(logPath)
			cmdLine := ". \"$TM_SHIM\"; cd \"$TM_START\"; tm rm; pwd"
			if sh.name == "fish" {
				cmdLine = "source $TM_SHIM; cd $TM_START; tm rm; pwd"
			}
			cmd := exec.Command(bin, append(sh.args, "-c", cmdLine)...)
			cmd.Env = append(append([]string{}, baseEnv...), "TM_SHIM="+shim, "TM_START="+current)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s shim: %v\n%s", sh.name, err, out)
			}
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			if got := lines[len(lines)-1]; got != main {
				t.Errorf("tm rm landed in %q, want %q\n%s", got, main, out)
			}
			logged, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(logged), "worktree delete "+current) {
				t.Errorf("tm rm did not delete the current worktree %s; log:\n%s", current, logged)
			}
		})
	}
}
