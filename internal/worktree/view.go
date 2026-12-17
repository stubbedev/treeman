package worktree

import (
	"context"
	"fmt"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
	"github.com/stubbedev/treeman/pkg/cli_out"
)

// StoreDetail is the extra presentation state of one store of a View:
// its worker copy count, the branch occupying a branch_scoped
// namespace, and the allocated port of a private server.
type StoreDetail struct {
	Workers        uint32
	ActiveBranch   string
	PrivatePort    uint16
	PrivatePortSet bool
}

// View is one worktree as the CLI and MCP show it: the identity object
// every command returns plus the presentation details its text
// renderer needs and the hook environment `worktree env` prints.
type View struct {
	Worktree     cli_out.Worktree
	StateLabel   string
	CreatedAtMs  int64
	SetupAtMs    int64
	MainEnabled  bool
	StoreDetails map[string]StoreDetail
	HookWorktree hooks.Worktree
	ServicesNote string
}

// ViewOf returns the view of the worktree id.
func ViewOf(ctx context.Context, st *store.Store, id int64) (View, error) {
	views, err := ViewsOf(ctx, st, []int64{id})
	if err != nil {
		return View{}, err
	}
	return views[0], nil
}

// ViewsOf returns the view of every listed worktree id in the order
// given. Records, states, ports and active-branch markers are read in
// batches; each worktree's config renders its stores.
func ViewsOf(ctx context.Context, st *store.Store, ids []int64) ([]View, error) {
	if len(ids) == 0 {
		return []View{}, nil
	}
	records, err := st.WorktreeRecords(ctx, ids)
	if err != nil {
		return nil, withWorktreeIDs(ids, err)
	}
	states, err := st.LatestWorktreeStates(ctx, ids)
	if err != nil {
		return nil, withWorktreeIDs(ids, fmt.Errorf("read the setup state of worktrees %v: %w", ids, err))
	}
	ports, err := st.WorktreePortsOf(ctx, ids)
	if err != nil {
		return nil, withWorktreeIDs(ids, err)
	}
	branches, err := st.ActiveBranchesOf(ctx, ids)
	if err != nil {
		return nil, withWorktreeIDs(ids, fmt.Errorf("read the branch_scoped databases of worktrees %v: %w", ids, err))
	}
	out := make([]View, len(ids))
	for i, id := range ids {
		r, ok := records[id]
		if !ok {
			return nil, fmt.Errorf("worktree #%d is not in the registry", id)
		}
		view, err := buildView(ctx, st, r, states[id], ports[id], branches[id])
		if err != nil {
			return nil, fmt.Errorf("worktree #%d: %w", id, err)
		}
		out[i] = view
	}
	return out, nil
}

func withWorktreeIDs(ids []int64, err error) error {
	if len(ids) == 1 {
		return fmt.Errorf("worktree #%d: %w", ids[0], err)
	}
	return fmt.Errorf("worktrees %v: %w", ids, err)
}

func buildView(
	ctx context.Context,
	st *store.Store,
	rec store.WorktreeRecord,
	last store.Event,
	ports map[string]uint16,
	branches []store.ActiveBranchRow,
) (View, error) {
	cfg, err := resolve.LoadResolvedForWorktree(rec.RepoPath, rec.Path)
	if err != nil {
		return View{}, fmt.Errorf("read the config of %s: %w", rec.Path, err)
	}
	mainEnabled := rec.IsMain && cfg.MainWorktree.Enabled
	if rec.IsMain {
		cfg = cfg.ForMain()
	}
	tplCtx := template.FromSlug(slug.Slug{Value: rec.Slug}, cfg.RedisDBRange()).WithPorts(ports)
	tplCtx, err = prepare.WithStores(ctx, &cfg, tplCtx, rec.Path, st, rec.ID)
	if err != nil {
		return View{}, fmt.Errorf("render the stores of %s: %w", rec.Path, err)
	}
	active := make(map[string]string, len(branches))
	for _, b := range branches {
		active[b.DBKey] = b.Branch
	}
	stores := make([]cli_out.Store, 0, len(cfg.Stores))
	details := make(map[string]StoreDetail, len(cfg.Stores))
	for _, id := range cfg.StoreIDs() {
		d := cfg.Stores[id]
		ref, ok := tplCtx.Stores[id]
		if !ok {
			return View{}, fmt.Errorf("store %s was not rendered for %s", id, rec.Path)
		}
		s := cli_out.Store{
			ID:     id,
			Engine: d.Engine,
			Name:   ref.Name,
			Scope:  d.Per.String(),
			Server: d.Server.String(),
		}
		if ref.Server != nil {
			s.Host = cli_out.String(ref.Server.Host)
			s.Port = cli_out.Int64(int64(ref.Server.Port))
		}
		stores = append(stores, s)
		detail := StoreDetail{
			Workers:      prepare.WorkerCount(d.Workers, rec.RepoPath),
			ActiveBranch: active[ref.Name],
		}
		if d.Server == config.ServerPrivate && d.Port != "" {
			if port, ok := ports[d.Port]; ok {
				detail.PrivatePort, detail.PrivatePortSet = port, true
			}
		}
		details[id] = detail
	}
	state, _ := store.DeriveWorktreeState(last)
	return View{
		Worktree: cli_out.Worktree{
			ID:          rec.ID,
			Slug:        rec.Slug,
			Branch:      cli_out.String(rec.Branch),
			Path:        rec.Path,
			Repo:        rec.RepoPath,
			IsMain:      rec.IsMain,
			State:       state,
			StateDetail: cli_out.String(StateDetail(last)),
			CreatedAt:   cli_out.UnixMilli(rec.CreatedAtMs),
			SetupAt:     cli_out.UnixMilli(rec.SetupAtMs),
			VisitedAt:   cli_out.UnixMilli(rec.VisitedAtMs),
			Ports:       ports,
			Stores:      stores,
		},
		StateLabel:   StateLabel(last),
		CreatedAtMs:  rec.CreatedAtMs,
		SetupAtMs:    rec.SetupAtMs,
		MainEnabled:  mainEnabled,
		StoreDetails: details,
		HookWorktree: hooks.Worktree{
			RepoRoot: rec.RepoPath,
			Path:     rec.Path,
			IsMain:   rec.IsMain,
			Context:  tplCtx,
		},
	}, nil
}
