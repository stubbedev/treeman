package tui

import (
	"strings"
	"testing"
)

func find(t *testing.T, value, q string) rankedMatch {
	t.Helper()
	rm, ok := parseQuery(q).match([]rune(value))
	if !ok {
		t.Fatalf("match(%q, %q): expected match", value, q)
	}
	return rm
}

func miss(t *testing.T, value, q string) {
	t.Helper()
	if rm, ok := parseQuery(q).match([]rune(value)); ok {
		t.Fatalf("match(%q, %q): expected miss, got %+v", value, q, rm)
	}
}

func TestFuzzySubsequenceMatches(t *testing.T) {
	// Long structured branch names: non-adjacent runes must match.
	branch := "feature/KON-13126-keep-token-in-user-register-flow"
	for _, q := range []string{"ktoken", "13126reg", "fku", "KON"} {
		find(t, branch, q)
	}
	// Order still matters — a reversed subsequence is not one.
	miss(t, branch, "reg13126")
	miss(t, "abc", "abcde")
}

func TestFuzzySmartCase(t *testing.T) {
	// All-lowercase query folds both sides.
	find(t, "Feature/KON-Keep", "kon")
	// Any uppercase makes the whole match case-sensitive.
	miss(t, "feature/kon-keep", "KON")
	find(t, "feature/KON-keep", "KON")
}

func TestFuzzyPositionsAscendingAndComplete(t *testing.T) {
	fm := find(t, "axbxc", "abc")
	if len(fm.positions) != 3 {
		t.Fatalf("positions = %v, want 3", fm.positions)
	}
	for i := 1; i < len(fm.positions); i++ {
		if fm.positions[i] <= fm.positions[i-1] {
			t.Fatalf("positions not ascending: %v", fm.positions)
		}
	}
	for _, p := range fm.positions {
		if p < 0 || p >= len("axbxc") {
			t.Fatalf("position %d out of range", p)
		}
	}
}

// The fzf scoring criteria, from its algorithm docs: prefer matches at
// boundaries, weight the first pattern rune heavier, and prefer
// consecutive runs.
func TestFuzzyRankingCriteria(t *testing.T) {
	// fzf's own example: "fo-bar" beats "foob-r" on "br" — the b sits
	// after a boundary.
	foBar := find(t, "fo-bar", "br")
	foobR := find(t, "foob-r", "br")
	if foBar.score <= foobR.score {
		t.Errorf("fo-bar (%d) should outrank foob-r (%d)", foBar.score, foobR.score)
	}

	// Consecutive beats gapped: "foobar" vs "f.o.o.b.a.r" on "foob".
	tight := find(t, "foobar", "foob")
	gapped := find(t, "f.o.o.b.a.r", "foob")
	if tight.score <= gapped.score {
		t.Errorf("consecutive (%d) should outrank gapped (%d)", tight.score, gapped.score)
	}

	// Prefix/boundary beats buried: exact word-start match of the whole
	// query is the best outcome.
	srcUser := find(t, "src/app/models/user.go", "user")
	bareUser := find(t, "user.go", "user")
	if bareUser.score <= srcUser.score {
		t.Errorf("user.go (%d) should outrank src/.../user.go (%d)", bareUser.score, srcUser.score)
	}
}

func TestFuzzyEmptyQuery(t *testing.T) {
	fm, ok := parseQuery("  ").match([]rune("anything"))
	if !ok || fm.score != 0 || fm.positions != nil {
		t.Fatalf("empty query should be a zero match, got %+v ok=%v", fm, ok)
	}
}

func TestRefilterRanksAndKeepsOriginalIndices(t *testing.T) {
	m := newModel([]string{"src/app/models/user.go", "user.go", "unrelated"}, Options{Height: 10})
	m.input.SetValue("usergo")
	m.refilter()
	want := []int{1, 0} // user.go first, then the buried path; unrelated drops
	if len(m.filtered) != len(want) {
		t.Fatalf("filtered = %v, want %v", m.filtered, want)
	}
	for i, w := range want {
		if m.filtered[i] != w {
			t.Fatalf("filtered = %v, want %v (best match first)", m.filtered, want)
		}
	}
}

