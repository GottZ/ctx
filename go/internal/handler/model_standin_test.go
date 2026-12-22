package handler

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// modelStandIn is a model server for the probe and seed tests of #701: the
// ollama wire (/api/show, /api/ps, /api/tags, /api/chat, /api/embed) or the
// openai wire (/v1/models, /props, /v1/chat/completions, /v1/embeddings). It
// serves the chat and embed models it is given and answers every other name
// the way the engines do — Ollama 404 "model … not found", a llama.cpp router
// 400 "model '…' not found" (both answers read from running servers on
// 2026-12-17). Its window answers are the engines' too: an Ollama Modelfile
// num_ctx, the context_length /api/ps shows for a model Ollama has loaded
// (loaded by a chat, as Ollama does), llama.cpp's /props n_ctx, vLLM/SGLang's
// max_model_len.
type modelStandIn struct {
	t        *testing.T
	srv      *httptest.Server
	protocol string // "ollama" or "openai"

	chat, embed map[string]bool

	// window answers; a zero value names none.
	modelfileNumCtx map[string]int // ollama: /api/show parameters num_ctx
	runCtx          int            // ollama: /api/ps context_length of a loaded model
	maxModelLen     map[string]int // openai: /v1/models max_model_len
	propsNCtx       map[string]int // openai: /props?model= n_ctx
	// aliases maps an alias to the served id it stands for (openai: a
	// llama.cpp router's preset). Requests by it are answered, /v1/models
	// lists it, and /props names the id as model_alias, as the router does.
	aliases map[string]string

	// requireKey, when set, answers 401 to every request without
	// "Authorization: Bearer <requireKey>", as a keyed engine does.
	requireKey string
	// rootStatus, when set, is the status of GET / — a vLLM server answers
	// 404 there (FastAPI, no route), as does a llama.cpp server without its
	// web UI.
	rootStatus int

	mu       sync.Mutex
	loaded   map[string]bool
	requests []string
	// auths is the Authorization header of every request ("" = none), in
	// the order of requests.
	auths []string
	// chatNumCtx is options.num_ctx of every /api/chat (0 = none sent).
	chatNumCtx []int
}

func newModelStandIn(t *testing.T, protocol string, chat, embed []string) *modelStandIn {
	t.Helper()
	m := &modelStandIn{t: t, protocol: protocol, chat: map[string]bool{}, embed: map[string]bool{},
		modelfileNumCtx: map[string]int{}, maxModelLen: map[string]int{}, propsNCtx: map[string]int{},
		loaded: map[string]bool{}}
	for _, c := range chat {
		m.chat[c] = true
	}
	for _, e := range embed {
		m.embed[e] = true
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.route))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *modelStandIn) URL() string { return m.srv.URL }

func (m *modelStandIn) seen() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.requests...)
}

func (m *modelStandIn) authHeaders() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.auths...)
}

func (m *modelStandIn) numCtxSent() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int(nil), m.chatNumCtx...)
}

// known resolves a requested name to a served one (Ollama completes a name
// without a tag with ":latest").
func (m *modelStandIn) known(set map[string]bool, name string) (string, bool) {
	if set[name] {
		return name, true
	}
	if m.protocol == "ollama" {
		for k := range set {
			if strings.TrimSuffix(k, ":latest") == strings.TrimSuffix(name, ":latest") {
				return k, true
			}
		}
	}
	return "", false
}

