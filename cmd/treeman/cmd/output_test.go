package cmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/stubbedev/treeman/internal/ui"
)

// capturedOutput is an Output whose streams are buffers, attached to a
// context the way the root command attaches the real one.
type capturedOutput struct {
	ctx    context.Context
	out    *ui.Output
	stdout *bytes.Buffer
	stderr *bytes.Buffer
}

func newCapturedOutput(t *testing.T, mode ui.Mode) capturedOutput {
	t.Helper()
	return newCapturedOutputAt(t, mode, ui.VerbosityNormal)
}

func newCapturedOutputAt(t *testing.T, mode ui.Mode, verbosity ui.Verbosity) capturedOutput {
	t.Helper()
	c := capturedOutput{stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
	c.out = ui.NewOutput(ui.OutputConfig{Mode: mode, Verbosity: verbosity, Stdout: c.stdout, Stderr: c.stderr})
	c.ctx = ui.WithOutput(t.Context(), c.out)
	return c
}
