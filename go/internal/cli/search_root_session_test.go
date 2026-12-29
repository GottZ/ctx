package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// TestSearchSendsRootSession: `ctx search root_session:<id>` sends the filter
// as POST /api/search's `root_session` (issue #343). A server that does not
// know it searches the checkpoint blocks of every conversation; the command
// then prints nothing on stdout and fails, so nobody takes a passage of another
// conversation for one of this. Both filters sent, both have to be applied.
func TestSearchSendsRootSession(t *testing.T) {
	var body map[string]any
	var applied []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = nil
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("search body %s: %v", raw, err)
		}
		filters := map[string]any{"limit": 10}
		for _, name := range applied {
			if v, ok := body[name]; ok {
				filters[name] = v
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "count": 1, "filters": filters,
			"results": []map[string]any{{"id": "b-1", "category": "k", "title": "a part"}}})
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home+"/.config")
	t.Setenv("CTX_BASE_URL", srv.URL)
	t.Setenv("CTX_KEY", "fixture-key")
	t.Setenv("NO_COLOR", "1")

	args := []string{"search", "types:checkpoint", "root_session:20261224:a", "query:rate limit", "--lines"}
	applied = []string{"title", "root_session"}
	if out, err := runCommandCaptured(t, args); err != nil || out != "b-1\tk\ta part\n" {
		t.Errorf("ctx %q: %q, %v", args, out, err)
	}
	if want := map[string]any{"types": []any{"checkpoint"}, "root_session": "20261224:a", "query": "rate limit", "limit": float64(10), "compact": true}; !reflect.DeepEqual(body, want) {
		t.Errorf("sent %v, want %v", body, want)
	}
	for _, tc := range []struct {
		applied []string
		args    []string
		refuses string
	}{
		{nil, args, "root_session:"},
		{nil, args[:4], "root_session:"},
		{[]string{"title"}, append([]string{"search", "title:a part"}, args[1:]...), "root_session:"},
		{[]string{"root_session"}, append([]string{"search", "title:a part"}, args[1:]...), "title:"},
	} {
		applied = tc.applied
		if out, err := runCommandCaptured(t, tc.args); err == nil || !strings.Contains(err.Error(), "did not apply "+tc.refuses) || out != "" {
			t.Errorf("ctx %q against a server that applies %v: %q, %v; want no output and the refusal of %s", tc.args, tc.applied, out, err, tc.refuses)
		}
	}
	body = nil
	if out, err := runCommandCaptured(t, []string{"search", "types:checkpoint", "root_session:"}); err == nil || out != "" || body != nil {
		t.Errorf("an empty root_session: %q, %v, sent %v; want a refusal and no request", out, err, body)
	}
}
