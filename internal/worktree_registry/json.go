package worktree_registry

import "github.com/stubbedev/treeman/pkg/cli_out"

// JSON renders r in its documented wire shape.
func (r RepairResult) JSON() cli_out.RegistryRepair {
	moved := make([]cli_out.WorktreeMove, len(r.Moved))
	for i, m := range r.Moved {
		moved[i] = cli_out.WorktreeMove{WorktreeID: m.WorktreeID, From: m.From, To: m.To, Slug: m.Slug}
	}
	return cli_out.RegistryRepair{
		Registered:   cli_out.Strings(r.Registered),
		Unregistered: cli_out.Strings(r.Unregistered),
		Moved:        moved,
		Errors:       cli_out.Strings(r.Errors),
	}
}
