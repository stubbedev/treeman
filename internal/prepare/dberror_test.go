package prepare

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stubbedev/treeman/internal/migrations/runner"
)

// TestRecoverStores: per-store failures stay attributable through
// %w wrapping, so finalize recovery can drop only the
// stores that failed (#119).
func TestRecoverStores(t *testing.T) {
	cause := errors.New("migrate failed")
	joined := &RunError{Failed: []*DBError{
		{Store: "app", Engine: "mysql", Err: cause},
		{Store: "cache", Engine: "redis", Err: errors.New("dial")},
	}}
	if !errors.Is(fmt.Errorf("prepare: %w", joined), cause) {
		t.Fatal("RunError must unwrap to each database's cause")
	}
	if got := RecoverStores(fmt.Errorf("prepare: %w", joined)); !slices.Equal(got, []string{"app", "cache"}) {
		t.Fatalf("RecoverStores = %v, want [app cache]", got)
	}
	if got := RecoverStores(errors.New("create-after-engines hook failed")); got != nil {
		t.Fatalf("unattributed error: got %v, want nil", got)
	}
	if got := RecoverStores(nil); got != nil {
		t.Fatalf("nil error: got %v, want nil", got)
	}
}

// TestRecoverStoresSkipsMissingCommand: a store whose step command
// did not resolve was never touched, so recovery leaves it alone (#183).
func TestRecoverStoresSkipsMissingCommand(t *testing.T) {
	missing := &runner.StepError{Label: "migrate", Target: "db", Outcome: runner.Outcome{ExitCode: 127}}
	err := fmt.Errorf("prepare: %w", &RunError{Failed: []*DBError{
		{Store: "app", Engine: "mysql", Err: fmt.Errorf("wrapped: %w", missing)},
		{Store: "events", Engine: "postgres", Err: errors.New("migrate failed")},
	}})
	if got := RecoverStores(err); !slices.Equal(got, []string{"events"}) {
		t.Fatalf("RecoverStores = %v, want [events]", got)
	}
	onlyMissing := &RunError{Failed: []*DBError{{Store: "app", Engine: "mysql", Err: missing}}}
	if got := RecoverStores(onlyMissing); got == nil || len(got) != 0 {
		t.Fatalf("RecoverStores = %#v, want an empty non-nil slice so nothing is recovered", got)
	}
}
