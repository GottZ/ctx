package events

import (
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/distillsource"
)

// TestDistillArchiveNeedsABlockPerItem (#698 point N): a distill call names
// every block its items came from; an item that came from none leaves the
// call without an archive row, since no block and no scope of the row would
// answer for its text.
func TestDistillArchiveNeedsABlockPerItem(t *testing.T) {
	item := func(id string) distillsource.Item {
		return distillsource.Item{Origin: distillsource.Origin{BlockID: id}}
	}
	a := distillArchive([]distillsource.Item{item("b1"), item("b2")}, "s1", "n1", 1000)
	if a == nil || !slices.Equal(a.BlockIDs, []string{"b1", "b2"}) || !slices.Equal(a.Scopes, []string{"s1"}) || !slices.Equal(a.Nonces, []string{"n1"}) {
		t.Errorf("items of two blocks: %+v", a)
	}
	if a := distillArchive([]distillsource.Item{item("b1"), item("")}, "s1", "n1", 1000); a != nil {
		t.Errorf("an item of no block: %+v, want no row", a)
	}
}
