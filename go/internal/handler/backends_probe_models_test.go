package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testrefused"
)

// probeTestAnswer is the part of a backend-test answer these tests read —
// decoded from the wire, as a client reads it.
type probeTestAnswer struct {
	Success   bool              `json:"success"`
	Reachable bool              `json:"reachable"`
	Checks    map[string]string `json:"checks"`
	Models    []struct {
		Model        string   `json:"model"`
		Replaces     []string `json:"replaces"`
		Kind         string   `json:"kind"`
		Roles        []string `json:"roles"`
		Check        string   `json:"check"`
		Served       *bool    `json:"served"`
		ServedModels []string `json:"served_models"`
	} `json:"models"`
	Window *struct {
		Declared     int         `json:"declared"`
		Tokens       int         `json:"tokens"`
		Source       string      `json:"source"`
		Reason       string      `json:"reason"`
		Limit        int         `json:"limit"`
		Fallback     int         `json:"fallback"`
		ServedModels []string    `json:"served_models"`
		Auto         *autoWindow `json:"auto"`
	} `json:"window"`
	Probe   string `json:"probe"`
	Model   string `json:"model"`
	Check   string `json:"check"`
	Failure string `json:"failure"`
}

// probeManage runs one manage request through a handler WITH a dispatch
// admitter (the probes' wire calls are admitted, I-D1) and an optional config
// store.
func probeManage(t *testing.T, bp *backends.Pool, cfg ConfigStore, body any) probeTestAnswer {
	t.Helper()
	jsonBody, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	h := NewManageHandler(nil, cfg, nil, bp, nil, nil, nil, nil)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	h.SetAdmitter(d)
	req := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(jsonBody))
	req = req.WithContext(context.WithValue(req.Context(), authResultKey, adminAR()))
	rec := httptest.NewRecorder()
	h.HandleManage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out probeTestAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("answer: %v (%s)", err, rec.Body.String())
	}
	return out
}

func standInPool(rows ...backends.Backend) *backends.Pool {
	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest(rows)
	return bp
}

func chatRow(id, host string, protocol backends.Protocol, model string) backends.Backend {
	return backends.Backend{ID: id, Name: id, Host: host, Protocol: protocol, ProviderClass: backends.ProviderGeneric,
		Trust: backends.TrustFull, Enabled: true, Scope: backends.GlobalScope,
		Roles:    []string{backends.RoleSynthesis, backends.RoleTranslate, backends.RoleChat, backends.RoleDigest, backends.RoleDream},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: model}}}
}

// The probe of #701's third finding: a chat row on a server that serves only
// an embedding model answered reachable with base_url ok. probe "models" sends
// the one-token chat with the row's model and names it as not served, with
// what the server serves; the window it reports alongside says the same.
func TestBackendTestModelsNamesAModelTheServerDoesNotServe(t *testing.T) {
	router := newModelStandIn(t, "openai", nil, []string{"harrier-oss-v1-0.6b"})
	bp := standInPool(chatRow("chat-primary", router.URL(), backends.ProtocolOpenAI, "Qwen4-35B-A3B-Spark"))

	got := probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "chat-primary", "data": map[string]any{"probe": "models"}})
	if !got.Reachable || got.Checks["base_url"] != "ok" {
		t.Fatalf("fixture: the base URL must answer: %+v", got)
	}
	if len(got.Models) != 1 {
		t.Fatalf("models = %+v, want one chat model for the five chat roles", got.Models)
	}
	m := got.Models[0]
	if m.Model != "Qwen4-35B-A3B-Spark" || m.Kind != "chat" || len(m.Roles) != 5 {
		t.Errorf("model entry = %+v", m)
	}
	if m.Check != "error: bad_request" || m.Served == nil || *m.Served || !slices.Equal(m.ServedModels, []string{"harrier-oss-v1-0.6b"}) {
		t.Errorf("model entry = %+v, want the failed chat named as not served, with the served list", m)
	}
	if got.Checks["model_Qwen4-35B-A3B-Spark"] != "error: bad_request" {
		t.Errorf("checks = %v, want the probe-chat key next to the new field", got.Checks)
	}
	if got.Window == nil || got.Window.Declared != 0 || got.Window.Tokens != 0 || got.Window.Reason != "not_listed" ||
		!slices.Equal(got.Window.ServedModels, []string{"harrier-oss-v1-0.6b"}) {
		t.Errorf("window = %+v, want no window, not_listed, with the served list", got.Window)
	}
	if !slices.Contains(router.seen(), "POST /v1/chat/completions Qwen4-35B-A3B-Spark") {
		t.Errorf("the chat request was not sent with the row's model: %v", router.seen())
	}
}

