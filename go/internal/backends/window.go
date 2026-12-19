package backends

// Window discovery (issue #701): the context window a row's server says it
// runs a model with, read from the server itself so `ctx backends seed` and
// `ctx init` can DECLARE it on the row (num_ctx) instead of leaving it empty.
//
// Why this exists: a chat row without a declared window refuses every
// synthesis (promptguard.ErrUndeclaredWindow, decision E10 — fail-closed, no
// compiled-in rate value). The runtime discovers windows only for
// openrouter-class rows (llm/autowindow.go). Every other row needs num_ctx,
// and the first-run paths wrote none: the seed shorthand and init's
// ollama/openai branch produced a store that answered no question.
//
// What this is NOT: a runtime fallback. The value is read once, shown to the
// operator and written into the row like a typed one; the synthesis path keeps
// reading num_ctx only. A server that says nothing yields Tokens 0 — never a
// guess. The sources, in the order they are asked:
//
//   - openai wire (vLLM, SGLang): GET /v1/models, data[].max_model_len of the
//     row's model — the engine's --max-model-len / --context-length; in a
//     list of exactly one entry, that entry's whatever its id (the vision
//     probe's rule, #732; metadata.model_list "exact" turns it off).
//   - openai wire (llama.cpp): GET /props?model=<model>,
//     default_generation_settings.n_ctx — the window of ONE slot (ctx-size,
//     divided by --parallel without a unified KV cache). The model parameter
//     selects the model on a router and is IGNORED by a single-model server,
//     which answers with the window of the one model it runs: the answer
//     counts only when /v1/models lists the row's model (or lists nothing),
//     or /props names it as model_alias — and never when /props names
//     another model as model_alias. A chat row pointed at a server that runs
//     only harrier would otherwise be declared with harrier's window.
//   - ollama wire: POST /api/show — the num_ctx the model's Modelfile sets
//     (serving_context_length, or the num_ctx line of parameters); else
//     GET /api/ps, context_length of the loaded model — what Ollama runs it
//     with when no num_ctx is sent (its own default, capped by the model's
//     trained length). The trained length (model_info <arch>.context_length)
//     is never the answer: ctx SENDS num_ctx to Ollama, and Ollama reserves
//     memory for the window it is sent, so the trained maximum would turn a
//     small default into the model's whole context on every call. It is
//     reported as Limit, for the operator.
//
// Every request carries the row's key and extra_headers and goes through the
// probe's client pair (the capability probe's, capClients), so a tenant row is
// discovered through the SSRF guard exactly like its inference.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Window sources: where a discovered window came from (WindowDiscovery.Source).
const (
	WindowSourceModelList = "openai:/v1/models max_model_len"
	WindowSourceLlamaCpp  = "llamacpp:/props default_generation_settings.n_ctx"
	WindowSourceOllamaRun = "ollama:/api/show num_ctx"
	WindowSourceOllamaPS  = "ollama:/api/ps context_length"

	// WindowSourceModelListOnly is the same field of a list with exactly one
	// entry under another id than the row's model (#732): the window of the
	// one model the server runs.
	WindowSourceModelListOnly = "openai:/v1/models max_model_len of the only listed model"
)

// WindowProbeTimeout bounds one discovery (every request of it together).
const WindowProbeTimeout = 10 * time.Second

// WindowDiscovery is what a server said about the window of one model.
type WindowDiscovery struct {
	// Tokens is the window in tokens; 0 = the server named none.
	Tokens int `json:"tokens"`
	// Source is one of the WindowSource* constants when Tokens > 0.
	Source string `json:"source,omitempty"`
	// Reason is the value-free class of an empty answer: no_discovery (a wire
	// without a source: anthropic, a ctx peer, openrouter — whose windows the
	// runtime resolves per request), not_served (the server does not know the
	// model), not_loaded (Ollama names no window until the model runs),
	// not_listed (the server's list or its /props names other models than
	// the row's), no_field, unreachable, timeout, http_status_<n>, bad_body,
	// body_too_large, no_model. Never a URL or a body excerpt.
	Reason string `json:"reason,omitempty"`
	// Limit is the model's trained maximum where the server names it next to
	// a missing window (Ollama's model_info) — information, never a window.
	Limit int `json:"limit,omitempty"`
}

