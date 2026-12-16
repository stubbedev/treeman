package mysql

import (
	"slices"
	"testing"
)

func TestLinkedGroupsKeepsForeignKeyLinkedSchemasTogether(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e", "f"}
	links := []schemaLink{{"c", "a"}, {"e", "c"}, {"d", "b"}, {"a", "outside"}}
	got := linkedGroups(names, links)
	want := [][]string{{"a", "c", "e"}, {"b", "d"}, {"f"}}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("groups = %v, want %v", got, want)
	}
}

func TestLinkedGroupsWithoutLinksIsOneGroupPerSchema(t *testing.T) {
	got := linkedGroups([]string{"x", "y"}, nil)
	want := [][]string{{"x"}, {"y"}}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("groups = %v, want %v", got, want)
	}
}

func TestLinkedGroupsDoesNotDependOnLinkOrder(t *testing.T) {
	names := []string{"p", "q", "r", "s"}
	forward := linkedGroups(names, []schemaLink{{"p", "s"}, {"s", "r"}})
	backward := linkedGroups(names, []schemaLink{{"r", "s"}, {"s", "p"}})
	if !slices.EqualFunc(forward, backward, slices.Equal) {
		t.Errorf("groups depend on link order: %v vs %v", forward, backward)
	}
}
