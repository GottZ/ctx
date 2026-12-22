package backends

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/GottZ/ctx/internal/testrefused"
)

// The answer bodies below are the shapes the engines gave on 2026-12-17,
// trimmed to the fields that matter: SGLang (/v1/models), a llama.cpp router
// (/v1/models, /props?model=…), Ollama 0.40.23 (/api/show of all-minilm and
// smollm:135m, /api/ps after a one-token chat). Fixture shapes copied from
// running servers, not written from the reading of their docs.
const (
	sglangModels = `{"object":"list","data":[{"id":"Qwen4-35B-A3B-Spark","object":"model","created":1797546235,"owned_by":"sglang","root":"Qwen4-35B-A3B-Spark","parent":null,"max_model_len":393216}]}`

	llamaRouterModels = `{"data":[{"id":"harrier-oss-v1-0.6b","aliases":[],"tags":[],"object":"model","owned_by":"llamacpp","context_length":32768,"meta":{"n_ctx":24576,"n_ctx_train":32768,"n_embd":1024}},` +
		`{"id":"qwen3-embedding-8b","aliases":[],"object":"model","owned_by":"llamacpp","context_length":40960,"meta":{"n_ctx":32768,"n_ctx_train":40960}}]}`
	llamaRouterPropsHarrier = `{"default_generation_settings":{"n_ctx":24576,"params":{"n_predict":-1}},"total_slots":1,"model_alias":"harrier-oss-v1-0.6b","model_path":"/models/harrier-oss-v1-0.6b-q8_0.gguf"}`
	llamaRouterPropsBare    = `{"role":"router","max_instances":4,"models_autoload":true,"model_alias":"","model_path":"none","default_generation_settings":{"n_ctx":0}}`

	ollamaShowMinilm = `{"parameters":"num_ctx                        256","template_source":"none","details":{"family":"bert"},"model_info":{"general.architecture":"bert","bert.context_length":512},"capabilities":["embedding"],"serving_context_length":256}`
	ollamaShowSmollm = `{"parameters":"stop                           \"<|im_start|>\"\nstop                           \"<|im_end|>\"\ntemperature                    0.2\ntop_p                          0.9","details":{"family":"llama"},"model_info":{"general.architecture":"llama","llama.context_length":2048},"capabilities":["completion"]}`
	ollamaPSSmollm   = `{"models":[{"name":"smollm:135m","model":"smollm:135m","size":154769816,"size_vram":0,"context_length":2048,"runner":"llamacpp"}]}`
	ollamaShow404    = `{"error":"model 'no-such-model:latest' not found"}`
)

// windowStandIn serves fixed bodies per "METHOD path?query" and records every
// request (path with query, the Authorization header, the POST body).
type windowStandIn struct {
	mu     sync.Mutex
	seen   []string
	auth   []string
	bodies []string
	routes map[string]string
	srv    *httptest.Server
}

func newWindowStandIn(t *testing.T, routes map[string]string) *windowStandIn {
	t.Helper()
	s := &windowStandIn{routes: routes}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.RequestURI()
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, key)
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		s.bodies = append(s.bodies, string(body))
		answer, ok := s.routes[key]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
			return
		}
		if len(answer) > 4 && answer[:4] == "404:" {
			w.WriteHeader(http.StatusNotFound)
			answer = answer[4:]
		}
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *windowStandIn) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

