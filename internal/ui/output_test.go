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

func newBufferedOutput(mode Mode, quiet bool) (*Output, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return NewOutput(OutputConfig{Mode: mode, Quiet: quiet, Stdout: &stdout, Stderr: &stderr}), &stdout, &stderr
}

// TestOutputResult pins the stream contract: the result, and only the
// result, goes to stdout — as JSON in JSON mode, as text otherwise.
func TestOutputResult(t *testing.T) {
	type doc struct {
		Path string `json:"path"`
	}
	text := func(w io.Writer) { _, _ = fmt.Fprintln(w, "/the/path") }

	o, stdout, stderr := newBufferedOutput(ModeJSON, false)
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
		o, stdout, _ := newBufferedOutput(mode, false)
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
	o, stdout, stderr := newBufferedOutput(ModeHuman, true)
	o.Success("done")
	o.Info("fact")
	o.Warn("careful")
	o.Hint("next")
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

// TestOutputTablePlain pins plain tables: no header, no rule, no
// colour, no truncation, tab-separated, one record per line.
func TestOutputTablePlain(t *testing.T) {
	long := strings.Repeat("x", 300)
	tbl := NewTable("ID", "PATH")
	tbl.Row("\x1b[31m1\x1b[0m", long)
	tbl.Row("2", "a\tb\nc")
	o, stdout, _ := newBufferedOutput(ModePlain, false)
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