func TestRefilterEmptyQueryKeepsOrder(t *testing.T) {
	items := []string{"c", "a", "b"}
	m := newModel(items, Options{Height: 10})
	if len(m.filtered) != 3 {
		t.Fatalf("filtered = %v", m.filtered)
	}
	for i, want := range []int{0, 1, 2} {
		if m.filtered[i] != want {
			t.Fatalf("empty query must keep input order: %v", m.filtered)
		}
	}
}

func TestRefilterMatchesValuesNotDisplayRows(t *testing.T) {
	items := []string{
		"[worktree] feature/one  \x1b[2m→ /repo/.worktrees/one\x1b[0m",
		"[branch]   feature/two",
	}
	m := newModel(items, Options{Height: 10, Values: []string{"feature/one", "feature/two"}})
	m.input.SetValue("two")
	m.refilter()
	if len(m.filtered) != 1 || m.filtered[0] != 1 {
		t.Fatalf("filtered = %v, want [1] (matched via Values)", m.filtered)
	}
}

func highlighted(t *testing.T, items []string, values []string, input string) []string {
	t.Helper()
	m := newModel(items, Options{Height: 10, Values: values})
	m.input.SetValue(input)
	m.refilter()
	out := make([]string, len(m.filtered))
	for i, orig := range m.filtered {
		out[i] = highlightSpans(m.items[orig], m.query)
	}
	return out
}

func TestHighlightMarksOnlyTheLiteralOccurrence(t *testing.T) {
	got := highlighted(t, []string{"feature/KON-1234-fix"}, nil, "kon-1234")
	if want := "feature/" + highlightOn + "KON-1234" + highlightOff + "-fix"; got[0] != want {
		t.Fatalf("highlight = %q, want %q", got[0], want)
	}
}

func TestHighlightLeavesFuzzyOnlyMatchesUnmarked(t *testing.T) {
	got := highlighted(t, []string{"a-xbxc"}, nil, "abc")
	if got[0] != "a-xbxc" {
		t.Fatalf("highlight = %q, want a fuzzy-only match unmarked", got[0])
	}
}

func TestHighlightKeepsTheStyledDisplayRow(t *testing.T) {
	styled := "\x1b[36m[worktree] feature/KON-111\x1b[0m  →  \x1b[2m/repo/.worktrees/feature/KON-111\x1b[0m"
	got := highlighted(t, []string{styled, "[branch]   feature/KON-222"}, []string{"feature/KON-111", "feature/KON-222"}, "KON-111")
	want := "\x1b[36m[worktree] feature/" + highlightOn + "KON-111" + highlightOff + "\x1b[0m  →  \x1b[2m/repo/.worktrees/feature/" +
		highlightOn + "KON-111" + highlightOff + "\x1b[0m"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("highlight = %q, want %q", got, want)
	}
	got = highlighted(t, []string{styled, "[branch]   feature/KON-222"}, []string{"feature/KON-111", "feature/KON-222"}, "KON-222")
	if want := "[branch]   feature/" + highlightOn + "KON-222" + highlightOff; len(got) != 1 || got[0] != want {
		t.Fatalf("branch row highlight = %q, want the [branch] prefix kept: %q", got, want)
	}
}

func TestExactMatchesRankBeforeFuzzyOnes(t *testing.T) {
	items := []string{"feature/KON-1-2-3-4-other", "feature/KON-12345-another", "feature/KON-1234-mine"}
	m := newModel(items, Options{Height: 10})
	m.input.SetValue("KON-1234")
	m.refilter()
	if len(m.filtered) < 2 || m.filtered[0] != 1 && m.filtered[0] != 2 || m.filtered[1] != 1 && m.filtered[1] != 2 {
		t.Fatalf("filtered = %v, want the two literal KON-1234 matches before the scattered one", m.filtered)
	}
}

func TestValuesLengthMismatchRejected(t *testing.T) {
	_, err := Select([]string{"a", "b"}, Options{Values: []string{"only-a"}})
	if err == nil || !strings.Contains(err.Error(), "1:1") {
		t.Fatalf("err = %v, want Values/items length mismatch", err)
	}
}
