package coldfile

import (
	"testing"
	"time"
)

// TestOrderTakes: what an order does not take, by the time, by the owner, by
// the block.
func TestOrderTakes(t *testing.T) {
	at := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	g := Deletable{at: at, callStart: at.Add(-time.Minute), scopes: []string{"x", "y"}, owners: []string{"t1", ""}, noBlocks: true}
	for _, c := range []struct {
		o    scopeOrder
		want bool
	}{
		{scopeOrder{"scopes", []string{"x"}, "", at}, true},
		{scopeOrder{"scopes", []string{"x"}, "", at.Add(-time.Second)}, false},
		{scopeOrder{"scopes", []string{"x"}, "t1", at}, true},
		{scopeOrder{"scopes", []string{"x"}, "t2", at}, false},
		{scopeOrder{"scopes", []string{"y"}, "t2", at}, true},
		{scopeOrder{"scopes", []string{"z"}, "", at}, false},
		{scopeOrder{"scopes_without_blocks", []string{"x"}, "", at.Add(-time.Second)}, true},
		{scopeOrder{"scopes_without_blocks", []string{"x"}, "", at.Add(-time.Hour)}, false},
	} {
		if got := c.o.takes(&g); got != c.want {
			t.Errorf("%+v takes %+v: %v", c.o, g, got)
		}
	}
	g.noBlocks = false
	if (&scopeOrder{"scopes_without_blocks", []string{"x"}, "", at}).takes(&g) {
		t.Error("an order for rows without a block takes one that shows some")
	}
}
