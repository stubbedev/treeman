package rpc

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stubbedev/treeman/internal/clierr"
	"github.com/stubbedev/treeman/pkg/cliout"
)

func TestResponseFailure(t *testing.T) {
	tests := []struct {
		name string
		resp Response
		want string
	}{
		{"queued plan", Response{Kind: KindPlanQueued}, ""},
		{"all tasks succeeded", Response{Kind: KindPlanResult, TaskResults: []TaskResult{{Type: "a", OK: true}}}, ""},
		{"daemon error", Response{Kind: KindError, Message: "boom"}, "boom"},
		{
			"in-process run with a failed task",
			Response{Kind: KindPlanResult, TaskResults: []TaskResult{
				{Type: "a", OK: true},
				{Type: TaskWorktreeFinalize, Message: "hook exited 1"},
				{Type: "c", Message: "later"},
			}},
			"hook exited 1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.resp.Failure()
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tt.want {
				t.Errorf("Failure() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFailureKeepsTheDaemonsErrorCode(t *testing.T) {
	notFound := clierr.Classify(clierr.KindNotFound, errors.New("repo not enrolled: /r"))
	tests := []struct {
		name string
		resp Response
	}{
		{"error envelope", ErrorResponse(fmt.Errorf("repo_remove: %w", notFound))},
		{"failed task", Response{Kind: KindPlanResult, TaskResults: []TaskResult{
			{Type: "a", Message: notFound.Error(), Code: clierr.Code(notFound)},
		}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := fmt.Errorf("registry remove: %w", tt.resp.Failure())
			if got := clierr.ExitCode(err); got != clierr.KindNotFound.ExitCode() {
				t.Errorf("exit code = %d, want %d", got, clierr.KindNotFound.ExitCode())
			}
		})
	}
}

func TestDaemonUnreachableIsDaemonUnavailable(t *testing.T) {
	err := fmt.Errorf("dial /run/treeman.sock: %w: %w", ErrDaemonUnreachable, errors.New("connection refused"))
	if !errors.Is(err, ErrDaemonUnreachable) {
		t.Fatal("the dial error must still match ErrDaemonUnreachable")
	}
	if got := clierr.Code(err); got != cliout.CodeDaemonUnavailable {
		t.Errorf("code = %q, want %q", got, cliout.CodeDaemonUnavailable)
	}
}
