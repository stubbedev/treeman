package hooks

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/stubbedev/treeman/internal/config"
)

// Trigger is one event of the config: a section under `hooks:`, or
// `setup:` for its named steps. The trigger is the phase its runs,
// events and logs are recorded under.
type Trigger uint8

// The triggers, in the order their sections appear in config.Config.
const (
	Setup Trigger = iota
	Ready
	Checkout
	Delete
	Deleted
	Reset
	Change
)

// Entry is one action of a trigger run, with its name: the setup step
// name for Setup, otherwise the action's group index.
type Entry struct {
	Name   string
	Action config.Action
}

// Triggers returns every trigger in declaration order.
func Triggers() []Trigger {
	return []Trigger{
		Setup,
		Ready,
		Checkout,
		Delete,
		Deleted,
		Reset,
		Change,
	}
}

// ManualTriggers returns the triggers an operator can run on demand.
// Change is not one of them: its actions run per watched-path event.
func ManualTriggers() []Trigger {
	return slices.DeleteFunc(Triggers(), func(t Trigger) bool { return t == Change })
}

// String is the trigger's YAML/event name and its recorded phase.
func (t Trigger) String() string {
	switch t {
	case Setup:
		return "setup"
	case Ready:
		return "ready"
	case Checkout:
		return "checkout"
	case Delete:
		return "delete"
	case Deleted:
		return "deleted"
	case Reset:
		return "reset"
	case Change:
		return "change"
	default:
		return fmt.Sprintf("Trigger(%d)", uint8(t))
	}
}

// MarshalText encodes the trigger as its name.
func (t Trigger) MarshalText() ([]byte, error) {
	return []byte(t.String()), nil
}

// UnmarshalText decodes a trigger name, rejecting anything that is not one.
func (t *Trigger) UnmarshalText(text []byte) error {
	parsed, err := ParseTrigger(string(text))
	if err != nil {
		return err
	}
	*t = parsed
	return nil
}

// Entries returns the trigger's actions with their names. Setup's
// entries are its steps sorted by name; for Change that is every
// change action regardless of its `match:` labels.
func (t Trigger) Entries(cfg *config.Config) []Entry {
	switch t {
	case Setup:
		names := slices.Sorted(maps.Keys(cfg.Setup))
		out := make([]Entry, len(names))
		for i, name := range names {
			out[i] = Entry{Name: name, Action: cfg.Setup[name].Action}
		}
		return out
	case Ready:
		return namedEntries(cfg.Hooks.OnReady)
	case Checkout:
		return namedEntries(cfg.Hooks.OnCheckout)
	case Delete:
		return namedEntries(cfg.Hooks.OnDelete)
	case Deleted:
		return namedEntries(cfg.Hooks.OnDeleted)
	case Reset:
		return namedEntries(cfg.Hooks.OnReset)
	case Change:
		out := make([]Entry, len(cfg.Hooks.OnChange))
		for i, fa := range cfg.Hooks.OnChange {
			out[i] = Entry{Name: strconv.Itoa(i), Action: fa.Action}
		}
		return out
	default:
		panic(fmt.Sprintf("hooks: entries of unknown %s", t))
	}
}

func namedEntries(actions []config.Action) []Entry {
	out := make([]Entry, len(actions))
	for i, a := range actions {
		out[i] = Entry{Name: strconv.Itoa(i), Action: a}
	}
	return out
}

// Actions returns the actions configured for the trigger. For Setup
// that is the steps sorted by name; for Change it is every change
// action regardless of its `match:` labels.
func (t Trigger) Actions(cfg *config.Config) []config.Action {
	entries := t.Entries(cfg)
	out := make([]config.Action, len(entries))
	for i, e := range entries {
		out[i] = e.Action
	}
	return out
}

// LogPath is where group i of a run of t logs inside logDir.
func (t Trigger) LogPath(logDir string, i int) string {
	return t.LogPathFor(logDir, strconv.Itoa(i))
}

// LogPathFor is where the named group of a run of t logs inside logDir.
func (t Trigger) LogPathFor(logDir, name string) string {
	return filepath.Join(logDir, fmt.Sprintf("%s-%s.log", t, name))
}

// ParseTrigger resolves a trigger name, rejecting anything that is not one.
func ParseTrigger(name string) (Trigger, error) {
	return parseAmong(name, Triggers())
}

// ParseManualTrigger resolves the name of a trigger that can run on
// demand, rejecting any other name.
func ParseManualTrigger(name string) (Trigger, error) {
	return parseAmong(name, ManualTriggers())
}

// JoinTriggers renders ts as `a|b|c`.
func JoinTriggers(ts []Trigger) string {
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = t.String()
	}
	return strings.Join(names, "|")
}

func parseAmong(name string, valid []Trigger) (Trigger, error) {
	for _, t := range valid {
		if t.String() == name {
			return t, nil
		}
	}
	return 0, fmt.Errorf("unknown hook trigger %q (want %s)", name, JoinTriggers(valid))
}
