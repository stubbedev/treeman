package hooks

import "github.com/stubbedev/treeman/pkg/cli_out"

// JSON renders the outcome of a run of trigger in its documented wire
// shape.
func (o RunOutcome) JSON(trigger Trigger) cli_out.HookTriggerRun {
	groups := make([]cli_out.HookGroup, len(o.Groups))
	for i, g := range o.Groups {
		groups[i] = cli_out.HookGroup{
			Command:    g.Command,
			ExitCode:   g.ExitCode,
			Cancelled:  g.Cancelled,
			StdoutTail: cli_out.String(g.StdoutTail),
			StderrTail: cli_out.String(g.StderrTail),
		}
	}
	return cli_out.HookTriggerRun{Phase: trigger.String(), Groups: groups}
}
