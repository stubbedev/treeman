package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/doctor"
	"github.com/stubbedev/treeman/internal/sun_path"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func TestDaemonProbesReportNonDialFailuresInsteadOfNotRunning(t *testing.T) {
	t.Setenv(rpc.SocketEnv, "/tmp/"+strings.Repeat("s", sun_path.Max))
	ctx := context.Background()

	if _, out, err := daemonStatusTool(ctx, nil, daemonStatusIn{}); err == nil || !strings.Contains(err.Error(), "sun_path") {
		t.Errorf("daemon_status = %+v, %v; want the sun_path error, not not-running", out, err)
	}
	if got := collectDaemonState(ctx); got.Status != "error" || !strings.Contains(got.Error, "sun_path") {
		t.Errorf("daemon state = %+v; want status error carrying the sun_path error", got)
	}
	if _, out, err := doctorTool(ctx, nil, doctorIn{}); err != nil || out.Results[0].Name != "daemon" ||
		out.Results[0].Status != doctor.StatusFail || !strings.Contains(out.Results[0].Detail, "sun_path") {
		t.Errorf("doctor = %+v, %v; want the daemon check first, failing with the sun_path error", out, err)
	}
	resp := submitMCPPlan(ctx, rpc.Plan(true, rpc.One(rpc.Task{Type: rpc.TaskWorktreeRegister, RepoPath: t.TempDir()})))
	if resp.Kind != rpc.KindError || !strings.Contains(resp.Message, "sun_path") {
		t.Errorf("plan submission = %+v; want a KindError with the sun_path error, not an in-process run", resp)
	}
}
