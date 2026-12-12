package mcp

import (
	"context"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestFirstSentenceEndsAtAPeriodBeforeWhitespace(t *testing.T) {
	for desc, want := range map[string]string{
		"Read a config. Then more.": "Read a config.",
		"List configs — the user-global config (~/.config/treeman). Then more.": "List configs — the user-global config (~/.config/treeman).",
		"Get the JSON Schema (config.Config).\nDetails":                         "Get the JSON Schema (config.Config).",
		"No period at all":             "No period at all",
		"Ends at the end.":             "Ends at the end.",
		"v1.2 is a version, e.g. here": "v1.2 is a version, e.g.",
	} {
		if got := firstSentence(desc); got != want {
			t.Errorf("firstSentence(%q) = %q, want %q", desc, got, want)
		}
	}
}

func TestEveryToolSummaryEndsAtAWordBoundary(t *testing.T) {
	ctx := context.Background()
	t.Setenv("TREEMAN_MCP_ALL_TOOLS", "1")
	ct, st := mcpsdk.NewInMemoryTransports()
	serverSession, err := newServer().Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "v0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	descriptions := map[string]string{}
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("list tools: %v", err)
		}
		descriptions[tool.Name] = tool.Description
	}
	checked := 0
	for _, e := range Catalog() {
		desc, ok := descriptions[e.Name]
		if !ok {
			continue
		}
		checked++
		rest, ok := strings.CutPrefix(desc, e.Summary)
		if !ok {
			t.Errorf("%s: summary %q is not a prefix of its description", e.Name, e.Summary)
			continue
		}
		if r, _ := utf8.DecodeRuneInString(rest); rest != "" && !unicode.IsSpace(r) {
			t.Errorf("%s: summary %q ends inside a word (description continues %q)", e.Name, e.Summary, rest)
		}
	}
	if checked != len(descriptions) {
		t.Fatalf("checked %d summaries, but %d tools are registered", checked, len(descriptions))
	}
}
