package cmd

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	checks := []struct {
		tool  string
		shell string
		args  []string
	}{
		{"bash", "bash", []string{"-n"}},
		{"zsh", "zsh", []string{"-n"}},
		{"shellcheck", "bash", nil},
		{"fish", "fish", []string{"-n"}},
	}
	for _, tc := range checks {
		for _, name := range []shimName{DefaultShimName, "gwt"} {
			t.Run(tc.tool+"/"+string(name), func(t *testing.T) {
				bin, err := exec.LookPath(tc.tool)
				if err != nil {
					t.Skipf("%s not available: %v", tc.tool, err)
				}
				shim := renderedShim(t, tc.shell, name)
				if out, err := exec.Command(bin, append(slices.Clone(tc.args), shim)...).CombinedOutput(); err != nil {
					t.Fatalf("%s %s: %v\n%s", tc.tool, shim, err, out)
				}
			})
		}
	}
}

type shimShell struct {
	name string
	args []string
}

var shimShells = []shimShell{
	{"bash", []string{"--noprofile", "--norc"}},
	{"zsh", []string{"-f"}},
	{"fish", []string{"--no-config"}},
}

const fakeTreemanScript = `#!/bin/sh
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

type fakeWorktrees struct {
	log      string
	main     string
	current  string
	previous string
	target   string
}

func newFakeTreeman(t *testing.T) (fakeWorktrees, []string) {
	t.Helper()
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "bin")
	wt := fakeWorktrees{
		log:      filepath.Join(dir, "argv.log"),
		main:     filepath.Join(dir, "main"),
		current:  filepath.Join(dir, "current"),
		previous: filepath.Join(dir, "previous"),
		target:   filepath.Join(dir, "target"),
	}
	for _, d := range []string{fakeBin, wt.main, wt.current, wt.previous, wt.target} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(fakeBin, "treeman"), []byte(fakeTreemanScript), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(),
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TM_FAKE_LOG="+wt.log,
		"TM_FAKE_MAIN="+wt.main,
		"TM_FAKE_CURRENT="+wt.current,
		"TM_FAKE_PREVIOUS="+wt.previous,
		"TM_FAKE_TARGET="+wt.target,
	)
	return wt, env
}

func contribShim(t *testing.T, shell string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "contrib", "tm."+shell))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func renderedShim(t *testing.T, shell string, name shimName) string {
	t.Helper()
	shim, err := shellShim(shell, name)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), string(name)+"."+shell)
	if err := os.WriteFile(p, []byte(shim), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func runShim(t *testing.T, sh shimShell, env []string, shim, start, calls string) (string, error) {
	t.Helper()
	bin, err := exec.LookPath(sh.name)
	if err != nil {
		t.Skipf("%s not available: %v", sh.name, err)
	}
	load := `. "$TM_SHIM"; cd "$TM_START"; `
	if sh.name == "fish" {
		load = "source $TM_SHIM; cd $TM_START; "
	}
	cmd := exec.Command(bin, append(slices.Clone(sh.args), "-c", load+calls)...)
	cmd.Env = append(slices.Clone(env), "TM_SHIM="+shim, "TM_START="+start)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	logged, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(logged)
}

func TestShellShimsTmDashCdsToPrevious(t *testing.T) {
	for _, sh := range shimShells {
		t.Run(sh.name, func(t *testing.T) {
			wt, env := newFakeTreeman(t)
			out, err := runShim(t, sh, env, contribShim(t, sh.name), wt.target, "tm -; pwd")
			if err != nil {
				t.Fatalf("%s shim: %v\n%s", sh.name, err, out)
			}
			if got := strings.TrimSpace(out); got != wt.previous {
				t.Errorf("tm - landed in %q, want %q\n%s", got, wt.previous, out)
			}
			if logged := readLog(t, wt.log); !strings.Contains(logged, "go -") {
				t.Errorf("tm - did not call `treeman go -`; log:\n%s", logged)
			}
		})
	}
}

func TestShellShimsWithoutArgumentsOpenTheGoPicker(t *testing.T) {
	for _, sh := range shimShells {
		t.Run(sh.name, func(t *testing.T) {
			wt, env := newFakeTreeman(t)
			out, err := runShim(t, sh, env, contribShim(t, sh.name), wt.current, "tm; pwd")
			if err != nil {
				t.Fatalf("%s shim: %v\n%s", sh.name, err, out)
			}
			if got := strings.TrimSpace(out); got != wt.target {
				t.Errorf("bare tm landed in %q, want the picked %q\n%s", got, wt.target, out)
			}
			logged := readLog(t, wt.log)
			if strings.TrimSpace(logged) != "go" {
				t.Errorf("bare tm must call `treeman go` with no argument (its picker); log:\n%s", logged)
			}
		})
	}
}

func TestShellShimsTmLsListsWorktrees(t *testing.T) {
	for _, sh := range shimShells {
		t.Run(sh.name, func(t *testing.T) {
			wt, env := newFakeTreeman(t)
			out, err := runShim(t, sh, env, contribShim(t, sh.name), wt.current, "tm ls")
			if err != nil || strings.TrimSpace(out) != "listed" {
				t.Fatalf("tm ls = %q, %v; want the worktree list", out, err)
			}
		})
	}
}

func TestShellShimsPassFlagsToTreemanGo(t *testing.T) {
	for _, sh := range shimShells {
		t.Run(sh.name, func(t *testing.T) {
			wt, env := newFakeTreeman(t)
			out, err := runShim(t, sh, env, contribShim(t, sh.name), wt.current, "tm -b develop feature/x; pwd")
			if err != nil {
				t.Fatalf("%s shim: %v\n%s", sh.name, err, out)
			}
			if got := strings.TrimSpace(out); got != wt.target {
				t.Errorf("tm -b develop feature/x landed in %q, want %q\n%s", got, wt.target, out)
			}
			if logged := readLog(t, wt.log); !strings.Contains(logged, "go -b develop feature/x") {
				t.Errorf("tm did not pass -b through to treeman go; log:\n%s", logged)
			}
		})
	}
}

func TestShellShimsTmRmDeletesCurrentThenCdsMain(t *testing.T) {
	for _, sh := range shimShells {
		t.Run(sh.name, func(t *testing.T) {
			wt, env := newFakeTreeman(t)
			out, err := runShim(t, sh, env, contribShim(t, sh.name), wt.current, "tm rm --force; pwd")
			if err != nil {
				t.Fatalf("%s shim: %v\n%s", sh.name, err, out)
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if got := lines[len(lines)-1]; got != wt.main {
				t.Errorf("tm rm landed in %q, want %q\n%s", got, wt.main, out)
			}
			if logged := readLog(t, wt.log); !strings.Contains(logged, "worktree delete "+wt.current+" --force\n") {
				t.Errorf("tm rm --force did not delete the current worktree %s with --force; log:\n%s", wt.current, logged)
			}
		})
	}
}

func TestShellShimsRmRefusesInTheMainWorktree(t *testing.T) {
	for _, sh := range shimShells {
		t.Run(sh.name, func(t *testing.T) {
			wt, env := newFakeTreeman(t)
			env = append(env, "TM_FAKE_CURRENT="+wt.main)
			out, err := runShim(t, sh, env, renderedShim(t, sh.name, "gwt"), wt.main, "gwt rm")
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("gwt rm in the main worktree: err = %v, want exit 1\n%s", err, out)
			}
			if !strings.Contains(out, "gwt rm: already in the main worktree") {
				t.Errorf("gwt rm did not say why it refused:\n%s", out)
			}
			if logged := readLog(t, wt.log); strings.Contains(logged, "worktree delete") {
				t.Errorf("gwt rm deleted the main worktree; log:\n%s", logged)
			}
		})
	}
}

func TestParseShimName(t *testing.T) {
	for _, name := range []string{"tm", "gwt", "_tm", "Go2"} {
		if got, err := parseShimName(name); err != nil || string(got) != name {
			t.Errorf("parseShimName(%q) = %q, %v; want it accepted", name, got, err)
		}
	}
	for _, name := range []string{"", "2go", "g-wt", "g wt", "a;b", "$(x)", "treeman", "cd", "builtin"} {
		if _, err := parseShimName(name); cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
			t.Errorf("parseShimName(%q): err = %v, want a usage error", name, err)
		}
	}
}

func TestShellInitNameRenamesFunctionAndCompletion(t *testing.T) {
	registrations := map[string][]string{
		"zsh":  {"\ngwt() {", "\n_gwt_complete() {", "compdef _gwt_complete gwt", `eval "$(treeman shell-init zsh --name gwt)"`},
		"bash": {"\ngwt() {", "\n_gwt_complete() {", "complete -F _gwt_complete gwt", `eval "$(treeman shell-init bash --name gwt)"`},
		"fish": {
			"\nfunction gwt ",
			"\nfunction __gwt_complete_targets",
			`complete -c gwt -f -a "(__gwt_complete_targets)"`,
			"treeman shell-init fish --name gwt | source",
		},
	}
	defaultName := regexp.MustCompile(`\b` + DefaultShimName + `\b`)
	for _, shell := range shellNames() {
		t.Run(shell, func(t *testing.T) {
			var out bytes.Buffer
			cmd := ShellInitCmd()
			cmd.Writer = &out
			cmd.ErrWriter = &out
			if err := cmd.Run(t.Context(), []string{"shell-init", shell, "--name", "gwt"}); err != nil {
				t.Fatalf("shell-init %s --name gwt: %v", shell, err)
			}
			got := out.String()
			for _, want := range registrations[shell] {
				if !strings.Contains(got, want) {
					t.Errorf("shell-init %s --name gwt lacks %q:\n%s", shell, want, got)
				}
			}
			if loc := defaultName.FindStringIndex(got); loc != nil {
				t.Errorf("shell-init %s --name gwt still names %s at byte %d:\n%s", shell, DefaultShimName, loc[0], got)
			}
		})
	}
}

func TestShellInitRejectsAnUnsafeName(t *testing.T) {
	w := &bytes.Buffer{}
	cmd := ShellInitCmd()
	cmd.Writer = w
	cmd.ErrWriter = w
	err := cmd.Run(t.Context(), []string{"shell-init", "zsh", "-n", "rm -rf"})
	if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
		t.Errorf("err = %v (exit %d), want a usage error", err, cli_err.ExitCode(err))
	}
	if w.Len() != 0 {
		t.Errorf("printed a shim for an unsafe name:\n%s", w)
	}
}
