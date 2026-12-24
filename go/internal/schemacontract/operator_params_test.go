package schemacontract

import (
	"maps"
	"testing"
)

// TestWithoutOperatorParams: of a definition and of the storage parameters the
// contract reads, exactly the operator's go, and on his indexes alone (issue
// #342).
func TestWithoutOperatorParams(t *testing.T) {
	const head, tail = "CREATE INDEX i ON public.t USING gin (ts_de)", " WHERE (type_name <> 'x'::text)"
	for _, c := range []struct{ with, want string }{
		{"", ""},
		{" WITH (gin_pending_list_limit='1024')", ""},
		{" WITH (gin_pending_list_limit='1024', fastupdate=on)", " WITH (fastupdate=on)"},
		{" WITH (fastupdate=on, gin_pending_list_limit='64')", " WITH (fastupdate=on)"},
		{" WITH (m='16', ef_construction='128')", " WITH (m='16', ef_construction='128')"},
	} {
		if got := withoutOperatorParams("idx_context_ts_de", head+c.with+tail); got != head+c.want+tail {
			t.Errorf("%q: %q, want %q", c.with, got, head+c.want+tail)
		}
		if got := withoutOperatorParams("idx_blocks_guard_keys", head+c.with+tail); got != head+c.with+tail {
			t.Errorf("%q of another index: %q, want it whole", c.with, got)
		}
	}
	for _, c := range []struct {
		index string
		opts  []string
		want  map[string]string
	}{
		{"idx_context_ts_en", nil, nil},
		{"idx_context_ts_en", []string{"gin_pending_list_limit=1024"}, nil},
		{"idx_context_ts_en", []string{"gin_pending_list_limit=1024", "fastupdate=off"}, map[string]string{"fastupdate": "off"}},
		{"idx_blocks_guard_keys", []string{"gin_pending_list_limit=1024"}, map[string]string{"gin_pending_list_limit": "1024"}},
	} {
		got := parseRelOptions(c.index, c.opts)
		if !maps.Equal(got, c.want) || got == nil != (c.want == nil) {
			t.Errorf("%v: %v, want %v", c.opts, got, c.want)
		}
	}
}