// A serving row: one chat and one embed request, both ok, no served list, and
// the chat row's window as its server reports it next to the declared one.
func TestBackendTestModelsServingRow(t *testing.T) {
	srv := newModelStandIn(t, "openai", []string{"qwen3"}, []string{"qwen3-embedding"})
	srv.propsNCtx["qwen3"] = 24576
	chat := chatRow("chat", srv.URL(), backends.ProtocolOpenAI, "qwen3")
	chat.NumCtx = 16384
	embedRow := backends.Backend{ID: "embed", Name: "embed", Host: srv.URL(), Protocol: backends.ProtocolOpenAI,
		Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleEmbed, backends.RoleDreamEmbed},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "qwen3-embedding"}}}
	bp := standInPool(chat, embedRow)

	got := probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "chat", "data": map[string]any{"probe": "models"}})
	if len(got.Models) != 1 || got.Models[0].Check != "ok" || got.Models[0].Served != nil {
		t.Errorf("chat models = %+v", got.Models)
	}
	if got.Window == nil || got.Window.Declared != 16384 || got.Window.Tokens != 24576 || got.Window.Source != backends.WindowSourceLlamaCpp {
		t.Errorf("window = %+v, want declared 16384 next to the server's 24576", got.Window)
	}

	got = probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "embed", "data": map[string]any{"probe": "models"}})
	if len(got.Models) != 1 || got.Models[0].Kind != "embed" || got.Models[0].Check != "ok" ||
		!slices.Equal(got.Models[0].Roles, []string{backends.RoleEmbed, backends.RoleDreamEmbed}) {
		t.Errorf("embed models = %+v", got.Models)
	}
	if got.Window != nil {
		t.Errorf("an embed row has no chat window: %+v", got.Window)
	}
	if !slices.Contains(srv.seen(), "POST /v1/embeddings qwen3-embedding") {
		t.Errorf("no embedding request with the row's model: %v", srv.seen())
	}

	// The plain test is what it was: reachability, no model request.
	before := len(srv.seen())
	got = probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "chat"})
	if got.Models != nil || got.Window != nil || len(srv.seen()) != before+1 {
		t.Errorf("plain backend-test changed: %+v, requests %v", got, srv.seen()[before:])
	}
}

// probe "window" on an UNSAVED spec, the seed's question before it writes the
// chat row. On the ollama wire a model Ollama has not loaded names no window:
// the probe loads it with the one-token chat a first call would send — with
// no num_ctx, so Ollama runs its own default — and reads /api/ps again.
func TestBackendTestWindowOfAnUnsavedOllamaSpec(t *testing.T) {
	ollama := newModelStandIn(t, "ollama", []string{"qwen3:latest"}, nil)
	ollama.runCtx = 4096
	got := probeManage(t, standInPool(), nil, map[string]any{"action": "backend-test", "data": map[string]any{
		"probe": "window", "base_url": ollama.URL(), "protocol": "ollama",
		"model_map": map[string]any{"default": map[string]any{"model": "qwen3"}},
	}})
	if got.Failure != "" || got.Model != "qwen3" || got.Window == nil {
		t.Fatalf("answer = %+v", got)
	}
	if got.Window.Tokens != 4096 || got.Window.Source != backends.WindowSourceOllamaPS || got.Window.Limit != 40960 {
		t.Errorf("window = %+v, want 4096 from /api/ps with the trained 40960 as the limit", got.Window)
	}
	if got.Check != "ok" {
		t.Errorf("check = %q, want the loading chat's outcome", got.Check)
	}
	if sent := ollama.numCtxSent(); len(sent) != 1 || sent[0] != 0 {
		t.Errorf("num_ctx sent with the loading chat = %v, want none (Ollama's own default is what is read)", sent)
	}

	// A Modelfile window is read without loading anything.
	ollama2 := newModelStandIn(t, "ollama", []string{"qwen3:latest"}, nil)
	ollama2.modelfileNumCtx["qwen3:latest"] = 16384
	got = probeManage(t, standInPool(), nil, map[string]any{"action": "backend-test", "data": map[string]any{
		"probe": "window", "base_url": ollama2.URL(), "protocol": "ollama",
		"model_map": map[string]any{"default": map[string]any{"model": "qwen3"}},
	}})
	if got.Window == nil || got.Window.Tokens != 16384 || got.Window.Source != backends.WindowSourceOllamaRun || got.Check != "" {
		t.Errorf("answer = %+v, want the Modelfile's 16384 and no chat", got)
	}
	if slices.ContainsFunc(ollama2.seen(), func(s string) bool { return strings.HasPrefix(s, "POST /api/chat") }) {
		t.Errorf("a chat was sent although the Modelfile names the window: %v", ollama2.seen())
	}

	// A model Ollama does not have: not served, with what it has, no chat.
	got = probeManage(t, standInPool(), nil, map[string]any{"action": "backend-test", "data": map[string]any{
		"probe": "window", "base_url": ollama2.URL(), "protocol": "ollama",
		"model_map": map[string]any{"default": map[string]any{"model": "qwen9"}},
	}})
	if got.Window == nil || got.Window.Tokens != 0 || got.Window.Reason != "not_served" ||
		!slices.Equal(got.Window.ServedModels, []string{"qwen3:latest"}) {
		t.Errorf("answer = %+v, want not_served with the served list", got)
	}
}

