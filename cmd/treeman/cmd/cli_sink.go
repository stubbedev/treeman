package cmd

import "github.com/stubbedev/treeman/internal/ui"

// cliSink routes the wt orchestrator's status lines to the CLI's
// stderr.
type cliSink struct{ out *ui.Output }

func (s cliSink) OK(format string, args ...any)   { s.out.Success(format, args...) }
func (s cliSink) Warn(format string, args ...any) { s.out.Warn(format, args...) }
func (s cliSink) Info(format string, args ...any) { s.out.Info(format, args...) }
