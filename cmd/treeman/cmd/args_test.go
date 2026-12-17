package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
)

func runSpecCommand(t *testing.T, spec argsSpec, args ...string) (string, error) {
	t.Helper()
	var got string
	cmd := withArgs(&cli.Command{
		Name: "x",
		Action: func(_ context.Context, c *cli.Command) error {
			got = spec.first(c)
			return nil
		},
	}, spec)
	cmd.Writer = &strings.Builder{}
	cmd.ErrWriter = &strings.Builder{}
	err := cmd.Run(t.Context(), append([]string{"x"}, args...))
	return got, err
}

func TestArgsSpecSetsArgsUsageAndValidatesCount(t *testing.T) {
	cases := []struct {
		name     string
		spec     argsSpec
		args     []string
		wantErr  string
		wantArg  string
		usageErr bool
	}{
		{name: "required argument accepted", spec: wtCreateSpec, args: []string{"feature/x"}, wantArg: "feature/x"},
		{name: "required argument missing", spec: wtCreateSpec, usageErr: true, wantErr: "<branch> is required"},
		{
			name:     "single argument rejects extra",
			spec:     worktreeArgSpec,
			args:     []string{"a", "b"},
			usageErr: true,
			wantErr:  `unexpected argument "b": x takes one [worktree]`,
		},
		{name: "two required arguments missing", spec: configSetSpec, usageErr: true, wantErr: "<path> <value> are required"},
		{
			name:     "two required arguments reject extra",
			spec:     configSetSpec,
			args:     []string{"a", "b", "c"},
			usageErr: true,
			wantErr:  "takes at most 2 arguments (<path> <value>)",
		},
		{
			name:     "required prefix in mixed usage",
			spec:     argsSpec{usage: "<phase> [worktree]", min: 1, max: 2},
			usageErr: true,
			wantErr:  "<phase> is required",
		},
		{name: "variadic field name is trimmed", spec: worktreeGetSpec, usageErr: true, wantErr: "<field> is required"},
		{name: "variadic accepts many", spec: worktreeGetSpec, args: []string{"path", "state", "main"}, wantArg: "path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runSpecCommand(t, tc.spec, tc.args...)
			if tc.usageErr {
				if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
					t.Fatalf("err = %v (exit %d), want a usage error", err, cli_err.ExitCode(err))
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantArg {
				t.Errorf("first arg = %q, want %q", got, tc.wantArg)
			}
		})
	}
}

func TestArgsSpecRecordsDeclarationAndRendersUsage(t *testing.T) {
	cmd := withArgs(&cli.Command{Name: "x", Action: func(context.Context, *cli.Command) error { return nil }}, wtCreateSpec)
	if !HasArgsSpec(cmd) {
		t.Fatal("HasArgsSpec is false for a command declared with withArgs")
	}
	if cmd.ArgsUsage != "<branch>" {
		t.Errorf("ArgsUsage = %q, want %q", cmd.ArgsUsage, "<branch>")
	}
	if HasArgsSpec(&cli.Command{Name: "y"}) {
		t.Error("HasArgsSpec is true for a command without withArgs")
	}
}

func TestArgsSpecReadsPositionalArguments(t *testing.T) {
	spec := argsSpec{usage: "<a> [b] [c...]", min: 1, max: -1}
	var gotFirst, gotSecond string
	var gotAll []string
	cmd := withArgs(&cli.Command{
		Name: "x",
		Action: func(_ context.Context, c *cli.Command) error {
			gotFirst = spec.first(c)
			gotSecond = spec.at(c, 1)
			gotAll = spec.all(c)
			return nil
		},
	}, spec)
	cmd.Writer = &strings.Builder{}
	cmd.ErrWriter = &strings.Builder{}
	if err := cmd.Run(t.Context(), []string{"x", "one", "two", "three"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if gotFirst != "one" || gotSecond != "two" || strings.Join(gotAll, ",") != "one,two,three" {
		t.Errorf("first=%q at(1)=%q all=%v", gotFirst, gotSecond, gotAll)
	}
}
