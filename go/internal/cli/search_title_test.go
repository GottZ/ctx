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

// TestSearchSendsTitle: `ctx search "title:<text>"` sends the exact title as
// the request's `title` (issue #343). A server that does not know the filter
// drops the key and answers a listing; the command then prints nothing on
// stdout and fails, so a script never takes the first row of that listing for
// the block it named.
func TestSearchSendsTitle(t *testing.T) {
	var body map[string]any
	knows, status := true, http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = nil
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("search body %s: %v", raw, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = w.Write([]byte(`{"success":false,"error":"no"}`))
			return
		}
		filters := map[string]any{"limit": 10}
		if title, ok := body["title"]; ok && knows {
			filters["title"] = title
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "count": 1, "filters": filters,
			"results": []map[string]any{{"id": "b-1", "category": "decisions", "title": "Some: title, with commas"}}})
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home+"/.config")
	t.Setenv("CTX_BASE_URL", srv.URL)
	t.Setenv("CTX_KEY", "fixture-key")
	t.Setenv("NO_COLOR", "1")

	args := []string{"search", "decisions", "title:Some: title, with commas", "--lines"}
	out, err := runCommandCaptured(t, args)
	if err != nil || out != "b-1\tdecisions\tSome: title, with commas\n" {
		t.Errorf("ctx %q: %q, %v", args, out, err)
	}
	if want := map[string]any{"category": "decisions", "title": "Some: title, with commas", "limit": float64(10), "compact": true}; !reflect.DeepEqual(body, want) {
		t.Errorf("sent %v, want %v", body, want)
	}

	knows = false
	for _, a := range [][]string{args, args[:3]} {
		out, err := runCommandCaptured(t, a)
		if err == nil || !strings.Contains(err.Error(), "did not apply title:") || out != "" {
			t.Errorf("ctx %q against a server without the filter: %q, %v; want no output and the refusal", a, out, err)
		}
	}
	// An empty title is no filter to the server: refused before any request.
	knows, body = true, nil
	if out, err := runCommandCaptured(t, []string{"search", "title:", "--lines"}); err == nil || out != "" || body != nil {
		t.Errorf("an empty title: %q, %v, sent %v; want a refusal and no request", out, err, body)
	}
	knows = false
	// Without the filter nothing is judged.
	if out, err := runCommandCaptured(t, []string{"search", "decisions", "--lines"}); err != nil || out == "" {
		t.Errorf("a search without title: %q, %v", out, err)
	}
	// A failed request keeps its own error.
	status = http.StatusInternalServerError
	if _, err := runCommandCaptured(t, args); err == nil || strings.Contains(err.Error(), "did not apply title:") {
		t.Errorf("a failed search: %v, want the server's error", err)
	}
}
