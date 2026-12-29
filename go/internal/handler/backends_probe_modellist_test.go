package handler

// The model-list rule of a row (#732 point 7, metadata.model_list) reaches
// the window probe of an unsaved spec and of the backend dialog's edit
// draft, not only of a saved row: a server that lists only the model it has
// loaded is read by the row's id alone before the row is written too.

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
)

func TestBackendTestWindowReadsTheModelListRule(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"loaded-model","max_model_len":65536}]}`))
	}))
	defer srv.Close()
	spec := func(id string, metadata map[string]any) map[string]any {
		data := map[string]any{"probe": "window", "base_url": srv.URL, "protocol": "openai",
			"model_map": map[string]any{"default": map[string]any{"model": "row-model"}}}
		if metadata != nil {
			data["metadata"] = metadata
		}
		body := map[string]any{"action": "backend-test", "data": data}
		if id != "" {
			body["id"] = id
		}
		return body
	}
	// withNull sends the key with null, which backend-update stores as empty
	// metadata.
	withNull := func(body map[string]any) map[string]any {
		body["data"].(map[string]any)["metadata"] = nil
		return body
	}
	exactRow := chatRow("swapper", srv.URL, backends.ProtocolOpenAI, "row-model")
	exactRow.Metadata = map[string]any{"model_list": backends.ModelListExact, "note": "kept"}
	for _, c := range []struct {
		name   string
		pool   *backends.Pool
		body   map[string]any
		tokens int
		reason string
	}{
		{"unsaved spec, one model under another id", standInPool(), spec("", nil), 65536, ""},
		{"unsaved spec that opts out", standInPool(), spec("", map[string]any{"model_list": "exact"}), 0, "not_listed"},
		{"saved row that opts out", standInPool(exactRow), map[string]any{"action": "backend-test", "id": "swapper",
			"data": map[string]any{"probe": "window"}}, 0, "not_listed"},
		{"edit draft without metadata keeps the row's rule", standInPool(exactRow), spec("swapper", nil), 0, "not_listed"},
		{"edit draft that drops the rule", standInPool(exactRow), spec("swapper", map[string]any{"note": "kept"}), 65536, ""},
		{"edit draft that clears the metadata with null", standInPool(exactRow), withNull(spec("swapper", nil)), 65536, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := probeManage(t, c.pool, nil, c.body)
			if got.Failure != "" || got.Window == nil {
				t.Fatalf("answer %+v", got)
			}
			if got.Window.Tokens != c.tokens || got.Window.Reason != c.reason {
				t.Fatalf("window %+v, want tokens %d reason %q", *got.Window, c.tokens, c.reason)
			}
			if c.tokens > 0 && got.Window.Source != backends.WindowSourceModelListOnly {
				t.Fatalf("source %q, want %q", got.Window.Source, backends.WindowSourceModelListOnly)
			}
		})
	}
}
