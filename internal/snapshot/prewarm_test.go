package snapshot

import (
	"testing"

	"github.com/stubbedev/treeman/internal/config"
)

func TestSpareNamesCoverEverySlotFromTheFirstAsked(t *testing.T) {
	const tpl = "_tm_0123456789abcdef"
	all := spareNames(tpl, 1)
	if len(all) != int(config.MaxPrewarm) || all[0] != SpareName(tpl, 1) || all[len(all)-1] != SpareName(tpl, int(config.MaxPrewarm)) {
		t.Fatalf("spareNames(1) = %v; want slots 1..%d", all, config.MaxPrewarm)
	}
	if beyond := spareNames(tpl, 3); len(beyond) != int(config.MaxPrewarm)-2 || beyond[0] != SpareName(tpl, 3) {
		t.Fatalf("spareNames(3) = %v; want slots 3..%d", beyond, config.MaxPrewarm)
	}
	if none := spareNames(tpl, config.MaxPrewarm+1); len(none) != 0 {
		t.Fatalf("spareNames past the maximum = %v; want none", none)
	}
}