// probe "window" of a pool row, and the operator floor next to it.
func TestBackendTestWindowOfARowCarriesTheFallback(t *testing.T) {
	srv := newModelStandIn(t, "openai", []string{"m"}, nil)
	srv.maxModelLen["m"] = 32768
	bp := standInPool(chatRow("chat", srv.URL(), backends.ProtocolOpenAI, "m"))
	cfg := config.NewStore(&config.Config{Pool: config.PoolConfig{ExternalNumCtxFallback: 8192}})
	got := probeManage(t, bp, cfg, map[string]any{"action": "backend-test", "id": "chat", "data": map[string]any{"probe": "window"}})
	if got.Window == nil || got.Window.Tokens != 32768 || got.Window.Source != backends.WindowSourceModelList || got.Window.Fallback != 8192 {
		t.Errorf("window = %+v, want 32768 from /v1/models and the 8192 fallback", got.Window)
	}
	got = probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "nope", "data": map[string]any{"probe": "window"}})
	if got.Failure != "backend not found" {
		t.Errorf("unknown id: %+v", got)
	}
}

// The create/update warning (#701 point 3): a row that serves synthesis
// without a window, where nothing resolves one, is named.
func TestWindowlessSynthesisWarning(t *testing.T) {
	h := NewManageHandler(nil, nil, nil, nil, nil, nil, nil, nil)
	ctx := context.Background()
	row := chatRow("chat-primary", "http://gpu:8000", backends.ProtocolOpenAI, "m")
	if w := h.windowlessSynthesisWarning(ctx, &row); !strings.Contains(w, "chat-primary") || !strings.Contains(w, "synthesis failed") ||
		!strings.Contains(w, "num_ctx") {
		t.Errorf("warning = %q", w)
	}
	declared := row
	declared.NumCtx = 32768
	openrouter := row
	openrouter.ProviderClass = backends.ProviderOpenRouter
	embedOnly := row
	embedOnly.Roles = []string{backends.RoleEmbed}
	translateOnly := row
	translateOnly.Roles = []string{backends.RoleTranslate, backends.RoleChat}
	for name, b := range map[string]backends.Backend{"declared": declared, "openrouter": openrouter, "embed": embedOnly, "no synthesis role": translateOnly} {
		if w := h.windowlessSynthesisWarning(ctx, &b); w != "" {
			t.Errorf("%s: warning %q, want none", name, w)
		}
	}
	floored := NewManageHandler(nil, config.NewStore(&config.Config{Pool: config.PoolConfig{ExternalNumCtxFallback: 8192}}), nil, nil, nil, nil, nil, nil)
	if w := floored.windowlessSynthesisWarning(ctx, &row); w != "" {
		t.Errorf("with pool.external_num_ctx_fallback set: warning %q, want none", w)
	}
}

func TestEmbedCheckNamesCtxsOwnRefusal(t *testing.T) {
	if got := embedCheck(nil, &backends.Backend{}); got != "ok" {
		t.Errorf("nil: %q", got)
	}
	short := errors.New("embed: embedding too short: got 384, need >= 1024")
	if got := embedCheck(short, &backends.Backend{}); got != "error: server_fault: embed: embedding too short: got 384, need >= 1024" {
		t.Errorf("own refusal: %q", got)
	}
	if got := embedCheck(errAdmitterNotWired, &backends.Backend{}); got != "error: dispatch admitter not wired" {
		t.Errorf("no admitter: %q", got)
	}
}

