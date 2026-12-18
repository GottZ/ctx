package backends

// The engine row's third vision source (#721 point 2): an OpenAI-compatible
// engine that answers neither /get_model_info nor /props, and names
// capabilities.vision per model in GET /v1/models. The body under testdata/
// is captured from a running engine (2026-12-18); it lists its one model
// under another id than the row sends, and the engine does not check the
// name.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

// capSourceModelList is the source name the third source answers with.
const capSourceModelList = "openai:/v1/models capabilities.vision"

func modelListWithCapabilities(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("testdata/capability_models_capabilities_vision.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// TestCapabilityProbeModelListVision: with both engine routes 404, the
// model list's capabilities.vision answers for the row's model — by its id,
// or as the one model a single-entry list names; several entries and none
// of them the row's stay unknown (not_listed), never a guess.
func TestCapabilityProbeModelListVision(t *testing.T) {
	const twoModels = `{"object":"list","data":[` +
		`{"id":"vision-model","object":"model","capabilities":{"vision":true}},` +
		`{"id":"text-model","object":"model","capabilities":{"vision":false,"tools":true}}]}`
	for _, tc := range []struct {
		name, list, model string
		want, reason      string
	}{
		{"captured list, one model under another id", modelListWithCapabilities(t), "Qwen4-35B-A3B-Spark", "true", ""},
		{"captured list, the listed id", modelListWithCapabilities(t), "Qwen/Qwen4-35B-A3B", "true", ""},
		{"one model that takes no images", `{"data":[{"id":"x","capabilities":{"vision":false}}]}`, "y", "false", ""},
		{"several models, the row's by id", twoModels, "vision-model", "true", ""},
		{"several models, the row's is a text model", twoModels, "text-model", "false", ""},
		{"several models, none the row's", twoModels, "other-model", "unknown", "not_listed"},
		{"the row's entry without the field", `{"data":[{"id":"m","capabilities":{"tools":true}},{"id":"n","capabilities":{"vision":true}}]}`, "m", "unknown", "no_field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine(t, map[string]engineRoute{"/v1/models": {200, tc.list}})
			p := capPool(t, capRow("engine", e.srv.URL, ProtocolOpenAI, ProviderGeneric, tc.model))
			p.ProbeCapabilities(context.Background())
			c := p.Capabilities("engine")
			if got := visionOf(c); got != tc.want || c.Reason != tc.reason {
				t.Fatalf("model %q: vision=%s reason=%q source=%q, want vision=%s reason=%q",
					tc.model, got, c.Reason, c.Source, tc.want, tc.reason)
			}
			wantSource := capSourceModelList
			if tc.want == "unknown" {
				wantSource = CapSourceUnknown
			}
			if c.Source != wantSource {
				t.Fatalf("model %q: source %q, want %q", tc.model, c.Source, wantSource)
			}
			if e.count("/get_model_info") != 1 || e.count("/props") != 1 || e.count("/v1/models") != 1 {
				t.Fatalf("requests %v, want one each to /get_model_info, /props, /v1/models", e.hits)
			}
		})
	}
}

// TestCapabilityProbeModelListPerRoleModels: every model the row sends for
// its roles must find its entry; one text model makes the row false, one
// unlisted model unknown.
func TestCapabilityProbeModelListPerRoleModels(t *testing.T) {
	const list = `{"data":[{"id":"v","capabilities":{"vision":true}},{"id":"t","capabilities":{"vision":false}}]}`
	e := newEngine(t, map[string]engineRoute{"/v1/models": {200, list}})
	row := func(id string, mm map[string]ModelSpec) Backend {
		b := capRow(id, e.srv.URL, ProtocolOpenAI, ProviderLlamaCpp, "")
		b.Roles, b.ModelMap = []string{RoleChat, RoleSynthesis}, mm
		return b
	}
	p := capPool(t,
		row("all-vision", map[string]ModelSpec{"default": {Model: "v"}}),
		row("one-text", map[string]ModelSpec{"default": {Model: "v"}, RoleSynthesis: {Model: "t"}}),
		row("one-unlisted", map[string]ModelSpec{"default": {Model: "v"}, RoleSynthesis: {Model: "gone"}}),
	)
	p.ProbeCapabilities(context.Background())
	for id, want := range map[string]string{"all-vision": "true", "one-text": "false", "one-unlisted": "unknown"} {
		if got := visionOf(p.Capabilities(id)); got != want {
			t.Errorf("%s: vision=%s, want %s", id, got, want)
		}
	}
}

// TestCapabilityProbeModelListLeavesOtherEngines: the third source changes
// nothing for an engine that already answers (no model-list read at all), and
// a model list that carries no capabilities.vision — vLLM's and llama.cpp's
// shape, or one whose capabilities are not an object — keeps the reason the
// first two sources gave.
func TestCapabilityProbeModelListLeavesOtherEngines(t *testing.T) {
	for _, tc := range []struct {
		name   string
		routes map[string]engineRoute
		want   string
		reason string
		lists  int
	}{
		{"sglang answers", map[string]engineRoute{"/get_model_info": {200, sglangModelInfoVision},
			"/v1/models": {200, `{"data":[{"id":"m","capabilities":{"vision":false}}]}`}}, "true", "", 0},
		{"llama.cpp answers", map[string]engineRoute{"/props": {200, llamaPropsNoVision},
			"/v1/models": {200, `{"data":[{"id":"m","capabilities":{"vision":true}}]}`}}, "false", "", 0},
		{"vLLM-shaped list", map[string]engineRoute{"/v1/models": {200, `{"object":"list","data":[{"id":"m","object":"model","max_model_len":32768}]}`}},
			"unknown", "no_endpoint", 1},
		{"capabilities as a list", map[string]engineRoute{"/v1/models": {200, `{"data":[{"id":"m","capabilities":["vision"]}]}`}},
			"unknown", "no_endpoint", 1},
		{"props without the field, list without it", map[string]engineRoute{"/props": {200, llamaPropsNoField},
			"/v1/models": {200, `{"data":[{"id":"m"}]}`}}, "unknown", "no_field", 1},
		{"model list 500", map[string]engineRoute{"/v1/models": {500, `{"data":[{"id":"m","capabilities":{"vision":true}}]}`}},
			"unknown", "no_endpoint", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine(t, tc.routes)
			p := capPool(t, capRow("row", e.srv.URL, ProtocolOpenAI, ProviderLlamaCpp, "m"))
			p.ProbeCapabilities(context.Background())
			c := p.Capabilities("row")
			if got := visionOf(c); got != tc.want || c.Reason != tc.reason {
				t.Fatalf("vision=%s reason=%q source=%q, want vision=%s reason=%q", got, c.Reason, c.Source, tc.want, tc.reason)
			}
			if n := e.count("/v1/models"); n != tc.lists {
				t.Fatalf("%d model-list reads, want %d", n, tc.lists)
			}
		})
	}
}

// TestCapabilityProbeModelListTimeout: when the row's time runs out on the
// model list, the answer says timeout, not the reason of the two routes
// before it (no_endpoint would point at the wrong cause).
func TestCapabilityProbeModelListTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	p := capPool(t, capRow("engine", srv.URL, ProtocolOpenAI, ProviderGeneric, "m"))
	p.capTimeout = 300 * time.Millisecond
	p.ProbeCapabilities(context.Background())
	if c := p.Capabilities("engine"); c.Vision != nil || c.Reason != "timeout" {
		t.Fatalf("vision=%s reason=%q, want unknown/timeout", visionOf(c), c.Reason)
	}
}
