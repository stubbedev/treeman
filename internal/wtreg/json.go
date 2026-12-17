package wtreg

import "github.com/stubbedev/treeman/pkg/cliout"

// JSON renders r in its documented wire shape.
func (r RepairResult) JSON() cliout.RegistryRepair {
	moved := make([]cliout.WorktreeMove, len(r.Moved))
	for i, m := range r.Moved {
		moved[i] = cliout.WorktreeMove{WorktreeID: m.WorktreeID, From: m.From, To: m.To, Slug: m.Slug}
	}
	return cliout.RegistryRepair{
		Registered:   cliout.Strings(r.Registered),
		Unregistered: cliout.Strings(r.Unregistered),
		Moved:        moved,
		Errors:       cliout.Strings(r.Errors),
	}
}