func TestDiscoverWindowReadsTheServersWindow(t *testing.T) {
	for _, c := range []struct {
		name     string
		protocol Protocol
		model    string
		routes   map[string]string
		want     WindowDiscovery
	}{
		{"sglang_max_model_len", ProtocolOpenAI, "Qwen4-35B-A3B-Spark",
			map[string]string{"GET /v1/models": sglangModels},
			WindowDiscovery{Tokens: 393216, Source: WindowSourceModelList}},
		{"vllm_shape_wins_before_props", ProtocolOpenAI, "m",
			map[string]string{
				"GET /v1/models":    `{"data":[{"id":"m","max_model_len":32768}]}`,
				"GET /props?model=m": `{"default_generation_settings":{"n_ctx":4096}}`,
			},
			WindowDiscovery{Tokens: 32768, Source: WindowSourceModelList}},
		{"llamacpp_router_props_of_the_model", ProtocolOpenAI, "harrier-oss-v1-0.6b",
			map[string]string{
				"GET /v1/models":                      llamaRouterModels,
				"GET /props?model=harrier-oss-v1-0.6b": llamaRouterPropsHarrier,
			},
			WindowDiscovery{Tokens: 24576, Source: WindowSourceLlamaCpp}},
		// A single-model llama.cpp server ignores ?model= and answers with the
		// window of the one model it runs: that window is the row's only when
		// the server names the row's model (#701 review: a chat row on a
		// server that runs only harrier must not get harrier's window).
		{"llamacpp_single_server_other_model", ProtocolOpenAI, "Qwen4-35B-A3B-Spark",
			map[string]string{
				"GET /v1/models": `{"data":[{"id":"harrier-oss-v1-0.6b","meta":{"n_ctx_train":32768}}]}`,
				"GET /props?model=Qwen4-35B-A3B-Spark": `{"default_generation_settings":{"n_ctx":24576},"total_slots":1,"model_alias":"harrier-oss-v1-0.6b"}`,
			},
			WindowDiscovery{Reason: "not_listed"}},
		{"llamacpp_single_server_alias_names_the_model", ProtocolOpenAI, "qwen3",
			map[string]string{
				"GET /v1/models":        `{"data":[{"id":"/models/q.gguf","meta":{"n_ctx_train":131072}}]}`,
				"GET /props?model=qwen3": `{"default_generation_settings":{"n_ctx":8192},"total_slots":4,"model_alias":"qwen3"}`,
			},
			WindowDiscovery{Tokens: 8192, Source: WindowSourceLlamaCpp}},
		{"llamacpp_single_server_listed", ProtocolOpenAI, "qwen3",
			map[string]string{
				"GET /v1/models":        `{"data":[{"id":"qwen3","meta":{"n_ctx_train":131072}}]}`,
				"GET /props?model=qwen3": `{"default_generation_settings":{"n_ctx":8192},"total_slots":4,"model_alias":"qwen3"}`,
			},
			WindowDiscovery{Tokens: 8192, Source: WindowSourceLlamaCpp}},
		// #704 review: without a model list (404, or an empty one) a /props
		// that names ANOTHER model is that model's window, never the row's;
		// one that names the row's model, or names none, still counts.
		{"no_model_list_props_names_another_model", ProtocolOpenAI, "qwen3",
			map[string]string{
				"GET /v1/models":        `404:{"error":{"code":404,"message":"File Not Found","type":"not_found_error"}}`,
				"GET /props?model=qwen3": `{"default_generation_settings":{"n_ctx":24576},"total_slots":1,"model_alias":"harrier-oss-v1-0.6b"}`,
			},
			WindowDiscovery{Reason: "not_listed"}},
		{"empty_model_list_props_names_another_model", ProtocolOpenAI, "qwen3",
			map[string]string{
				"GET /v1/models":        `{"object":"list","data":[]}`,
				"GET /props?model=qwen3": `{"default_generation_settings":{"n_ctx":24576},"total_slots":1,"model_alias":"harrier-oss-v1-0.6b"}`,
			},
			WindowDiscovery{Reason: "not_listed"}},
		{"listed_but_props_names_another_model", ProtocolOpenAI, "qwen3",
			map[string]string{
				"GET /v1/models":        `{"data":[{"id":"qwen3"}]}`,
				"GET /props?model=qwen3": `{"default_generation_settings":{"n_ctx":24576},"total_slots":1,"model_alias":"harrier-oss-v1-0.6b"}`,
			},
			WindowDiscovery{Reason: "not_listed"}},
		{"no_model_list_props_names_the_model", ProtocolOpenAI, "qwen3",
			map[string]string{
				"GET /v1/models":        `404:{"error":"not found"}`,
				"GET /props?model=qwen3": `{"default_generation_settings":{"n_ctx":8192},"total_slots":1,"model_alias":"qwen3"}`,
			},
			WindowDiscovery{Tokens: 8192, Source: WindowSourceLlamaCpp}},
		{"no_model_list_props_without_alias", ProtocolOpenAI, "qwen3",
			map[string]string{
				"GET /v1/models":        `404:{"error":"not found"}`,
				"GET /props?model=qwen3": `{"default_generation_settings":{"n_ctx":8192},"total_slots":1}`,
			},
			WindowDiscovery{Tokens: 8192, Source: WindowSourceLlamaCpp}},
		{"router_props_without_model_is_no_window", ProtocolOpenAI, "harrier-oss-v1-0.6b",
			map[string]string{
				"GET /v1/models":                      llamaRouterModels,
				"GET /props?model=harrier-oss-v1-0.6b": llamaRouterPropsBare,
			},
			WindowDiscovery{Reason: "no_field"}},
		{"listed_without_a_window", ProtocolOpenAI, "m",
			map[string]string{"GET /v1/models": `{"data":[{"id":"m"}]}`},
			WindowDiscovery{Reason: "no_field"}},
		{"not_listed", ProtocolOpenAI, "Qwen4-35B-A3B-Spark",
			map[string]string{"GET /v1/models": llamaRouterModels},
			WindowDiscovery{Reason: "not_listed"}},
		// #708: http_status_404 means that BOTH paths are missing. A list that
		// was read and is empty names no model, and a /props that answers
		// something else than 404 is a path that is there.
		{"both_paths_missing", ProtocolOpenAI, "m",
			map[string]string{},
			WindowDiscovery{Reason: ReasonNoEndpoint}},
		{"empty_list_and_no_props", ProtocolOpenAI, "m",
			map[string]string{"GET /v1/models": `{"object":"list","data":null}`},
			WindowDiscovery{Reason: "not_listed"}},
		{"no_list_and_a_broken_props", ProtocolOpenAI, "m",
			map[string]string{"GET /props?model=m": `<html>`},
			WindowDiscovery{Reason: "bad_body"}},
		{"ollama_modelfile_serving_context_length", ProtocolOllama, "all-minilm",
			map[string]string{"POST /api/show": ollamaShowMinilm},
			WindowDiscovery{Tokens: 256, Source: WindowSourceOllamaRun, Limit: 512}},
		{"ollama_modelfile_parameters_only", ProtocolOllama, "m",
			map[string]string{"POST /api/show": `{"parameters":"temperature 0.6\nnum_ctx 16384\nstop \"x\"","model_info":{"general.architecture":"qwen3","qwen3.context_length":40960}}`},
			WindowDiscovery{Tokens: 16384, Source: WindowSourceOllamaRun, Limit: 40960}},
		{"ollama_loaded_model", ProtocolOllama, "smollm:135m",
			map[string]string{"POST /api/show": ollamaShowSmollm, "GET /api/ps": ollamaPSSmollm},
			WindowDiscovery{Tokens: 2048, Source: WindowSourceOllamaPS, Limit: 2048}},
		{"ollama_untagged_name_matches_latest", ProtocolOllama, "all-minilm",
			map[string]string{
				"POST /api/show": `{"parameters":"","model_info":{}}`,
				"GET /api/ps":    `{"models":[{"name":"all-minilm:latest","model":"all-minilm:latest","context_length":512}]}`,
			},
			WindowDiscovery{Tokens: 512, Source: WindowSourceOllamaPS}},
		{"ollama_not_loaded_names_the_trained_limit_only", ProtocolOllama, "smollm:135m",
			map[string]string{"POST /api/show": ollamaShowSmollm, "GET /api/ps": `{"models":[]}`},
			WindowDiscovery{Reason: "not_loaded", Limit: 2048}},
		{"ollama_model_not_pulled", ProtocolOllama, "no-such-model",
			map[string]string{"POST /api/show": "404:" + ollamaShow404, "GET /api/tags": `{"models":[]}`},
			WindowDiscovery{Reason: "not_served"}},
		// #708: a server without Ollama's paths, or a base_url with a wrong
		// path, answers /api/show with a 404 too; its /api/tags tells it from
		// an Ollama that lacks the model.
		{"ollama_paths_missing", ProtocolOllama, "qwen3",
			map[string]string{"POST /api/show": "404:not found"},
			WindowDiscovery{Reason: ReasonNoEndpoint}},
		// #708: a list entry's aliases name its model. A llama.cpp router
		// starts the model under its id, so its /props answers
		// model_alias=<id> to a row that names an alias (server-models.cpp
		// get_meta, update_args); a single server names its first --alias as
		// the id and lists the others (server-context.cpp
		// get_res_model_info).
		{"llamacpp_router_alias", ProtocolOpenAI, "embedder",
			map[string]string{
				"GET /v1/models":           `{"data":[{"id":"harrier-oss-v1-0.6b","aliases":["embedder"]},{"id":"qwen3","aliases":[]}]}`,
				"GET /props?model=embedder": llamaRouterPropsHarrier,
			},
			WindowDiscovery{Tokens: 24576, Source: WindowSourceLlamaCpp}},
		{"llamacpp_router_alias_not_loaded", ProtocolOpenAI, "embedder",
			map[string]string{"GET /v1/models": `{"data":[{"id":"harrier-oss-v1-0.6b","aliases":["embedder"]},{"id":"qwen3","aliases":[]}]}`},
			WindowDiscovery{Reason: "no_field"}},
		{"llamacpp_single_server_second_alias", ProtocolOpenAI, "qwen3",
			map[string]string{
				"GET /v1/models":        `{"data":[{"id":"big","aliases":["big","qwen3"]}]}`,
				"GET /props?model=qwen3": `{"default_generation_settings":{"n_ctx":8192},"total_slots":4,"model_alias":"big"}`,
			},
			WindowDiscovery{Tokens: 8192, Source: WindowSourceLlamaCpp}},
		{"alias_but_props_names_another_model", ProtocolOpenAI, "embedder",
			map[string]string{
				"GET /v1/models":           `{"data":[{"id":"harrier-oss-v1-0.6b","aliases":["embedder"]},{"id":"qwen3","aliases":["chat"]}]}`,
				"GET /props?model=embedder": `{"default_generation_settings":{"n_ctx":8192},"total_slots":1,"model_alias":"qwen3"}`,
			},
			WindowDiscovery{Reason: "not_listed"}},
		{"alias_with_max_model_len", ProtocolOpenAI, "fast",
			map[string]string{"GET /v1/models": `{"data":[{"id":"a","aliases":["slow"],"max_model_len":1024},{"id":"b","aliases":["fast"],"max_model_len":32768}]}`},
			WindowDiscovery{Tokens: 32768, Source: WindowSourceModelList}},
		// An "aliases" of another shape is no alias and costs nothing else.
		{"aliases_of_another_shape", ProtocolOpenAI, "m",
			map[string]string{"GET /v1/models": `{"data":[{"id":"m","aliases":{"x":1},"max_model_len":32768},{"id":"n","aliases":"m"}]}`},
			WindowDiscovery{Tokens: 32768, Source: WindowSourceModelList}},
		// A window written as a float is one (#708); a value that is no count
		// is none and does not cost the list the model.
		{"window_as_a_float", ProtocolOpenAI, "m",
			map[string]string{"GET /v1/models": `{"data":[{"id":"m","max_model_len":32768.0}]}`},
			WindowDiscovery{Tokens: 32768, Source: WindowSourceModelList}},
		{"window_that_is_no_count", ProtocolOpenAI, "m",
			map[string]string{"GET /v1/models": `{"data":[{"id":"m","max_model_len":"32k"},{"id":"n"}]}`},
			WindowDiscovery{Reason: "no_field"}},
		{"half_a_token_is_no_count", ProtocolOpenAI, "m",
			map[string]string{"GET /v1/models": `{"data":[{"id":"m","max_model_len":4096.5},{"id":"n"}]}`},
			WindowDiscovery{Reason: "no_field"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newWindowStandIn(t, c.routes)
			b := &Backend{Host: s.srv.URL, Protocol: c.protocol, ProviderClass: ProviderGeneric, APIKey: "k"}
			got := DiscoverWindow(context.Background(), b, c.model)
			if got != c.want {
				t.Errorf("DiscoverWindow = %+v, want %+v (requests %v)", got, c.want, s.requests())
			}
		})
	}
}

