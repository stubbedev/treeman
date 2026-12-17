package ui

import (
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/cli_err"
)

func TestConfirmWithoutTerminalNeedsYes(t *testing.T) {
	var out strings.Builder
	env := promptEnv{in: strings.NewReader("y\n"), out: &out, terminal: false}
	ok, err := confirm(env, "drop it?", AnswerYes, []string{"a — dirty", "b — unpushed"})
	if ok {
		t.Fatal("confirmed without a terminal and without --yes")
	}
	if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
		t.Fatalf("err = %v, want a usage error", err)
	}
	for _, want := range []string{"confirmation required; pass --yes", "drop it?", "a — dirty", "b — unpushed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if out.Len() != 0 {
		t.Errorf("nothing should be printed when nobody can answer, got %q", out.String())
	}
}

func TestConfirmAssumeYesProceedsAndSaysSo(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		var out strings.Builder
		env := promptEnv{in: strings.NewReader("n\n"), out: &out, terminal: terminal, assumeYes: true}
		ok, err := confirm(env, "drop it?", AnswerNo, []string{"a — dirty"})
		if err != nil || !ok {
			t.Fatalf("terminal=%v: confirm = %v, %v; want true, nil", terminal, ok, err)
		}
		for _, want := range []string{"drop it?", "a — dirty", "--yes"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("terminal=%v: stderr %q does not name %q", terminal, out.String(), want)
			}
		}
	}
}

func TestConfirmReadsTheAnswer(t *testing.T) {
	cases := []struct {
		input string
		def   Answer
		want  bool
	}{
		{"y\n", AnswerNo, true},
		{"\n", AnswerNo, false},
		{"maybe\n", AnswerNo, false},
		{"\n", AnswerYes, true},
		{"n\n", AnswerYes, false},
		{"NO\n", AnswerYes, false},
		{"yes", AnswerNo, true},
		{"", AnswerYes, false},
	}
	for _, tc := range cases {
		var out strings.Builder
		env := promptEnv{in: strings.NewReader(tc.input), out: &out, terminal: true}
		got, err := confirm(env, "go?", tc.def, nil)
		if err != nil {
			t.Fatalf("input %q: %v", tc.input, err)
		}
		if got != tc.want {
			t.Errorf("input %q default %v = %v, want %v", tc.input, tc.def, got, tc.want)
		}
		if !strings.Contains(out.String(), "go?") {
			t.Errorf("input %q: prompt %q does not show the question", tc.input, out.String())
		}
	}
}

func TestRequireConfirmationRefusesADecline(t *testing.T) {
	var out strings.Builder
	env := promptEnv{in: strings.NewReader("n\n"), out: &out, terminal: true}
	err := requireConfirmation(env, "drop it?", AnswerYes, nil)
	if cli_err.ExitCode(err) != cli_err.KindConflict.ExitCode() || !strings.Contains(err.Error(), "drop it?") {
		t.Fatalf("err = %v, want a conflict naming the question", err)
	}
	env = promptEnv{in: strings.NewReader("y\n"), out: &out, terminal: true}
	if err := requireConfirmation(env, "drop it?", AnswerNo, nil); err != nil {
		t.Fatalf("an accepted confirmation must proceed, got %v", err)
	}
}
