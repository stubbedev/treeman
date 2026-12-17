package tmux

import (
	"context"
	"reflect"
	"testing"
)

func TestParsePanes(t *testing.T) {
	got, err := parsePanes("165801 kontainer:1.1\n529337 my session:0.2\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []Pane{{PID: 165801, Name: "kontainer:1.1"}, {PID: 529337, Name: "my session:0.2"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParsePanesRejectsMalformedLines(t *testing.T) {
	for _, out := range []string{"kontainer:1.1\n", "x kontainer:1.1\n", "12 \n"} {
		if _, err := parsePanes(out); err == nil {
			t.Errorf("parsePanes(%q) accepted a malformed line", out)
		}
	}
}

func TestListPanesWithoutTmuxFails(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if panes, err := (Server{}).ListPanes(context.Background()); err == nil {
		t.Fatalf("ListPanes without tmux on PATH = %v, want an error", panes)
	}
}