// DiscoverWindow asks b's server for the window it runs model with. It never
// fails: an unanswered question is a WindowDiscovery with Tokens 0 and a
// Reason.
func DiscoverWindow(ctx context.Context, b *Backend, model string) WindowDiscovery {
	if strings.TrimSpace(model) == "" {
		return WindowDiscovery{Reason: "no_model"}
	}
	ctx, cancel := context.WithTimeout(ctx, WindowProbeTimeout)
	defer cancel()
	base := strings.TrimRight(b.Host, "/")
	switch {
	case b.Protocol == ProtocolOllama:
		return ollamaWindow(ctx, b, base, model)
	case capProbeKind(b) == "engine":
		return engineWindow(ctx, b, base, model)
	}
	return WindowDiscovery{Reason: "no_discovery"}
}

// windowListEntry is one entry of GET /v1/models as window discovery reads it.
type windowListEntry struct {
	ID          string `json:"id"`
	MaxModelLen int    `json:"max_model_len"`
}

// listedWindow is the window the model list names for model (Tokens 0: none)
// and whether the list names model by its id. A list of exactly one model
// under another id names the window of the model the server runs, the
// vision probe's rule (modelListVision, #732): the window the row's requests
// get, or none, when the server checks the name and refuses them all. It
// has its own source, so the operator sees it was not the row's id; a row
// whose server lists only the model it has loaded opts out (exact,
// ExactModelList). The list alone decides that: /props keeps its own
// evidence (engineWindow).
func listedWindow(data []windowListEntry, model string, exact bool) (WindowDiscovery, bool) {
	listed := false
	for _, m := range data {
		if m.ID != model {
			continue
		}
		listed = true
		if m.MaxModelLen > 0 {
			return WindowDiscovery{Tokens: m.MaxModelLen, Source: WindowSourceModelList}, true
		}
	}
	if !listed && len(data) == 1 && data[0].MaxModelLen > 0 && !exact {
		return WindowDiscovery{Tokens: data[0].MaxModelLen, Source: WindowSourceModelListOnly}, false
	}
	return WindowDiscovery{}, listed
}

// engineWindow is the openai wire: the model list first (vLLM, SGLang), then
// llama.cpp's /props.
func engineWindow(ctx context.Context, b *Backend, base, model string) WindowDiscovery {
	var list struct {
		Data []windowListEntry `json:"data"`
	}
	listed := false
	listReason := capGET(ctx, b, base+"/v1/models", capModelListBodyCap, &list)
	if listReason == "" {
		var w WindowDiscovery
		if w, listed = listedWindow(list.Data, model, b.ExactModelList()); w.Tokens > 0 {
			return w
		}
	}
	if listReason == "timeout" {
		return WindowDiscovery{Reason: listReason}
	}
	var props struct {
		Settings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		ModelAlias string `json:"model_alias"`
	}
	propsReason := capGET(ctx, b, base+"/props?model="+url.QueryEscape(model), capEngineBodyCap, &props)
	// The model the window belongs to is the row's: listed by the server, or
	// named by /props itself, or the server lists nothing to tell. A /props
	// that names ANOTHER model speaks for that model, whatever the list says
	// or fails to say (#704 review: /v1/models answering 404 let harrier's
	// window through as a chat model's).
	otherModel := props.ModelAlias != "" && props.ModelAlias != model
	ownModel := !otherModel && (listed || props.ModelAlias == model || listReason != "" || len(list.Data) == 0)
	switch {
	case propsReason == "" && props.Settings.NCtx > 0 && ownModel:
		return WindowDiscovery{Tokens: props.Settings.NCtx, Source: WindowSourceLlamaCpp}
	case propsReason == "" && props.Settings.NCtx > 0:
		return WindowDiscovery{Reason: "not_listed"}
	case propsReason == "":
		return WindowDiscovery{Reason: "no_field"}
	case listReason == "" && listed:
		return WindowDiscovery{Reason: "no_field"}
	case listReason == "" && len(list.Data) > 0:
		return WindowDiscovery{Reason: "not_listed"}
	case listReason == "":
		return WindowDiscovery{Reason: propsReason}
	}
	return WindowDiscovery{Reason: listReason}
}

