package daemon

import (
	"strings"
	"testing"

	"github.com/stubbedev/treeman/pkg/rpc"
)

func TestMainPurgeDBsReportsBranchListingFailure(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	st := newTestState(t)
	notARepo := t.TempDir()

	payload, err := runTaskMainPurgeDBs(t.Context(), st, rpc.Task{Type: rpc.TaskMainPurgeDBs, RepoPath: notARepo})
	if err == nil {
		t.Fatalf("main purge outside a git repo succeeded with %s, want the git error", payload)
	}
	if !strings.Contains(err.Error(), "list the local branches of "+notARepo) {
		t.Errorf("error %q does not report the failed branch listing of %s", err, notARepo)
	}
}
