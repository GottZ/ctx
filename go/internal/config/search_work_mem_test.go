package config

import "testing"

// TestSearchWorkMemMaxKey (#342): the bound on the work_mem of a full-text
// search over the ranked types is a hot, global-only key. As shipped it bounds
// nothing; off and 0 never raise it; a size needs its unit, and anything else
// is refused rather than read as no bound (V81).
func TestSearchWorkMemMaxKey(t *testing.T) {
	const key = "search.work_mem_max"
	guardKey(t, key, "CTX_SEARCH_WORK_MEM_MAX", "auto")
	if got := Defaults().Search.WorkMemMaxKB(); got != nil {
		t.Errorf("Defaults(): bound at %d kB, want none", *got)
	}
	for value, want := range map[string]int64{
		"auto": -1, " Auto ": -1, // no bound
		"off": 0, "OFF": 0, "0": 0,
		"64kB": 64, "64 MB": 64 << 10, "2gb": 2 << 20, "0MB": 0, "999999999GB": 999999999 << 20,
		"64": -2, "-1": -2, "64TB": -2, "1.5GB": -2, "none": -2, "64MB; RESET ALL": -2, "1234567890kB": -2, // refused
	} {
		c, _ := cfgFrom(t, map[string]string{key: value})
		issues := Validate(c)
		if refused := severityFor(issues, key) == SeverityError; refused != (want == -2) {
			t.Errorf("%s=%q: refused %t (%v)", key, value, refused, issues)
		}
		got := c.Search.WorkMemMaxKB()
		if want < 0 && got != nil || want >= 0 && (got == nil || *got != want) {
			t.Errorf("%s=%q: bound %v, want %d", key, value, got, want)
		}
	}
}
