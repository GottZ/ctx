package embed

import (
	"testing"
)

// TestSingleOfKeepsTheFrame: the answer of one text derived from a batch
// answer keeps every byte around the data list — the fields after it too —
// and finds the list with whitespace around it (#748, review of the
// measurement).
func TestSingleOfKeepsTheFrame(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`{"model":"m","data":[{"index":0},{"index":1}]}`, `{"model":"m","data":[{"index":0}]}`},
		{`{"data":[{"index":0},{"index":1}],"model":"m"}`, `{"data":[{"index":0}],"model":"m"}`},
		{`{"data" : [ {"index":0} , {"index":1} ],"model":"m","usage":{"prompt_tokens":3}}`,
			`{"data" : [ {"index":0}],"model":"m","usage":{"prompt_tokens":3}}`},
		{"{\n  \"object\": \"list\",\n  \"data\": [\n    {\"index\": 0}\n  ],\n  \"model\": \"m\"\n}",
			"{\n  \"object\": \"list\",\n  \"data\": [\n    {\"index\": 0}],\n  \"model\": \"m\"\n}"},
	} {
		got, err := singleOf([]byte(c.in))
		if err != nil || string(got) != c.want {
			t.Errorf("singleOf(%s) = %s, %v; want %s", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{`{"model":"m"}`, `{"data":[]}`, `[1]`} {
		if _, err := singleOf([]byte(bad)); err == nil {
			t.Errorf("singleOf(%s): no error", bad)
		}
	}
}
