package hooks

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
)

func TestTriggersAreTheHooksConfigSections(t *testing.T) {
	typ := reflect.TypeFor[config.HooksConfig]()
	keys := make([]string, typ.NumField())
	for i := range typ.NumField() {
		keys[i], _, _ = strings.Cut(typ.Field(i).Tag.Get("yaml"), ",")
	}
	names := make([]string, 0, len(Triggers()))
	for _, tr := range Triggers() {
		names = append(names, tr.String())
	}
	if !slices.Equal(keys, names[1:]) {
		t.Fatalf("hooks: YAML keys %v, triggers %v", keys, names[1:])
	}
	setupField, ok := reflect.TypeFor[config.Config]().FieldByName("Setup")
	if !ok {
		t.Fatal("config.Config has no Setup field")
	}
	setupKey, _, _ := strings.Cut(setupField.Tag.Get("yaml"), ",")
	if names[0] != setupKey {
		t.Fatalf("first trigger %q must be the %q section", names[0], setupKey)
	}
}

func TestActionsSelectsTheTriggersSection(t *testing.T) {
	cfg := config.Config{
		Setup: map[string]config.SetupStep{
			"deps": {Action: config.Action{Run: []string{"setup"}}},
		},
		Hooks: config.HooksConfig{
			OnReady:    []config.Action{{Run: []string{"ready"}}},
			OnDelete:   []config.Action{{Run: []string{"delete"}}},
			OnDeleted:  []config.Action{{Run: []string{"deleted"}}},
			OnCheckout: []config.Action{{Run: []string{"checkout"}}},
			OnReset:    []config.Action{{Run: []string{"reset"}}},
			OnChange: []config.FilteredAction{
				{Match: []string{"migrations"}, Run: []string{"change"}},
			},
		},
	}
	for _, tr := range Triggers() {
		got := tr.Actions(&cfg)
		if len(got) != 1 || len(got[0].Run) != 1 || got[0].Run[0] != tr.String() {
			t.Errorf("%s.Actions = %+v", tr, got)
		}
	}
}

func TestSetupActionsAreSortedByStepName(t *testing.T) {
	cfg := config.Config{Setup: map[string]config.SetupStep{
		"node":     {Action: config.Action{Run: []string{"node"}}},
		"composer": {Action: config.Action{Run: []string{"composer"}}},
	}}
	if got := Setup.Actions(&cfg); len(got) != 2 || got[0].Run[0] != "composer" || got[1].Run[0] != "node" {
		t.Fatalf("Setup.Actions = %+v, want composer then node", got)
	}
	entries := Setup.Entries(&cfg)
	if len(entries) != 2 || entries[0].Name != "composer" || entries[1].Name != "node" {
		t.Fatalf("Setup.Entries = %+v, want step names sorted", entries)
	}
}

func TestParseTriggerRoundTripsEveryName(t *testing.T) {
	for _, tr := range Triggers() {
		got, err := ParseTrigger(tr.String())
		if err != nil || got != tr {
			t.Errorf("ParseTrigger(%q) = %v, %v", tr.String(), got, err)
		}
	}
}

func TestParseTriggerRejectsUnknownNameListingValidOnes(t *testing.T) {
	_, err := ParseTrigger("create-befor-engines")
	if err == nil {
		t.Fatal("unknown trigger accepted")
	}
	for _, tr := range Triggers() {
		if !strings.Contains(err.Error(), tr.String()) {
			t.Errorf("error %q does not list %s", err, tr)
		}
	}
}

func TestParseManualTriggerRejectsChange(t *testing.T) {
	_, err := ParseManualTrigger(Change.String())
	if err == nil {
		t.Fatal("change accepted as an on-demand trigger")
	}
	if !strings.Contains(err.Error(), JoinTriggers(ManualTriggers())) {
		t.Errorf("error %q does not list the on-demand triggers", err)
	}
	if got, err := ParseManualTrigger(Checkout.String()); err != nil || got != Checkout {
		t.Errorf("ParseManualTrigger(checkout) = %v, %v", got, err)
	}
}

func TestManualTriggersAreEveryTriggerButChange(t *testing.T) {
	want := []Trigger{Setup, Ready, Checkout, Delete, Deleted, Reset}
	if got := ManualTriggers(); !slices.Equal(got, want) {
		t.Fatalf("ManualTriggers() = %v, want %v", got, want)
	}
	for _, tr := range want {
		if got, err := ParseManualTrigger(tr.String()); err != nil || got != tr {
			t.Errorf("ParseManualTrigger(%q) = %v, %v", tr.String(), got, err)
		}
	}
}

func TestParseTriggerAcceptsReset(t *testing.T) {
	got, err := ParseTrigger("reset")
	if err != nil || got != Reset {
		t.Fatalf("ParseTrigger(reset) = %v, %v", got, err)
	}
}

func TestTriggerRoundTripsThroughJSONAsItsName(t *testing.T) {
	b, err := json.Marshal(map[string]Trigger{"phase": Deleted})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"phase":"deleted"}` {
		t.Errorf("got %s", b)
	}
	var back map[string]Trigger
	if err := json.Unmarshal(b, &back); err != nil || back["phase"] != Deleted {
		t.Errorf("decoded %v, %v", back, err)
	}
}

func TestTriggerJSONRejectsUnknownName(t *testing.T) {
	var tr Trigger
	if err := json.Unmarshal([]byte(`"teardown"`), &tr); err == nil {
		t.Fatalf("decoded unknown trigger as %s", tr)
	}
}

func TestLogPathsUseTriggerAndStepNames(t *testing.T) {
	if got := Ready.LogPath("/list", 2); got != "/list/ready-2.log" {
		t.Errorf("Ready.LogPath = %q", got)
	}
	if got := Setup.LogPathFor("/list", "composer"); got != "/list/setup-composer.log" {
		t.Errorf("Setup.LogPathFor = %q", got)
	}
}
