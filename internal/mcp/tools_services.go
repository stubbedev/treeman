package mcp

import (
	"context"
	"errors"
	"fmt"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func registerServiceReadTools(srv *mcpsdk.Server) {
	addTool(srv, &mcpsdk.Tool{
		Name:        "service_list",
		Description: "List a worktree's supervised dev services with state, public port, PID, open connections, start time and log path. Omit worktree to list every worktree; pass worktree (slug, branch, or path) to scope one. Relays to treemand's service_list RPC.",
		Annotations: readOnlyAnno("List services", true),
	}, serviceListTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "service_logs",
		Description: "Read the last N lines of one supervised service's log file. Pass worktree (slug, branch, or path; defaults to cwd) and service (service id). Relays to treemand's service_list RPC to locate the log, then reads the file directly.",
		Annotations: readOnlyAnno("Read service log", true),
	}, serviceLogsTool)
}

func registerServiceWriteTools(srv *mcpsdk.Server) {
	addTool(srv, &mcpsdk.Tool{
		Name:        "service_up",
		Description: "Start one or more of a worktree's services now, without waiting for a connection. Pass names to target specific services; omit names for every service. In a dormant worktree, setup runs first. Relays to treemand's service_up RPC.",
		Annotations: writeAnno("Start services", false, true, true),
	}, serviceUpTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "service_down",
		Description: "Stop one or more of a worktree's services; the next connection starts them again. Pass names to target specific services; omit names for every service. Relays to treemand's service_down RPC.",
		Annotations: writeAnno("Stop services", true, true, true),
	}, serviceDownTool)

	addTool(srv, &mcpsdk.Tool{
		Name:        "service_restart",
		Description: "Stop and start one or more of a worktree's services. Pass names to target specific services; omit names for every service. Relays to treemand's service_restart RPC.",
		Annotations: writeAnno("Restart services", true, true, true),
	}, serviceRestartTool)
}

type serviceListIn struct {
	Worktree string `json:"worktree,omitempty" jsonschema:"slug, branch, or path of one worktree; omit for every worktree"`
	Repo     string `json:"repo,omitempty"     jsonschema:"repo root to narrow the list; omit for every repo"`
}

type serviceListOut struct {
	Services []cli_out.ServiceStatus `json:"services"`
}

func serviceListTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in serviceListIn) (*mcpsdk.CallToolResult, serviceListOut, error) {
	args := &rpc.ServiceListArgs{}
	if in.Repo != "" {
		repoRoot, err := resolveRepo(ctx, in.Repo)
		if err != nil {
			return nil, serviceListOut{}, err
		}
		args.RepoPath = repoRoot
	}
	if in.Worktree != "" {
		st, err := openStore(ctx)
		if err != nil {
			return nil, serviceListOut{}, err
		}
		defer func() { _ = st.Close() }()
		row, err := resolveWorktreeRow(ctx, st, in.Repo, in.Worktree)
		if err != nil {
			return nil, serviceListOut{}, err
		}
		args.WorktreePath = row.Path
	}
	resp, err := rpc.Call(ctx, rpc.Request{Method: rpc.MethodServiceList, ServiceList: args})
	if err != nil {
		return nil, serviceListOut{}, fmt.Errorf("list services: %w", err)
	}
	if err := resp.Failure(); err != nil {
		return nil, serviceListOut{}, fmt.Errorf("list services: %w", err)
	}
	if resp.Kind != rpc.KindServices {
		return nil, serviceListOut{}, fmt.Errorf("list services: unexpected response %q", resp.Kind)
	}
	return nil, serviceListOut{Services: rpc.ServiceStatusesJSON(resp.Services)}, nil
}

type serviceActionIn struct {
	Worktree string   `json:"worktree,omitempty" jsonschema:"slug, branch, or path; defaults to cwd's worktree"`
	Repo     string   `json:"repo,omitempty"`
	Names    []string `json:"names,omitempty"    jsonschema:"service names to target; omit for every service"`
}

type serviceActionOut struct {
	Services []cli_out.ServiceStatus `json:"services"`
}

func serviceUpTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in serviceActionIn) (*mcpsdk.CallToolResult, serviceActionOut, error) {
	return serviceAction(ctx, rpc.MethodServiceUp, "start services", in)
}

func serviceDownTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in serviceActionIn) (*mcpsdk.CallToolResult, serviceActionOut, error) {
	return serviceAction(ctx, rpc.MethodServiceDown, "stop services", in)
}

