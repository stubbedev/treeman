package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestResolveMode(t *testing.T) {
	cases := []struct {
		json, plain, terminal bool
		want                  Mode
	}{
		{false, false, true, ModeHuman},
		{false, false, false, ModePlain},
		{false, true, true, ModePlain},
		{true, false, true, ModeJSON},
		{true, false, false, ModeJSON},
	}
	for _, tc := range cases {
		got, err := ResolveMode(tc.json, tc.plain, tc.terminal)
		if err != nil || got != tc.want {
			t.Errorf("ResolveMode(json=%v, plain=%v, terminal=%v) = %v, %v; want %v", tc.json, tc.plain, tc.terminal, got, err, tc.want)
		}
	}
	if _, err := ResolveMode(true, true, true); err == nil {
		t.Error("--json with --plain must fail")
	}
}

func newBufferedOutput(mode Mode, verbosity Verbosity) (*Output, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return NewOutput(OutputConfig{Mode: mode, Verbosity: verbosity, Stdout: &stdout, Stderr: &stderr}), &stdout, &stderr
}

// TestOutputResult pins the stream contract: the result, and only the
// result, goes to stdout — as JSON in JSON mode, as text otherwise.
func TestOutputResult(t *testing.T) {
	type doc struct {
		Path string `json:"path"`
	}
	text := func(w io.Writer) { _, _ = fmt.Fprintln(w, "/the/path") }

	o, stdout, stderr := newBufferedOutput(ModeJSON, VerbosityVerbose)
	o.Info("working")
	if err := o.Result(doc{Path: "/the/path"}, text); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); got != `{"path":"/the/path"}`+"\n" {
		t.Errorf("JSON stdout = %q", got)
	}
	if !strings.Contains(stderr.String(), "working") {
		t.Errorf("status line belongs on stderr, got %q", stderr.String())
	}

	for _, mode := range []Mode{ModeHuman, ModePlain} {
		o, stdout, _ := newBufferedOutput(mode, VerbosityNormal)
		if err := o.Result(doc{Path: "/the/path"}, text); err != nil {
			t.Fatal(err)
		}
		if got := stdout.String(); got != "/the/path\n" {
			t.Errorf("mode %v stdout = %q, want the text", mode, got)
		}
	}
}

// TestOutputQuiet pins --quiet: status lines, hints and warnings are
// dropped, errors are not.
func TestOutputQuiet(t *testing.T) {
	o, stdout, stderr := newBufferedOutput(ModeHuman, VerbosityQuiet)
	o.Success("done")
	o.Notice("empty")
	o.Info("fact")
	o.Warn("careful")
	o.Hint("next")
	o.Tip("maybe")
	o.Error("broke")
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing", stdout.String())
	}
	if got := stderr.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "broke") {
		t.Errorf("stderr = %q, want only the error", got)
	}
	if o.LiveProgress() {
		t.Error("--quiet must not draw live progress")
	}
}

func TestOutputNormalLeavesOutDetailAndTips(t *testing.T) {
	o, _, stderr := newBufferedOutput(ModeHuman, VerbosityNormal)
	o.Success("done")
	o.Notice("empty")
	o.Info("progress detail")
	o.Warn("careful")
	o.Hint("fix it")
	o.Tip("optional tip")
	got := stderr.String()
	for _, want := range []string{"done", "empty", "careful", "fix it"} {
		if !strings.Contains(got, want) {
			t.Errorf("stderr = %q, want %q by default", got, want)
		}
	}
	for _, unwanted := range []string{"progress detail", "optional tip"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("stderr = %q, want %q only under --verbose", got, unwanted)
		}
	}
	if o.Verbose() {
		t.Error("default output must not report verbose")
	}
}

func TestOutputVerbosePrintsDetailAndTips(t *testing.T) {
	o, _, stderr := newBufferedOutput(ModeHuman, VerbosityVerbose)
	o.Info("progress detail")
	o.Tip("optional tip")
	if got := stderr.String(); !strings.Contains(got, "progress detail") || !strings.Contains(got, "optional tip") {
		t.Errorf("stderr = %q, want detail and tips under --verbose", got)
	}
	if !o.Verbose() {
		t.Error("--verbose output must report verbose")
	}
}

func TestResolveVerbosity(t *testing.T) {
	for _, tc := range []struct {
		quiet, verbose bool
		want           Verbosity
	}{
		{false, false, VerbosityNormal},
		{true, false, VerbosityQuiet},
		{false, true, VerbosityVerbose},
	} {
		if got, err := ResolveVerbosity(tc.quiet, tc.verbose); err != nil || got != tc.want {
			t.Errorf("ResolveVerbosity(%v, %v) = %v, %v; want %v", tc.quiet, tc.verbose, got, err, tc.want)
		}
	}
	if _, err := ResolveVerbosity(true, true); err == nil {
		t.Error("--quiet with --verbose must fail")
	}
}

// TestOutputTablePlain pins plain tables: no header, no rule, no
// colour, no truncation, tab-separated, one record per line.
func TestOutputTablePlain(t *testing.T) {
	long := strings.Repeat("x", 300)
	tbl := NewTable("ID", "PATH")
	tbl.Row("\x1b[31m1\x1b[0m", long)
	tbl.Row("2", "a\tb\nc")
	o, stdout, _ := newBufferedOutput(ModePlain, VerbosityNormal)
	o.Table(tbl)
	want := "1\t" + long + "\n2\ta b c\n"
	if got := stdout.String(); got != want {
		t.Errorf("plain table = %q, want %q", got, want)
	}
}

func TestOutputFromWithoutOutputPanics(t *testing.T) {
	defer func() {
		if err, ok := recover().(error); !ok || !errors.Is(err, ErrNoOutput) {
			t.Errorf("recovered %v, want ErrNoOutput", err)
		}
	}()
	OutputFrom(context.Background())
	t.Error("OutputFrom did not panic")
}