// probe "models" on an ollama row: the chat loads the model (one request,
// carrying the row's declared window as a chain call does, so Ollama does not
// reload the model at another one) and the window is read after it.
func TestBackendTestModelsOnAnOllamaRow(t *testing.T) {
	ollama := newModelStandIn(t, "ollama", []string{"qwen3:latest"}, nil)
	ollama.runCtx = 4096
	row := chatRow("chat", ollama.URL(), backends.ProtocolOllama, "qwen3")
	got := probeManage(t, standInPool(row), nil, map[string]any{"action": "backend-test", "id": "chat", "data": map[string]any{"probe": "models"}})
	if len(got.Models) != 1 || got.Models[0].Check != "ok" {
		t.Fatalf("models = %+v", got.Models)
	}
	if got.Window == nil || got.Window.Tokens != 4096 || got.Window.Source != backends.WindowSourceOllamaPS {
		t.Errorf("window = %+v, want 4096 from /api/ps of the model the probe loaded", got.Window)
	}
	if sent := ollama.numCtxSent(); len(sent) != 1 || sent[0] != 0 {
		t.Errorf("chats = %v, want one, without num_ctx on a row that declares none", sent)
	}

	declared := newModelStandIn(t, "ollama", []string{"qwen3:latest"}, nil)
	declared.runCtx = 16384
	row = chatRow("chat", declared.URL(), backends.ProtocolOllama, "qwen3")
	row.NumCtx = 16384
	got = probeManage(t, standInPool(row), nil, map[string]any{"action": "backend-test", "id": "chat", "data": map[string]any{"probe": "models"}})
	if sent := declared.numCtxSent(); len(sent) != 1 || sent[0] != 16384 {
		t.Errorf("chats = %v, want one carrying the declared 16384", sent)
	}
	if got.Window == nil || got.Window.Declared != 16384 {
		t.Errorf("window = %+v", got.Window)
	}
}

// With pool.openrouter_window_ttl 0 the AUTO window is off, and an
// openrouter row without num_ctx refuses like any other: it is named.
func TestWindowlessSynthesisWarningOpenRouterWithoutAuto(t *testing.T) {
	row := chatRow("or", "https://openrouter.ai/api", backends.ProtocolOpenAI, "m")
	row.ProviderClass = backends.ProviderOpenRouter
	off := NewManageHandler(nil, config.NewStore(&config.Config{Pool: config.PoolConfig{OpenRouterWindowTTL: 0}}), nil, nil, nil, nil, nil, nil)
	if w := off.windowlessSynthesisWarning(context.Background(), &row); w == "" {
		t.Error("openrouter row without AUTO and without num_ctx must be named")
	}
	on := NewManageHandler(nil, config.NewStore(&config.Config{Pool: config.PoolConfig{OpenRouterWindowTTL: 3600}}), nil, nil, nil, nil, nil, nil)
	if w := on.windowlessSynthesisWarning(context.Background(), &row); w != "" {
		t.Errorf("AUTO on: warning %q", w)
	}
}

// A chat the server refuses is not sent twice: the window read after it
// reuses its outcome instead of loading the model with a second chat.
func TestBackendTestModelsSendsTheRefusedChatOnce(t *testing.T) {
	ollama := newModelStandIn(t, "ollama", nil, []string{"all-minilm:latest"})
	row := chatRow("chat", ollama.URL(), backends.ProtocolOllama, "all-minilm")
	got := probeManage(t, standInPool(row), nil, map[string]any{"action": "backend-test", "id": "chat", "data": map[string]any{"probe": "models"}})
	if len(got.Models) != 1 || got.Models[0].Check == "ok" {
		t.Fatalf("models = %+v, want the refused chat", got.Models)
	}
	chats := 0
	for _, r := range ollama.seen() {
		if strings.HasPrefix(r, "POST /api/chat") {
			chats++
		}
	}
	if chats != 1 {
		t.Errorf("chats sent = %d, want 1 (requests %v)", chats, ollama.seen())
	}
	if got.Window == nil || got.Window.Tokens != 0 || got.Window.Reason != "not_loaded" {
		t.Errorf("window = %+v, want not_loaded", got.Window)
	}
}

