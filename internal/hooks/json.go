package hooks

import "github.com/stubbedev/treeman/pkg/cliout"

// JSON renders the outcome of a run of trigger in its documented wire
// shape.
func (o RunOutcome) JSON(trigger Trigger) cliout.HookTriggerRun {
	groups := make([]cliout.HookGroup, len(o.Groups))
	for i, g := range o.Groups {
		groups[i] = cliout.HookGroup{
			Command:    g.Command,
			ExitCode:   g.ExitCode,
			Cancelled:  g.Cancelled,
			StdoutTail: cliout.String(g.StdoutTail),
			StderrTail: cliout.String(g.StderrTail),
		}
	}
	return cliout.HookTriggerRun{Phase: trigger.String(), Groups: groups}
}