// ollamaWindow is the ollama wire: the Modelfile's num_ctx, else the window
// of the loaded model.
func ollamaWindow(ctx context.Context, b *Backend, base, model string) WindowDiscovery {
	body, _ := json.Marshal(map[string]string{"model": model})
	var show struct {
		Parameters           string         `json:"parameters"`
		ServingContextLength int            `json:"serving_context_length"`
		ModelInfo            map[string]any `json:"model_info"`
	}
	switch r := capRequest(ctx, b, http.MethodPost, base+"/api/show", body, capEngineBodyCap, &show); r {
	case "":
	case "http_status_404":
		return WindowDiscovery{Reason: "not_served"}
	default:
		return WindowDiscovery{Reason: r}
	}
	limit := trainedLength(show.ModelInfo)
	if show.ServingContextLength > 0 {
		return WindowDiscovery{Tokens: show.ServingContextLength, Source: WindowSourceOllamaRun, Limit: limit}
	}
	if n := parameterNumCtx(show.Parameters); n > 0 {
		return WindowDiscovery{Tokens: n, Source: WindowSourceOllamaRun, Limit: limit}
	}
	var ps struct {
		Models []struct {
			Name          string `json:"name"`
			Model         string `json:"model"`
			ContextLength int    `json:"context_length"`
		} `json:"models"`
	}
	if r := capGET(ctx, b, base+"/api/ps", capEngineBodyCap, &ps); r != "" {
		return WindowDiscovery{Reason: r, Limit: limit}
	}
	for _, m := range ps.Models {
		if (OllamaSameModel(m.Name, model) || OllamaSameModel(m.Model, model)) && m.ContextLength > 0 {
			return WindowDiscovery{Tokens: m.ContextLength, Source: WindowSourceOllamaPS, Limit: limit}
		}
	}
	return WindowDiscovery{Reason: "not_loaded", Limit: limit}
}

// OllamaSameModel reports whether two Ollama model names name one model:
// Ollama completes a name without a tag with ":latest" (`all-minilm` runs and
// lists as `all-minilm:latest`).
func OllamaSameModel(a, b string) bool {
	norm := func(s string) string {
		if s != "" && !strings.Contains(s[strings.LastIndex(s, "/")+1:], ":") {
			return s + ":latest"
		}
		return s
	}
	return a != "" && norm(a) == norm(b)
}

// parameterNumCtx reads the num_ctx line of /api/show's parameters text
// ("num_ctx                        256"); 0 when there is none.
func parameterNumCtx(params string) int {
	for _, line := range strings.Split(params, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "num_ctx" {
			if n, err := strconv.Atoi(f[1]); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// trainedLength is model_info's <general.architecture>.context_length.
func trainedLength(info map[string]any) int {
	arch, _ := info["general.architecture"].(string)
	if arch == "" {
		return 0
	}
	if v, ok := info[arch+".context_length"].(float64); ok && v > 0 {
		return int(v)
	}
	return 0
}

// ServedModels lists the models b's server says it serves: data[].id of
// /v1/models on the openai wire, models[].name of /api/tags on the ollama
// wire. The second value is the value-free reason when the list could not be
// read (then the first is nil); no_discovery on a wire without a list.
//
// A list is evidence only where the engine checks the name: SGLang and a
// single-model llama.cpp server answer every model name with the one model
// they run, so a name missing from their list is still answered. Callers name
// a missing model only next to a failed request.
func ServedModels(ctx context.Context, b *Backend) ([]string, string) {
	ctx, cancel := context.WithTimeout(ctx, WindowProbeTimeout)
	defer cancel()
	base := strings.TrimRight(b.Host, "/")
	switch {
	case b.Protocol == ProtocolOllama:
		var tags struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if r := capGET(ctx, b, base+"/api/tags", capModelListBodyCap, &tags); r != "" {
			return nil, r
		}
		out := make([]string, 0, len(tags.Models))
		for _, m := range tags.Models {
			out = append(out, m.Name)
		}
		return out, ""
	case capProbeKind(b) == "engine":
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if r := capGET(ctx, b, base+"/v1/models", capModelListBodyCap, &list); r != "" {
			return nil, r
		}
		out := make([]string, 0, len(list.Data))
		for _, m := range list.Data {
			out = append(out, m.ID)
		}
		return out, ""
	}
	return nil, "no_discovery"
}