// #704 review, point C: a server whose base URL answers 404 at its root —
// vLLM (FastAPI, no "/" route), a llama.cpp server built or started without
// its web UI — and serves /v1/chat/completions. The generic row's
// reachability GET reads the 404 as unreachable; probe "models" still sends
// the model requests, and a request that succeeds makes the row reachable,
// with the root's status kept in checks. A host that does not answer at all
// is asked nothing more.
func TestBackendTestModelsRunsWhenTheRootAnswersWithAStatus(t *testing.T) {
	vllm := newModelStandIn(t, "openai", []string{"qwen3"}, nil)
	vllm.rootStatus = http.StatusNotFound
	vllm.maxModelLen["qwen3"] = 32768
	bp := standInPool(chatRow("served", vllm.URL(), backends.ProtocolOpenAI, "qwen3"),
		chatRow("unserved", vllm.URL(), backends.ProtocolOpenAI, "other"))

	got := probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "served", "data": map[string]any{"probe": "models"}})
	if !got.Reachable || got.Checks["base_url"] != "error: status 404" || len(got.Models) != 1 || got.Models[0].Check != "ok" {
		t.Errorf("served model behind a 404 root: %+v, want reachable with the model ok and the root's status kept", got)
	}
	if got.Window == nil || got.Window.Tokens != 32768 {
		t.Errorf("window = %+v, want the server's 32768", got.Window)
	}

	got = probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "unserved", "data": map[string]any{"probe": "models"}})
	if got.Reachable || len(got.Models) != 1 || got.Models[0].Check == "ok" || got.Models[0].Served == nil || *got.Models[0].Served {
		t.Errorf("unserved model behind a 404 root: %+v, want the failed request named as not served", got)
	}

	// The plain reachability test reads the root as before.
	if got = probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "served"}); got.Reachable || got.Models != nil {
		t.Errorf("plain test: %+v, want the root's verdict alone", got)
	}

	got = probeManage(t, standInPool(chatRow("dead", testrefused.URL(t), backends.ProtocolOpenAI, "qwen3")), nil,
		map[string]any{"action": "backend-test", "id": "dead", "data": map[string]any{"probe": "models"}})
	if got.Reachable || len(got.Models) != 0 || got.Checks["base_url"] != "error: unreachable" {
		t.Errorf("dead host: %+v, want unreachable and no model request", got)
	}
}

// #704 review, point D1: a row's extra_body max_tokens (the documented per-row
// cap, merged over the wire's own fields) and max_completion_tokens do not
// lift the probe's one token — probe "models" and probe "chat" alike — while
// the row's other extra_body keys still reach the wire, and the row's map in
// the pool snapshot stays as it was.
func TestBackendTestProbeChatKeepsItsOneTokenOverTheRowsExtraBody(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":5,"completion_tokens":1}}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen3","max_model_len":32768}]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	row := chatRow("chat", srv.URL, backends.ProtocolOpenAI, "qwen3")
	row.ExtraBody = map[string]any{"max_tokens": 1024, "max_completion_tokens": 2048,
		"chat_template_kwargs": map[string]any{"enable_thinking": false}}
	bp := standInPool(row)
	for _, probe := range []string{"models", "chat"} {
		got := probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "chat", "data": map[string]any{"probe": probe}})
		if got.Checks["model_qwen3"] != "ok" {
			t.Fatalf("probe %s: %+v", probe, got)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("chat requests = %d, want one per probe", len(bodies))
	}
	for i, b := range bodies {
		if b["max_tokens"] != float64(1) || b["max_completion_tokens"] != nil || b["chat_template_kwargs"] == nil {
			t.Errorf("probe chat %d body: max_tokens %v, max_completion_tokens %v, chat_template_kwargs %v — want 1, none, kept",
				i, b["max_tokens"], b["max_completion_tokens"], b["chat_template_kwargs"])
		}
	}
	snap := bp.Snapshot()
	if len(snap) != 1 || snap[0].ExtraBody["max_tokens"] != 1024 || snap[0].ExtraBody["max_completion_tokens"] != 2048 {
		t.Errorf("the row's extra_body changed: %v", snap[0].ExtraBody)
	}
}