// The row's key travels as on its wire, and /api/show names the model.
func TestDiscoverWindowCarriesTheRowsKeyAndModel(t *testing.T) {
	s := newWindowStandIn(t, map[string]string{"POST /api/show": ollamaShowMinilm})
	b := &Backend{Host: s.srv.URL, Protocol: ProtocolOllama, APIKey: "sk-test"}
	if got := DiscoverWindow(context.Background(), b, "all-minilm"); got.Tokens != 256 {
		t.Fatalf("DiscoverWindow = %+v", got)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.auth) != 1 || s.auth[0] != "Bearer sk-test" {
		t.Errorf("Authorization = %v, want the row's key", s.auth)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(s.bodies[0]), &body); err != nil || body["model"] != "all-minilm" {
		t.Errorf("/api/show body = %q, want the model", s.bodies[0])
	}
}

// A wire without a discovery source asks nothing; an unreachable server and an
// empty model name are reasons, never a window.
func TestDiscoverWindowWithoutAnAnswer(t *testing.T) {
	s := newWindowStandIn(t, map[string]string{"GET /v1/models": sglangModels})
	for _, b := range []*Backend{
		{Host: s.srv.URL, Protocol: ProtocolAnthropic},
		{Host: s.srv.URL, Protocol: ProtocolOpenAI, ProviderClass: ProviderOpenRouter},
		{Host: s.srv.URL, Protocol: ProtocolOpenAI, ProviderClass: ProviderCtx},
	} {
		if got := DiscoverWindow(context.Background(), b, "Qwen4-35B-A3B-Spark"); got != (WindowDiscovery{Reason: "no_discovery"}) {
			t.Errorf("%s/%s: DiscoverWindow = %+v, want no_discovery", b.Protocol, b.ProviderClass, got)
		}
	}
	if n := len(s.requests()); n != 0 {
		t.Errorf("a wire without a source sent %d requests", n)
	}
	if got := DiscoverWindow(context.Background(), &Backend{Host: s.srv.URL, Protocol: ProtocolOpenAI}, " "); got.Reason != "no_model" {
		t.Errorf("empty model: %+v", got)
	}
	deadURL := testrefused.URL(t)
	for _, p := range []Protocol{ProtocolOpenAI, ProtocolOllama} {
		got := DiscoverWindow(context.Background(), &Backend{Host: deadURL, Protocol: p}, "m")
		if got.Tokens != 0 || got.Reason != "unreachable" {
			t.Errorf("%s on a dead host: %+v, want unreachable", p, got)
		}
	}
}