func (m *modelStandIn) route(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Model   string         `json:"model"`
		Options map[string]any `json:"options"`
	}
	_ = json.Unmarshal(body, &req)
	if req.Model == "" {
		req.Model = r.URL.Query().Get("model")
	}
	m.mu.Lock()
	m.requests = append(m.requests, r.Method+" "+r.URL.Path+" "+req.Model)
	m.auths = append(m.auths, r.Header.Get("Authorization"))
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if m.requireKey != "" && r.Header.Get("Authorization") != "Bearer "+m.requireKey {
		w.WriteHeader(http.StatusUnauthorized)
		standInWrite(w, map[string]any{"error": "unauthorized"})
		return
	}
	if id := m.aliases[req.Model]; id != "" {
		req.Model = id
	}
	switch m.protocol + " " + r.Method + " " + r.URL.Path {
	case "ollama POST /api/show":
		name, ok := m.known(m.chat, req.Model)
		if !ok {
			name, ok = m.known(m.embed, req.Model)
		}
		if !ok {
			m.notFound(w, req.Model)
			return
		}
		params := "temperature 0.6"
		if n := m.modelfileNumCtx[name]; n > 0 {
			params += "\nnum_ctx " + strconv.Itoa(n)
		}
		standInWrite(w, map[string]any{"parameters": params,
			"model_info": map[string]any{"general.architecture": "qwen3", "qwen3.context_length": 40960}})
	case "ollama GET /api/ps":
		m.mu.Lock()
		var models []map[string]any
		for name := range m.loaded {
			models = append(models, map[string]any{"name": name, "model": name, "context_length": m.runCtx})
		}
		m.mu.Unlock()
		standInWrite(w, map[string]any{"models": models})
	case "ollama GET /api/tags":
		var models []map[string]any
		for name := range m.chat {
			models = append(models, map[string]any{"name": name})
		}
		for name := range m.embed {
			models = append(models, map[string]any{"name": name})
		}
		standInWrite(w, map[string]any{"models": models})
	case "ollama POST /api/chat":
		name, ok := m.known(m.chat, req.Model)
		if !ok {
			m.notFound(w, req.Model)
			return
		}
		n, _ := req.Options["num_ctx"].(float64)
		m.mu.Lock()
		m.loaded[name] = true
		m.chatNumCtx = append(m.chatNumCtx, int(n))
		m.mu.Unlock()
		standInWrite(w, map[string]any{"model": name, "message": map[string]any{"role": "assistant", "content": standInAnswer},
			"done": true, "done_reason": "stop", "eval_count": 1, "prompt_eval_count": 5})
	case "ollama POST /api/embed":
		if _, ok := m.known(m.embed, req.Model); !ok {
			m.notFound(w, req.Model)
			return
		}
		standInWrite(w, map[string]any{"embeddings": [][]float64{standInVector()}, "prompt_eval_count": 1})
	case "openai GET /v1/models":
		aliasesOf := func(id string) []string {
			out := []string{}
			for a, target := range m.aliases {
				if target == id {
					out = append(out, a)
				}
			}
			return out
		}
		var data []map[string]any
		for name := range m.chat {
			e := map[string]any{"id": name, "object": "model", "aliases": aliasesOf(name)}
			if n := m.maxModelLen[name]; n > 0 {
				e["max_model_len"] = n
			}
			data = append(data, e)
		}
		for name := range m.embed {
			data = append(data, map[string]any{"id": name, "object": "model", "aliases": aliasesOf(name)})
		}
		standInWrite(w, map[string]any{"object": "list", "data": data})
	case "openai GET /props":
		if n := m.propsNCtx[req.Model]; n > 0 {
			props := map[string]any{"default_generation_settings": map[string]any{"n_ctx": n}, "total_slots": 1}
			if len(m.aliases) > 0 {
				props["model_alias"] = req.Model
			}
			standInWrite(w, props)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"File Not Found","type":"not_found_error"}}`))
	case "openai POST /v1/chat/completions":
		if !m.chat[req.Model] {
			m.notFound(w, req.Model)
			return
		}
		standInWrite(w, map[string]any{"model": req.Model, "choices": []map[string]any{{"index": 0,
			"message": map[string]any{"role": "assistant", "content": standInAnswer}, "finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 1, "total_tokens": 6}})
	case "openai POST /v1/embeddings":
		if !m.embed[req.Model] {
			m.notFound(w, req.Model)
			return
		}
		standInWrite(w, map[string]any{"data": []map[string]any{{"index": 0, "embedding": standInVector()}},
			"usage": map[string]any{"prompt_tokens": 1}})
	case "ollama GET /", "openai GET /":
		if m.rootStatus != 0 {
			w.WriteHeader(m.rootStatus)
			_, _ = w.Write([]byte(`{"detail":"Not Found"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}
}

// notFound is each engine's answer to a model it does not serve.
func (m *modelStandIn) notFound(w http.ResponseWriter, model string) {
	if m.protocol == "ollama" {
		w.WriteHeader(http.StatusNotFound)
		standInWrite(w, map[string]any{"error": "model '" + model + "' not found"})
		return
	}
	w.WriteHeader(http.StatusBadRequest)
	standInWrite(w, map[string]any{"error": map[string]any{"code": 400, "message": "model '" + model + "' not found", "type": "invalid_request_error"}})
}

// standInAnswer is what the stand-in's chat model says.
const standInAnswer = "The stand-in model answers from the sources."

// standInVector is a 1024-dimension embedding that passes embed's quality
// gate (no constant, no zero vector).
func standInVector() []float64 {
	v := make([]float64, 1024)
	for i := range v {
		v[i] = math.Sin(float64(i+1) * 0.37)
	}
	return v
}

func standInWrite(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