// #704 review, point D2: probe "window" on an unsaved spec carries the spec's
// extra_headers, as the saved row's probe does — a proxy that routes on a
// header answers it — and the create's header rule applies first: a
// credential carrier is refused, not sent.
func TestBackendTestWindowOfAnUnsavedSpecCarriesItsHeaders(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path)
		mu.Unlock()
		if r.Header.Get("X-Deployment") != "blue" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen3","max_model_len":32768}]}`))
	}))
	defer srv.Close()
	spec := func(headers map[string]string) map[string]any {
		return map[string]any{"action": "backend-test", "data": map[string]any{
			"probe": "window", "base_url": srv.URL, "protocol": "openai", "extra_headers": headers,
			"model_map": map[string]any{"default": map[string]any{"model": "qwen3"}}}}
	}
	got := probeManage(t, standInPool(), nil, spec(map[string]string{"X-Deployment": "blue"}))
	if got.Failure != "" || got.Window == nil || got.Window.Tokens != 32768 {
		t.Errorf("routed probe: %+v, want the window behind the routing header", got)
	}
	mu.Lock()
	before := len(seen)
	mu.Unlock()
	got = probeManage(t, standInPool(), nil, spec(map[string]string{"Authorization": "Bearer typed-in"}))
	if !strings.Contains(got.Failure, "extra_headers") || !strings.Contains(got.Failure, "credential carrier") {
		t.Errorf("a credential header must be refused as the create refuses it: %+v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != before {
		t.Errorf("the refused probe sent %v", seen[before:])
	}
}

// #708 point 3: a row whose extra_body sets model sends that one with every
// chat, and the probes send it too. The answer names the model the request
// carried, with the model_map names it replaced, reads that model's window
// and holds the server's list against it — before, it named the model_map's
// model for a request that carried another.
func TestBackendTestNamesTheModelExtraBodySends(t *testing.T) {
	srv := newModelStandIn(t, "openai", []string{"qwen4"}, []string{"embed"})
	srv.maxModelLen["qwen4"] = 32768
	row := chatRow("chat", srv.URL(), backends.ProtocolOpenAI, "qwen3")
	row.ModelMap[backends.RoleDream] = backends.ModelSpec{Model: "qwen3-dream"}
	row.Roles = append(row.Roles, backends.RoleEmbed)
	row.ModelMap[backends.RoleEmbed] = backends.ModelSpec{Model: "embed"}
	row.ExtraBody = map[string]any{"model": "qwen4"}
	lost := row
	lost.ID, lost.Name, lost.ExtraBody = "lost", "lost", map[string]any{"model": "qwen5"}
	bp := standInPool(row, lost)

	got := probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "chat", "data": map[string]any{"probe": "models"}})
	if len(got.Models) != 2 {
		t.Fatalf("models = %+v, want one chat for the five chat roles and one embedding", got.Models)
	}
	chat, emb := got.Models[0], got.Models[1]
	if chat.Model != "qwen4" || chat.Check != "ok" || len(chat.Roles) != 5 || !slices.Equal(chat.Replaces, []string{"qwen3", "qwen3-dream"}) {
		t.Errorf("chat entry = %+v, want qwen4 in place of qwen3 and qwen3-dream", chat)
	}
	if emb.Model != "embed" || emb.Check != "ok" || emb.Replaces != nil {
		t.Errorf("embed entry = %+v: extra_body reaches no embedding request", emb)
	}
	if got.Checks["model_qwen4"] != "ok" || got.Checks["model_qwen3"] != "" {
		t.Errorf("checks = %v, want the sent model's key", got.Checks)
	}
	if got.Window == nil || got.Window.Tokens != 32768 {
		t.Errorf("window = %+v, want qwen4's", got.Window)
	}

	got = probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "chat", "data": map[string]any{"probe": "chat"}})
	if got.Checks["model_qwen4"] != "ok" || got.Checks["model_qwen3"] != "" {
		t.Errorf("probe chat: checks = %v, want the sent model's key", got.Checks)
	}
	got = probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "chat", "data": map[string]any{"probe": "window"}})
	if got.Model != "qwen4" || got.Window == nil || got.Window.Tokens != 32768 {
		t.Errorf("probe window: %+v, want qwen4 and its window", got)
	}
	got = probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "lost", "data": map[string]any{"probe": "models"}})
	if m := got.Models[0]; m.Model != "qwen5" || m.Served == nil || *m.Served {
		t.Errorf("unserved: %+v, want qwen5 named as not served", m)
	}

	// The pipelines' ollama wire sends no extra_body: the model_map's name
	// stands. The web chat streams to the row over the openai wire and sends
	// it: its model is the one the server does not have.
	ollama := newModelStandIn(t, "ollama", []string{"qwen3:latest"}, nil)
	ollama.runCtx = 4096
	o := chatRow("o", ollama.URL(), backends.ProtocolOllama, "qwen3")
	o.ExtraBody = map[string]any{"model": "qwen4"}
	got = probeManage(t, standInPool(o), nil, map[string]any{"action": "backend-test", "id": "o", "data": map[string]any{"probe": "models"}})
	if len(got.Models) != 2 || got.Models[0].Model != "qwen3" || got.Models[0].Check != "ok" || got.Models[0].Replaces != nil {
		t.Fatalf("ollama: %+v, want the model_map's qwen3 for the pipelines", got.Models)
	}
	if m := got.Models[1]; m.Model != "qwen4" || !slices.Equal(m.Roles, []string{backends.RoleChat}) || m.Served == nil || *m.Served ||
		!slices.Equal(m.Replaces, []string{"qwen3"}) {
		t.Errorf("ollama: %+v, want the web chat's qwen4, not served", m)
	}
}