func TestServedModelsListsTheServersModels(t *testing.T) {
	s := newWindowStandIn(t, map[string]string{
		"GET /v1/models": llamaRouterModels,
		"GET /api/tags":  `{"models":[{"name":"all-minilm:latest"},{"name":"smollm:135m"}]}`,
	})
	got, reason := ServedModels(context.Background(), &Backend{Host: s.srv.URL, Protocol: ProtocolOpenAI})
	if reason != "" || !slices.Equal(got, []string{"harrier-oss-v1-0.6b", "qwen3-embedding-8b"}) {
		t.Errorf("openai: %v %q", got, reason)
	}
	got, reason = ServedModels(context.Background(), &Backend{Host: s.srv.URL, Protocol: ProtocolOllama})
	if reason != "" || !slices.Equal(got, []string{"all-minilm:latest", "smollm:135m"}) {
		t.Errorf("ollama: %v %q", got, reason)
	}
	aliased := newWindowStandIn(t, map[string]string{
		"GET /v1/models": `{"data":[{"id":"big","aliases":["big","qwen3"]},{"id":"harrier-oss-v1-0.6b","aliases":["embedder"]}]}`,
	})
	got, reason = ServedModels(context.Background(), &Backend{Host: aliased.srv.URL, Protocol: ProtocolOpenAI})
	if reason != "" || !slices.Equal(got, []string{"big", "qwen3", "harrier-oss-v1-0.6b", "embedder"}) {
		t.Errorf("aliases: %v %q, want every name the server answers to, each once", got, reason)
	}
	for _, window := range []string{"32768.0", `"32k"`, "null", "[1]", "-1"} {
		other := newWindowStandIn(t, map[string]string{
			"GET /v1/models": `{"data":[{"id":"qwen3","max_model_len":` + window + `},{"id":"harrier-oss-v1-0.6b"}]}`,
		})
		got, reason = ServedModels(context.Background(), &Backend{Host: other.srv.URL, Protocol: ProtocolOpenAI})
		if reason != "" || !slices.Equal(got, []string{"qwen3", "harrier-oss-v1-0.6b"}) {
			t.Errorf("max_model_len %s: %v %q, want the list whatever the window reads", window, got, reason)
		}
	}
	if _, reason := ServedModels(context.Background(), &Backend{Host: s.srv.URL, Protocol: ProtocolAnthropic}); reason != "no_discovery" {
		t.Errorf("anthropic: reason %q, want no_discovery", reason)
	}
}

func TestOllamaSameModel(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"all-minilm", "all-minilm:latest", true},
		{"all-minilm:latest", "all-minilm", true},
		{"smollm:135m", "smollm:135m", true},
		{"smollm:135m", "smollm", false},
		{"library/qwen3", "library/qwen3:latest", true},
		{"host:5000/ns/m", "host:5000/ns/m:latest", true},
		{"", "", false},
	} {
		if got := OllamaSameModel(c.a, c.b); got != c.want {
			t.Errorf("OllamaSameModel(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
