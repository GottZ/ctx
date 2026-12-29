package config

import (
	"strconv"
	"testing"

	"github.com/GottZ/ctx/internal/guard"
)

// TestQueryEfSearchKey (#694): the depth of the semantic arm is a hot,
// global-only, strict key. Its default is 0, "not set": the search runs at the
// database's value. A set value reaches the search through SelectorRRF with
// the selector off as well, and V80 keeps it inside pgvector's range; a
// negative value is V35's report alone.
func TestQueryEfSearchKey(t *testing.T) {
	const key = "query.ef_search"
	guardKey(t, key, "CTX_QUERY_EF_SEARCH", "0")
	if got := Defaults().SelectorRRF().EfSearch; got != 0 {
		t.Errorf("Defaults().SelectorRRF().EfSearch = %d, want 0 (the database's value)", got)
	}
	c := validCfg(t, map[string]string{key: "100"})
	if got, want := c.SelectorRRF().EfSearch, 100; got != want || c.Selector.Enabled {
		t.Errorf("SelectorRRF().EfSearch = %d with the selector enabled=%v, want %d with it off", got, c.Selector.Enabled, want)
	}

	for _, tc := range []struct {
		val  int
		want Severity
	}{
		{0, -1},
		{1, -1},
		{100, -1},
		{guard.EfSearchMax, -1},
		{guard.EfSearchMax + 1, SeverityError},
		{-1, SeverityError}, // V35
	} {
		c, _ := cfgFrom(t, map[string]string{key: strconv.Itoa(tc.val)})
		issues := Validate(c)
		if got := severityFor(issues, key); got != tc.want {
			t.Errorf("%s=%d: severity %d, want %d (%v)", key, tc.val, got, tc.want, issues)
		}
		n := 0
		for _, is := range issues {
			if is.Field == key {
				n++
			}
		}
		if tc.want == SeverityError && n != 1 {
			t.Errorf("%s=%d: %d reports, want exactly 1 (V80 and V35 must not both fire)", key, tc.val, n)
		}
	}
}