// #708 point 4: a row that names a llama.cpp router model by an alias is
// listed, its window is the model's, and a failed request of it is not
// called "not served".
func TestBackendTestKnowsAModelByItsAlias(t *testing.T) {
	router := newModelStandIn(t, "openai", []string{"Qwen4-35B-A3B"}, []string{"harrier-oss-v1-0.6b"})
	router.propsNCtx["Qwen4-35B-A3B"] = 24576
	router.aliases = map[string]string{"chat": "Qwen4-35B-A3B", "embedder": "harrier-oss-v1-0.6b"}
	bp := standInPool(chatRow("chat", router.URL(), backends.ProtocolOpenAI, "chat"),
		chatRow("wrong-kind", router.URL(), backends.ProtocolOpenAI, "embedder"))

	got := probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "chat", "data": map[string]any{"probe": "models"}})
	if len(got.Models) != 1 || got.Models[0].Check != "ok" {
		t.Fatalf("fixture: the alias must be answered: %+v", got.Models)
	}
	if got.Window == nil || got.Window.Tokens != 24576 || got.Window.Source != backends.WindowSourceLlamaCpp {
		t.Errorf("window = %+v, want the router's 24576 for the alias", got.Window)
	}
	got = probeManage(t, bp, nil, map[string]any{"action": "backend-test", "id": "wrong-kind", "data": map[string]any{"probe": "models"}})
	if m := got.Models[0]; m.Check == "ok" || m.Served == nil || !*m.Served {
		t.Errorf("%+v: a model listed by its alias is served; its chat failed for another reason", m)
	}
}

// #708 point 5: a base_url with a wrong path answers 404 to every request.
// Where the window would have to be given by hand, the window probe sends the
// one-token chat first and names that (no_api); a server that only lacks the
// window endpoints answers the chat and keeps http_status_404, and so does
// one whose chat fails for another reason, with the reason in check.
func TestBackendTestWindowTellsAWrongPathFromMissingEndpoints(t *testing.T) {
	chatOnly := func(status int) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":5,"completion_tokens":1}}`))
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	openai := newModelStandIn(t, "openai", []string{"qwen3"}, nil)
	ollama := newModelStandIn(t, "ollama", []string{"qwen3:latest"}, nil)
	window := func(cfg ConfigStore, base, protocol string, numCtx int) probeTestAnswer {
		return probeManage(t, standInPool(), cfg, map[string]any{"action": "backend-test", "data": map[string]any{
			"probe": "window", "base_url": base, "protocol": protocol, "num_ctx": numCtx,
			"model_map": map[string]any{"default": map[string]any{"model": "qwen3"}}}})
	}
	for _, c := range []struct {
		name, base, protocol, reason, check string
	}{
		{"openai_wrong_path", openai.URL() + "/v1", "openai", "no_api", "error: bad_request"},
		{"ollama_wrong_path", ollama.URL() + "/api", "ollama", "no_api", "error: bad_request"},
		{"no_window_endpoint", chatOnly(http.StatusOK).URL, "openai", "http_status_404", "ok"},
		{"no_window_endpoint_and_a_refused_key", chatOnly(http.StatusUnauthorized).URL, "openai", "http_status_404", "error: auth"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := window(nil, c.base, c.protocol, 0)
			if got.Window == nil || got.Window.Tokens != 0 || got.Window.Reason != c.reason || got.Check != c.check {
				t.Errorf("window %+v, check %q — want reason %q, check %q", got.Window, got.Check, c.reason, c.check)
			}
		})
	}

	// Nobody has to give a window: no chat is sent.
	before := len(openai.seen())
	floor := config.NewStore(&config.Config{Pool: config.PoolConfig{ExternalNumCtxFallback: 8192}})
	for _, got := range []probeTestAnswer{window(nil, openai.URL()+"/v1", "openai", 8192), window(floor, openai.URL()+"/v1", "openai", 0)} {
		if got.Window == nil || got.Window.Reason != "http_status_404" || got.Check != "" {
			t.Errorf("a declared or planned window needs no chat: %+v, check %q", got.Window, got.Check)
		}
	}
	for _, r := range openai.seen()[before:] {
		if strings.HasPrefix(r, "POST") {
			t.Errorf("sent %q", r)
		}
	}
}

