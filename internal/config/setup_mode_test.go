package config

import (
	"strings"
	"testing"
)

func TestWorktreesSetupAcceptsBothModes(t *testing.T) {
	for _, mode := range []SetupMode{SetupOnUse, SetupOnCreate} {
		t.Run(string(mode), func(t *testing.T) {
			cfg, err := LoadLayered(writeTmp(t, "worktrees:\n  setup: "+string(mode)+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Worktrees.Setup != mode {
				t.Fatalf("worktrees.setup = %q, want %q", cfg.Worktrees.Setup, mode)
			}
		})
	}
}

func TestWorktreesSetupDefaultsToOnUse(t *testing.T) {
	cfg, err := LoadLayered(writeTmp(t, "worktrees:\n  root: .worktrees\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worktrees.Setup != SetupOnUse {
		t.Fatalf("worktrees.setup without the key = %q, want %q", cfg.Worktrees.Setup, SetupOnUse)
	}
}

func TestWorktreesSetupRejectsAnUnknownMode(t *testing.T) {
	_, err := LoadLayered(writeTmp(t, "worktrees:\n  setup: eager\n"))
	if err == nil || !strings.Contains(err.Error(), `"eager"`) {
		t.Fatalf("an unknown worktrees.setup must fail the load naming the value, got %v", err)
	}
}
