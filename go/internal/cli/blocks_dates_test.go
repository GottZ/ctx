package cli

import (
	"reflect"
	"strings"
	"testing"
)

// TestBlocksDatesSendsItsRun: each verb of `ctx blocks dates` asks the server
// for the run it names. dry-run must never reach the server as a live run.
func TestBlocksDatesSendsItsRun(t *testing.T) {
	rs := newRecordedServer(t, func(map[string]any) string { return `{"success":true,"run":{}}` })
	start := func(dry bool, limit float64) map[string]any {
		return map[string]any{"action": "blocks-dates-start", "data": map[string]any{"dry_run": dry, "limit": limit}}
	}
	for i, c := range []struct {
		args string
		want map[string]any
	}{
		{"", map[string]any{"action": "blocks-dates-status"}},
		{" status", map[string]any{"action": "blocks-dates-status"}},
		{" dry-run", start(true, 0)},
		{" dry-run --limit 5", start(true, 5)},
		{" start", start(false, 0)},
		{" start --limit 7", start(false, 7)},
	} {
		if _, stderr, err := runCLI(t, nil, strings.Fields("blocks dates"+c.args)...); err != nil {
			t.Fatalf("ctx blocks dates%s: %v %s", c.args, err, stderr)
		}
		got := rs.requests()
		if len(got) != i+1 || !reflect.DeepEqual(got[i], c.want) {
			t.Errorf("ctx blocks dates%s sent %v, want %v", c.args, got[i:], c.want)
		}
	}
}