func serviceRestartTool(
	ctx context.Context,
	_ *mcpsdk.CallToolRequest,
	in serviceActionIn,
) (*mcpsdk.CallToolResult, serviceActionOut, error) {
	return serviceAction(ctx, rpc.MethodServiceRestart, "restart services", in)
}

func serviceAction(ctx context.Context, method, label string, in serviceActionIn) (*mcpsdk.CallToolResult, serviceActionOut, error) {
	st, err := openStore(ctx)
	if err != nil {
		return nil, serviceActionOut{}, err
	}
	defer func() { _ = st.Close() }()
	row, err := resolveWorktreeRow(ctx, st, in.Repo, in.Worktree)
	if err != nil {
		return nil, serviceActionOut{}, err
	}
	args := &rpc.ServiceArgs{WorktreePath: row.Path, Names: in.Names}
	req := rpc.Request{Method: method}
	switch method {
	case rpc.MethodServiceUp:
		req.ServiceUp = args
	case rpc.MethodServiceDown:
		req.ServiceDown = args
	case rpc.MethodServiceRestart:
		req.ServiceRestart = args
	default:
		return nil, serviceActionOut{}, fmt.Errorf("unsupported service action %q", method)
	}
	resp, err := rpc.Call(ctx, req)
	if err != nil {
		return nil, serviceActionOut{}, fmt.Errorf("%s: %w", label, err)
	}
	if err := resp.Failure(); err != nil {
		return nil, serviceActionOut{}, fmt.Errorf("%s: %w", label, err)
	}
	if resp.Kind != rpc.KindServices {
		return nil, serviceActionOut{}, fmt.Errorf("%s: unexpected response %q", label, resp.Kind)
	}
	return nil, serviceActionOut{Services: rpc.ServiceStatusesJSON(resp.Services)}, nil
}

type serviceLogsIn struct {
	Worktree string `json:"worktree,omitempty" jsonschema:"slug, branch, or path; defaults to cwd's worktree"`
	Repo     string `json:"repo,omitempty"`
	Service  string `json:"service"            jsonschema:"service id from the config"`
	Lines    int    `json:"lines,omitempty"    jsonschema:"number of trailing lines to return (default 100, max 5000)"`
}

type serviceLogsOut struct {
	Worktree string   `json:"worktree"`
	Service  string   `json:"service"`
	LogPath  string   `json:"log_path"`
	Lines    []string `json:"lines"`
}

func serviceLogsTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in serviceLogsIn) (*mcpsdk.CallToolResult, serviceLogsOut, error) {
	if in.Service == "" {
		return nil, serviceLogsOut{}, errors.New("service is required")
	}
	st, err := openStore(ctx)
	if err != nil {
		return nil, serviceLogsOut{}, err
	}
	defer func() { _ = st.Close() }()
	row, err := resolveWorktreeRow(ctx, st, in.Repo, in.Worktree)
	if err != nil {
		return nil, serviceLogsOut{}, err
	}
	resp, err := rpc.Call(ctx, rpc.Request{
		Method:      rpc.MethodServiceList,
		ServiceList: &rpc.ServiceListArgs{WorktreePath: row.Path},
	})
	if err != nil {
		return nil, serviceLogsOut{}, fmt.Errorf("locate the log of service %s: %w", in.Service, err)
	}
	if err := resp.Failure(); err != nil {
		return nil, serviceLogsOut{}, fmt.Errorf("locate the log of service %s: %w", in.Service, err)
	}
	if resp.Kind != rpc.KindServices {
		return nil, serviceLogsOut{}, fmt.Errorf("locate the log of service %s: unexpected response %q", in.Service, resp.Kind)
	}
	var found *rpc.ServiceStatus
	for i := range resp.Services {
		if resp.Services[i].Name == in.Service {
			found = &resp.Services[i]
			break
		}
	}
	if found == nil {
		return nil, serviceLogsOut{}, fmt.Errorf("service %q not found in %s", in.Service, row.Path)
	}
	if found.LogPath == "" {
		return nil, serviceLogsOut{}, fmt.Errorf("service %q in %s has no log path", in.Service, row.Path)
	}
	lines := in.Lines
	if lines <= 0 {
		lines = 100
	}
	if lines > 5000 {
		lines = 5000
	}
	tail, err := services.TailLines(found.LogPath, lines)
	if err != nil {
		return nil, serviceLogsOut{}, fmt.Errorf("read the log of service %s: %w", in.Service, err)
	}
	return nil, serviceLogsOut{Worktree: row.Path, Service: in.Service, LogPath: found.LogPath, Lines: tail}, nil
}