// An openrouter-class row that declares no window gets one per request, from
// its best provider. The probe's answer says which, and says so where there is
// none: with the discovery off or empty, the row refuses every question
// (#708: the backends page showed "per request" for both).
func TestBackendTestNamesTheWindowPerRequest(t *testing.T) {
	const twoProviders = `{"data":{"context_length":262144,"endpoints":[` +
		`{"provider_name":"small","context_length":32768},{"provider_name":"big","context_length":131072}]}}`
	for _, tc := range []struct {
		name      string
		endpoints map[string]string // model → discovery answer; absent = 404
		extraBody map[string]any
		ttl       int
		numCtx    int
		want      *autoWindow
	}{
		{"the best provider", map[string]string{"a/b": twoProviders}, nil, 3600, 0, &autoWindow{Tokens: 131072 - llm.AutoWindowOutputFloor}},
		{"discovery off", map[string]string{"a/b": twoProviders}, nil, 0, 0, &autoWindow{Reason: "off"}},
		{"no provider named", map[string]string{"a/b": `{"data":{"endpoints":[]}}`}, nil, 3600, 0, &autoWindow{Reason: "no_provider_window"}},
		{"discovery fails", nil, nil, 3600, 0, &autoWindow{Reason: "no_provider_window"}},
		{"the model extra_body asks for", map[string]string{"c/d": twoProviders}, map[string]any{"model": "c/d"}, 3600, 0, &autoWindow{Tokens: 131072 - llm.AutoWindowOutputFloor}},
		{"a declared window", map[string]string{"a/b": twoProviders}, nil, 3600, 65536, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backends.DefaultEndpointCache().ResetForTest()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if model, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/models/"), "/endpoints"); ok {
					if body, known := tc.endpoints[model]; known {
						_, _ = w.Write([]byte(body))
						return
					}
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
			}))
			t.Cleanup(srv.Close)
			row := chatRow("or", srv.URL, backends.ProtocolOpenAI, "a/b")
			row.ProviderClass, row.ExtraBody, row.NumCtx = backends.ProviderOpenRouter, tc.extraBody, tc.numCtx
			cfg := config.NewStore(&config.Config{Pool: config.PoolConfig{OpenRouterWindowTTL: tc.ttl}})
			for _, probe := range []string{"window", "models"} {
				got := probeManage(t, standInPool(row), cfg, map[string]any{"action": "backend-test", "id": "or", "data": map[string]any{"probe": probe}})
				if got.Window == nil || (got.Window.Auto == nil) != (tc.want == nil) || (tc.want != nil && *got.Window.Auto != *tc.want) {
					t.Errorf("probe %s: window %+v, want auto %+v", probe, got.Window, tc.want)
				}
			}
		})
	}
	// An unsaved spec has none: its key would make the discovery cache back off
	// for a row of the pool with the same host and model.
	backends.DefaultEndpointCache().ResetForTest()
	var discovered atomic.Int32
	draft := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/endpoints") {
			discovered.Add(1)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(draft.Close)
	unsaved := probeManage(t, standInPool(), config.NewStore(&config.Config{Pool: config.PoolConfig{OpenRouterWindowTTL: 3600}}),
		map[string]any{"action": "backend-test", "data": map[string]any{"probe": "window", "base_url": draft.URL, "protocol": "openai",
			"provider_class": "openrouter", "model_map": map[string]any{"default": map[string]any{"model": "a/b"}}}})
	if unsaved.Window == nil || unsaved.Window.Auto != nil || discovered.Load() != 0 {
		t.Errorf("an unsaved spec: %+v after %d discovery requests, want none of both", unsaved.Window, discovered.Load())
	}
	// Any other class has no window per request.
	generic := newModelStandIn(t, "openai", []string{"m"}, nil)
	got := probeManage(t, standInPool(chatRow("g", generic.URL(), backends.ProtocolOpenAI, "m")), nil,
		map[string]any{"action": "backend-test", "id": "g", "data": map[string]any{"probe": "window"}})
	if got.Window == nil || got.Window.Auto != nil {
		t.Errorf("a generic row: %+v", got.Window)
	}
}
