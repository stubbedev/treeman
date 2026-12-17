package prepare

import "github.com/stubbedev/treeman/pkg/cli_out"

// JSON renders o in its documented wire shape.
func (o Outcome) JSON() cli_out.PrepareOutcome {
	skipped := ""
	if o.Skipped {
		skipped = o.SkipReason
	}
	return cli_out.PrepareOutcome{
		Engine:          o.Engine,
		SourceDB:        o.SourceDB,
		Template:        cli_out.String(o.TemplateName),
		Fingerprint:     cli_out.String(o.Fingerprint),
		CacheHit:        o.CacheHit,
		IncrementalBase: cli_out.String(o.IncrementalBase),
		Clones:          cli_out.Strings(o.Clones),
		Decision:        cli_out.String(o.Decision),
		Skipped:         cli_out.String(skipped),
		PrivateTemplate: cli_out.String(o.PrivateTemplate),
	}
}

// OutcomesJSON renders outcomes in their wire shape.
func OutcomesJSON(outcomes []Outcome) []cli_out.PrepareOutcome {
	out := make([]cli_out.PrepareOutcome, len(outcomes))
	for i, o := range outcomes {
		out[i] = o.JSON()
	}
	return out
}

// JSON renders s in its documented wire shape.
func (s BranchScopedSave) JSON() cli_out.BranchSave {
	return cli_out.BranchSave{
		Store:   s.Store,
		Engine:  s.Engine,
		Active:  s.Active,
		Branch:  cli_out.String(s.Branch),
		Durable: cli_out.String(s.Durable),
		Skipped: cli_out.String(s.Skipped),
	}
}

// SavesJSON renders saves in their wire shape.
func SavesJSON(saves []BranchScopedSave) []cli_out.BranchSave {
	out := make([]cli_out.BranchSave, len(saves))
	for i, s := range saves {
		out[i] = s.JSON()
	}
	return out
}
