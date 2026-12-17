package prepare

import "github.com/stubbedev/treeman/pkg/cliout"

// JSON renders o in its documented wire shape.
func (o Outcome) JSON() cliout.PrepareOutcome {
	skipped := ""
	if o.Skipped {
		skipped = o.SkipReason
	}
	return cliout.PrepareOutcome{
		Engine:          o.Engine,
		SourceDB:        o.SourceDB,
		Template:        cliout.String(o.TemplateName),
		Fingerprint:     cliout.String(o.Fingerprint),
		CacheHit:        o.CacheHit,
		IncrementalBase: cliout.String(o.IncrementalBase),
		Clones:          cliout.Strings(o.Clones),
		Decision:        cliout.String(o.Decision),
		Skipped:         cliout.String(skipped),
		EphemeralServer: cliout.String(o.EphemeralServer),
	}
}

// OutcomesJSON renders outcomes in their wire shape.
func OutcomesJSON(outcomes []Outcome) []cliout.PrepareOutcome {
	out := make([]cliout.PrepareOutcome, len(outcomes))
	for i, o := range outcomes {
		out[i] = o.JSON()
	}
	return out
}

// JSON renders s in its documented wire shape.
func (s BranchScopedSave) JSON() cliout.BranchSave {
	return cliout.BranchSave{
		Store:   s.Store,
		Engine:  s.Engine,
		Active:  s.Active,
		Branch:  cliout.String(s.Branch),
		Durable: cliout.String(s.Durable),
		Skipped: cliout.String(s.Skipped),
	}
}

// SavesJSON renders saves in their wire shape.
func SavesJSON(saves []BranchScopedSave) []cliout.BranchSave {
	out := make([]cliout.BranchSave, len(saves))
	for i, s := range saves {
		out[i] = s.JSON()
	}
	return out
}

// JSON renders d in its documented wire shape.
func (d BranchScopedDB) JSON() cliout.BranchScopedStore {
	return cliout.BranchScopedStore{
		Store:             d.Store,
		Engine:            d.Engine,
		Active:            d.Active,
		ActiveBranch:      cliout.String(d.ActiveBranch),
		ResumableBranches: cliout.Strings(d.ResumableBranches),
	}
}
