package tui

import (
	"slices"
	"testing"
)

func TestOrderedTermsMatchAcrossSeparators(t *testing.T) {
	rm := find(t, "feature/keep-token", "kep tkn")
	if rm.tier != tierOrdered {
		t.Errorf("tier = %v, want ordered", rm.tier)
	}
}

func TestLiteralTermsMatchInExactTier(t *testing.T) {
	for _, query := range []string{"keep token", "KON-1234", "token keep"} {
		rm := find(t, "feature/KON-1234-keep-token", query)
		if query == "token keep" {
			if rm.tier != tierUnordered {
				t.Errorf("%q: tier = %v, want unordered", query, rm.tier)
			}
			continue
		}
		if rm.tier != tierExact {
			t.Errorf("%q: tier = %v, want exact", query, rm.tier)
		}
	}
}

func TestReorderedTermsMatchInUnorderedTier(t *testing.T) {
	rm := find(t, "feature/KON-13126-keep-token-in-user-register-flow", "register keep")
	if rm.tier != tierUnordered {
		t.Fatalf("tier = %v, want unordered", rm.tier)
	}
	want := []int{18, 19, 20, 21, 37, 38, 39, 40, 41, 42, 43, 44}
	if !slices.Equal(rm.positions, want) {
		t.Errorf("positions = %v, want %v", rm.positions, want)
	}
}

func TestTypoTermsMatchWithinEditBudget(t *testing.T) {
	for _, tc := range []struct {
		value, query string
		edits        int
	}{
		{"keep-token", "tokne", 1},
		{"user-register-flow", "regsiter", 1},
		{"user-register-flow", "regisitr", 2},
		{"abc", "abcd", 1},
	} {
		rm := find(t, tc.value, tc.query)
		if rm.tier != tierTypo || rm.edits != tc.edits {
			t.Errorf("%q on %q: tier=%v edits=%d, want typo with %d edits", tc.query, tc.value, rm.tier, rm.edits, tc.edits)
		}
	}
}

func TestTypoBudgetScalesWithTermLength(t *testing.T) {
	miss(t, "xyw", "xyz")
	miss(t, "keep-token", "tkoem")
	miss(t, "register", "rgstrxyz")
}

func TestTypoMatchPositionsCoverAlignedRunes(t *testing.T) {
	rm := find(t, "user-register-flow", "regsiter")
	if want := []int{5, 6, 7, 8, 9, 10, 11, 12}; !slices.Equal(rm.positions, want) {
		t.Errorf("positions = %v, want %v", rm.positions, want)
	}
}

func TestEveryTermMustMatch(t *testing.T) {
	miss(t, "feature/keep-token", "keep zzzz")
}

func TestTiersRankBeforeScore(t *testing.T) {
	items := []string{"register-typo-regsiter", "keep-register", "register-keep", "unrelated"}
	m := newModel(items, Options{Height: 10})
	m.input.SetValue("register keep")
	m.refilter()
	if want := []int{2, 1}; !slices.Equal(m.filtered, want) {
		t.Fatalf("filtered = %v, want ordered match then reordered match %v", m.filtered, want)
	}

	m.input.SetValue("regsiter")
	m.refilter()
	if want := []int{0, 1, 2}; !slices.Equal(m.filtered, want) {
		t.Fatalf("filtered = %v, want exact fuzzy hit first then typo hits %v", m.filtered, want)
	}
}

func TestTypoRanksFewerEditsFirst(t *testing.T) {
	m := newModel([]string{"regxxter", "regster"}, Options{Height: 10})
	m.input.SetValue("register")
	m.refilter()
	if want := []int{1, 0}; !slices.Equal(m.filtered, want) {
		t.Errorf("filtered = %v, want one-edit hit first %v", m.filtered, want)
	}
}
