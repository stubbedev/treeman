package treeman_app

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/version"
)

func TestCommandTree(t *testing.T) {
	root := New()
	if root.Name != "treeman" || root.Version == "" {
		t.Fatalf("root = %q version=%q", root.Name, root.Version)
	}
	if root.Usage != version.Tagline {
		t.Errorf("root usage = %q, want the tagline %q", root.Usage, version.Tagline)
	}
	commands := map[string]*cli.Command{}
	for _, c := range root.Commands {
		if c.Name == "" {
			t.Error("command with empty name")
		}
		for _, n := range c.Names() {
			if prev, dup := commands[n]; dup {
				t.Errorf("name/alias %q claimed by both %q and %q", n, prev.Name, c.Name)
			}
			commands[n] = c
		}
	}
	checkTopLevel(t, commands)
	checkCategories(t, commands)
	checkSubcommands(t, commands)
}

func checkTopLevel(t *testing.T, commands map[string]*cli.Command) {
	t.Helper()
	for _, gone := range []string{"prepare", "sync", "branches", "repos", "schema", "frameworks", "slug"} {
		if _, ok := commands[gone]; ok {
			t.Errorf("removed top-level command %q is still registered", gone)
		}
	}
}

func checkCategories(t *testing.T, commands map[string]*cli.Command) {
	t.Helper()
	want := map[string]string{
		"go":         CategoryWorktrees,
		"worktree":   CategoryWorktrees,
		"hook":       CategoryWorktrees,
		"db":         CategoryData,
		"snapshots":  CategoryData,
		"logs":       CategoryInspect,
		"status":     CategoryInspect,
		"doctor":     CategoryInspect,
		"init":       CategorySetup,
		"config":     CategorySetup,
		"daemon":     CategorySetup,
		"registry":   CategorySetup,
		"main":       CategorySetup,
		"shell-init": CategorySetup,
		"tui":        CategoryInteractive,
		"git":        CategoryInteractive,
		"mcp":        CategoryIntegrations,
		"notify":     CategoryIntegrations,
	}
	for name, category := range want {
		c, ok := commands[name]
		if !ok {
			t.Errorf("top-level command %q missing", name)
			continue
		}
		if c.Category != category {
			t.Errorf("%s category = %q, want %q", name, c.Category, category)
		}
	}
}

func checkSubcommands(t *testing.T, commands map[string]*cli.Command) {
	t.Helper()
	want := map[string][]string{
		"worktree":  {"create", "delete", "list", "show", "get", "env", "wait", "setup", "sync", "gc", "branches"},
		"db":        {"prepare", "reset", "save", "status"},
		"snapshots": {"list", "prune", "purge"},
		"logs":      {"tail", "grep", "hooks", "purge"},
		"config":    {"show", "validate", "set", "unset", "history", "restore", "schema"},
		"daemon":    {"start", "stop", "reload", "status", "install", "uninstall"},
		"registry":  {"list", "repair", "remove", "register", "unregister"},
		"main":      {"enable", "disable"},
	}
	for parent, wants := range want {
		cmd := commands[parent]
		if cmd == nil {
			t.Fatalf("parent %q missing", parent)
		}
		subs := map[string]bool{}
		for _, s := range cmd.Commands {
			subs[s.Name] = true
		}
		for _, w := range wants {
			if !subs[w] {
				t.Errorf("%s subcommand %q missing", parent, w)
			}
		}
	}
	for _, gone := range []string{"finalize", "logs", "prune", "register", "unregister"} {
		if commands["worktree"] != nil && hasSub(commands["worktree"], gone) {
			t.Errorf("worktree subcommand %q is still registered", gone)
		}
	}
	if hasSub(commands["main"], "status") {
		t.Error("main subcommand \"status\" is still registered")
	}
	if hasSub(commands["daemon"], "state") {
		t.Error("daemon subcommand \"state\" is still registered")
	}
}

func hasSub(c *cli.Command, name string) bool {
	if c == nil {
		return false
	}
	for _, s := range c.Commands {
		if s.Name == name {
			return true
		}
	}
	return false
}

func TestHelpGroupsInDeclaredOrder(t *testing.T) {
	var out bytes.Buffer
	root := New()
	root.Writer = &out
	root.ErrWriter = &out
	if err := root.Run(context.Background(), []string{"treeman", "--help"}); err != nil {
		t.Fatalf("--help: %v", err)
	}
	help := out.String()
	order := []string{
		CategoryWorktrees + ":",
		CategoryData + ":",
		CategoryInspect + ":",
		CategorySetup + ":",
		CategoryInteractive + ":",
		CategoryIntegrations + ":",
	}
	last := -1
	for _, heading := range order {
		idx := strings.Index(help, heading)
		if idx < 0 {
			t.Fatalf("help missing category %q:\n%s", heading, help)
		}
		if idx <= last {
			t.Errorf("category %q is out of declared order:\n%s", heading, help)
		}
		last = idx
	}
	for _, want := range []string{"go", "worktree", "hook", "db", "snapshots", "logs", "status", "doctor", "init", "config", "daemon", "registry", "main", "shell-init", "completion", "tui", "git", "mcp", "notify"} {
		if !strings.Contains(help, want) {
			t.Errorf("help missing command %q:\n%s", want, help)
		}
	}
}
