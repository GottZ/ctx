package cli

import "testing"

func TestBalanceCell(t *testing.T) {
	if got := balanceCell(backendRow{}); got != "-" {
		t.Fatalf("empty = %q", got)
	}
	got := balanceCell(backendRow{
		SharesLoad: map[string][]string{"embed": {"b", "c"}, "dream-embed": {"b"}},
		FixedOrder: map[string][]string{"chat": {"x"}},
	})
	want := "dream-embed: shares b; embed: shares b,c; chat: fixed order with x"
	if got != want {
		t.Fatalf("cell = %q, want %q", got, want)
	}
}
