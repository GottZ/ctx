package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Issue #701 from the wizard's side. The server half — what a model server
// says about its window, the probes of backend-test, the seed against the real
// manage surface and the question answered afterwards — is tested in
// internal/backends (window_test.go) and internal/handler
// (backends_probe_models_test.go, backends_seed_window_integration_test.go);
// here the mock ctxd answers the probes the way that code does.

func createdByName(m *initMock) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, c := range m.creates {
		name, _ := c["name"].(string)
		out[name] = c
	}
	return out
}

func numberOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

// init on the ollama and the openai wire: the window the server names is the
// question's default, and the chat row is written with it — before #701 the
// row was written without one and init said ready.
func TestInitBackendsStepDeclaresTheServersWindow(t *testing.T) {
	for _, c := range []struct {
		protocol, source string
		tokens           int
	}{
		{"", "ollama:/api/ps context_length", 4096},
		{"openai", "llamacpp:/props default_generation_settings.n_ctx", 24576},
	} {
		t.Run("protocol_"+c.protocol, func(t *testing.T) {
			t.Setenv("NO_COLOR", "1")
			m := newInitMock(t, serverAdmin, nil)
			m.window = map[string]any{"tokens": c.tokens, "source": c.source}
			var questions []string
			answers := []string{"http://gpu:8000", c.protocol, "qwen3", "qwen3-embedding", "", "n", ""}
			ask := backendsAsk{line: func(q string) string {
				questions = append(questions, q)
				if len(answers) == 0 {
					return ""
				}
				a := answers[0]
				answers = answers[1:]
				return a
			}, secret: func(string) (string, error) { return "", nil }}

			var outcome backendsOutcome
			out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), ask) })
			if outcome != backendsServing {
				t.Fatalf("outcome %v; output:\n%s", outcome, out)
			}
			chat := createdByName(m)[seedChatName]
			if chat == nil || numberOf(chat["num_ctx"]) != c.tokens {
				t.Fatalf("chat row = %v, want num_ctx %d", chat, c.tokens)
			}
			if _, has := createdByName(m)[seedEmbedName]["num_ctx"]; has {
				t.Errorf("the embed row got a window: %v", createdByName(m)[seedEmbedName])
			}
			last := questions[len(questions)-1]
			if !strings.Contains(last, "Context window of qwen3") || !strings.Contains(last, "[") {
				t.Errorf("the window question must show the server's value as its default: %q", last)
			}
			if !strings.Contains(out, "Backends") || !strings.Contains(out, "[ok]") {
				t.Errorf("output:\n%s", out)
			}
		})
	}
}

// A server that names no window: init asks without a default, takes no empty
// answer, and writes what the operator gives — or nothing.
func TestInitBackendsStepAsksAWindowTheServerDoesNotName(t *testing.T) {
	m := newInitMock(t, serverAdmin, nil)
	m.window = map[string]any{"tokens": 0, "reason": "no_field"}
	ask, _ := scriptedAsk([]string{"http://gpu:8000", "openai", "qwen3", "qwen3-embedding", "", "n",
		"",     // empty: asked again
		"8192", // the operator's window
	}, "")
	var outcome backendsOutcome
	out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), ask) })
	if outcome != backendsServing {
		t.Fatalf("outcome %v; output:\n%s", outcome, out)
	}
	if got := numberOf(createdByName(m)[seedChatName]["num_ctx"]); got != 8192 {
		t.Errorf("num_ctx = %d, want the operator's 8192", got)
	}
	if !strings.Contains(out, "names no context window") || !strings.Contains(out, "a context window is required") {
		t.Errorf("the missing window and the empty answer must be named:\n%s", out)
	}

	m2 := newInitMock(t, serverAdmin, nil)
	m2.window = map[string]any{"tokens": 0, "reason": "no_field"}
	ask2, _ := scriptedAsk([]string{"http://gpu:8000", "openai", "qwen3", "qwen3-embedding", "", "n"}, "")
	out = captureStdout(t, func() { outcome = runBackendsStep(m2.client(), ask2) })
	if outcome != backendsBroken || len(m2.creates) != 0 {
		t.Errorf("no window given: outcome %v, creates %v — want broken and nothing written:\n%s", outcome, m2.creates, out)
	}
	if !strings.Contains(out, "nothing was written") {
		t.Errorf("output:\n%s", out)
	}
}

// The probe's third point: the embedding model on a host of its own.
func TestInitBackendsStepAsksAnEmbeddingHost(t *testing.T) {
	m := newInitMock(t, serverAdmin, nil)
	ask, secretCalls := scriptedAsk([]string{"http://chat:30000", "openai", "qwen4", "harrier-oss-v1-0.6b",
		"http://harrier:8081", // embedding host
		"",                    // embedding protocol → openai, the chat host's
		"n",                   // chat host key
		"y",                   // embedding host key
		"",                    // window → the server's
	}, "sk-embed")
	var outcome backendsOutcome
	out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), ask) })
	if outcome != backendsServing {
		t.Fatalf("outcome %v; output:\n%s", outcome, out)
	}
	rows := createdByName(m)
	chat, embed := rows[seedChatName], rows[seedEmbedName]
	if chat["base_url"] != "http://chat:30000" || embed["base_url"] != "http://harrier:8081" {
		t.Errorf("hosts: chat %v, embed %v", chat["base_url"], embed["base_url"])
	}
	if embed["protocol"] != "openai" || chat["protocol"] != "openai" {
		t.Errorf("protocols: chat %v, embed %v", chat["protocol"], embed["protocol"])
	}
	if *secretCalls != 1 || embed["api_key_ref"] == nil || chat["api_key_ref"] != nil {
		t.Errorf("the embedding host's key belongs to the embed row only: chat %v, embed %v (%d secret prompts)",
			chat["api_key_ref"], embed["api_key_ref"], *secretCalls)
	}
}

// A model the server does not serve is named, with what it serves, and the
// step is broken — not ready.
func TestInitBackendsStepNamesAnUnservedModel(t *testing.T) {
	rows := []map[string]any{
		{"id": "id-chat", "name": "chat-primary", "scope": "_global", "enabled": true, "num_ctx": 32768,
			"base_url": "http://harrier:8081", "roles": []string{"synthesis", "chat"}},
		{"id": "id-embed", "name": "embed-primary", "scope": "_global", "enabled": true,
			"base_url": "http://harrier:8081", "roles": []string{"embed"}},
	}
	m := newInitMock(t, serverAdmin, rows)
	m.reachable["id-chat"], m.reachable["id-embed"] = true, true
	m.models = map[string][]map[string]any{"id-chat": {{"model": "Qwen4-35B-A3B-Spark", "roles": []string{"synthesis", "chat"},
		"check": "error: bad_request", "served": false, "served_models": []string{"harrier-oss-v1-0.6b"}}}}
	ask, _ := scriptedAsk(nil, "")
	var outcome backendsOutcome
	out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), ask) })
	if outcome != backendsBroken {
		t.Errorf("outcome %v, want broken", outcome)
	}
	for _, want := range []string{"model Qwen4-35B-A3B-Spark not served", "does not serve Qwen4-35B-A3B-Spark", "it serves: harrier-oss-v1-0.6b"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, p := range m.probes {
		if p["probe"] != "models" && p["probe"] != "window" {
			t.Errorf("init probed without the model request: %v", p)
		}
	}
}

// A pool init finds with a chat row that declares no window (seeded before
// #701): the window is asked with the server's value and written with
// backend-update, then the pool serves.
func TestInitBackendsStepRepairsAChatRowWithoutAWindow(t *testing.T) {
	rows := func() []map[string]any {
		return []map[string]any{
			{"id": "id-chat", "name": "chat-primary", "scope": "_global", "enabled": true, "protocol": "ollama",
				"base_url": "http://gpu:11434", "roles": []string{"synthesis", "chat"}},
			{"id": "id-embed", "name": "embed-primary", "scope": "_global", "enabled": true,
				"base_url": "http://gpu:11434", "roles": []string{"embed"}},
		}
	}
	m := newInitMock(t, serverAdmin, rows())
	m.reachable["id-chat"], m.reachable["id-embed"] = true, true
	ask, _ := scriptedAsk([]string{""}, "")
	var outcome backendsOutcome
	out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), ask) })
	if outcome != backendsServing {
		t.Fatalf("outcome %v; output:\n%s", outcome, out)
	}
	if len(m.creates) != 0 {
		t.Errorf("a populated pool is not seeded over: %v", m.creates)
	}
	if len(m.updates) != 1 || m.updates[0]["id"] != "id-chat" || numberOf(m.updates[0]["data"].(map[string]any)["num_ctx"]) != 32768 {
		t.Errorf("updates = %v, want chat-primary's num_ctx 32768", m.updates)
	}
	if !strings.Contains(out, "declares no context window") || !strings.Contains(out, "32768 tokens declared") {
		t.Errorf("output:\n%s", out)
	}

	// Declined: the step says so and is not ready.
	m2 := newInitMock(t, serverAdmin, rows())
	m2.reachable["id-chat"], m2.reachable["id-embed"] = true, true
	m2.window = map[string]any{"tokens": 0, "reason": "no_field"}
	ask2, _ := scriptedAsk(nil, "")
	out = captureStdout(t, func() { outcome = runBackendsStep(m2.client(), ask2) })
	if outcome != backendsBroken || len(m2.updates) != 0 {
		t.Errorf("no window given: outcome %v, updates %v:\n%s", outcome, m2.updates, out)
	}
	if !strings.Contains(out, "chat: chat-primary (no window)") || !strings.Contains(out, `'{"num_ctx":<tokens>}'`) {
		t.Errorf("output:\n%s", out)
	}
}

// B24 at the window probe (#704 review, point A): the server refuses the
// probe of an unsaved chat row whose key is a ctx model key on plain http://
// without the confirm, with backend-create's 400. init then writes nothing,
// asks no window (a window given by hand meets the same refusal at the
// create) and prints the refusal; the payload's confirm, where it carries
// one, goes along with the probe. init asks the confirm for a key it knows as
// a model key (TestInitBackendsStepAsksTheConfirmForAPlaintextModelKey); the
// refusal is the server's word on any other.
func TestInitBackendsStepStopsAtTheWindowProbesRefusal(t *testing.T) {
	const refusal = "base_url is plain http:// and the secret named by api_key_ref holds a ctx model key (ctxm_) — every call would carry the key unencrypted; requires confirm_plaintext_credential:true (or an https:// base_url)"
	m := newInitMock(t, serverAdmin, nil)
	m.windowRefusal = refusal
	var questions []string
	answers := []string{"http://peer:8080", "openai", "qwen3", "e", "", "y"}
	ask := backendsAsk{
		line: func(q string) string {
			questions = append(questions, q)
			if len(answers) == 0 {
				return ""
			}
			a := answers[0]
			answers = answers[1:]
			return a
		},
		secret: func(string) (string, error) { return "a-key-only-the-server-knows", nil },
	}
	var outcome backendsOutcome
	out := captureStdout(t, func() {
		_ = captureStderr(t, func() { outcome = runBackendsStep(m.client(), ask) })
	})
	if outcome != backendsBroken || len(m.creates) != 0 {
		t.Fatalf("outcome %v, creates %v:\n%s", outcome, m.creates, out)
	}
	if !strings.Contains(out, "seed failed") || !strings.Contains(out, "confirm_plaintext_credential") ||
		strings.Contains(out, "older ctxd") || strings.Contains(out, "--num-ctx") {
		t.Errorf("init must print the create's refusal, not an older-server note or a window hint:\n%s", out)
	}
	for _, q := range questions {
		if strings.Contains(q, "Context window") {
			t.Errorf("a refused probe asks no window: %q", q)
		}
	}

	// The confirm, where the payload carries it, reaches the probe.
	m2 := newInitMock(t, serverAdmin, nil)
	m2.windowRefusal = refusal
	a, err := probeWindow(m2.client(), "", map[string]any{"base_url": "http://peer:8080", "api_key_ref": "k",
		"confirm_plaintext_credential": true})
	if err != nil || a.Window.Tokens != 32768 {
		t.Errorf("confirmed probe: %+v, %v", a, err)
	}
	if len(m2.probes) != 1 || m2.probes[0]["confirm_plaintext_credential"] != true {
		t.Errorf("probe data = %v, want the confirm along", m2.probes)
	}

	// A ctxd before #701 answers the unknown probe as a test without an id:
	// that stays the older-server note, not a refusal.
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		writeMockJSON(w, map[string]any{"success": false, "error": "id required"})
	}))
	defer old.Close()
	_, err = probeWindow(NewClient(Config{BaseURL: old.URL, Key: "k"}), "", map[string]any{"base_url": "http://h"})
	var refused windowProbeRefusal
	if err == nil || errors.As(err, &refused) || !strings.Contains(err.Error(), "older ctxd") {
		t.Errorf("older server: %v", err)
	}
}

// The shorthand's two new flags.
func TestLoadSeedSpecShorthandWindowAndEmbedHost(t *testing.T) {
	spec, err := loadSeedSpec(nil, "", seedShorthand{host: "http://gpu:8000", embedHost: "http://cpu:8081",
		model: "qwen3", embedModel: "e", numCtx: 32768})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Chat.Host != "http://gpu:8000" || spec.Embed.Host != "http://cpu:8081" || spec.Chat.NumCtx != 32768 || spec.Embed.NumCtx != 0 {
		t.Errorf("spec = %+v", spec)
	}
	spec, _ = loadSeedSpec(nil, "", seedShorthand{host: "http://gpu:8000", model: "qwen3", embedModel: "e"})
	if spec.Embed.Host != "http://gpu:8000" || spec.Chat.NumCtx != 0 {
		t.Errorf("defaults: %+v", spec)
	}
	if _, err := loadSeedSpec(nil, "", seedShorthand{numCtx: 8192}); err == nil {
		t.Error("--num-ctx alone is no spec")
	}
	if _, err := loadSeedSpec(nil, "", seedShorthand{host: "h", model: "m", embedModel: "e", numCtx: -1}); err != nil {
		t.Errorf("a negative window is the spec check's to refuse, not the loader's: %v", err)
	} else if _, err := buildSeedRows(seedSpec{Chat: seedBackend{Host: "h", Model: "m", NumCtx: -1}, Embed: seedBackend{Host: "h", Model: "e"}}); err == nil {
		t.Error("buildSeedRows must refuse a negative num_ctx")
	}
}

// The non-interactive seed against the mock: a window the server names is
// declared, none refuses before anything is written.
func TestSeedChatWindowNonInteractive(t *testing.T) {
	spec := seedSpec{Chat: seedBackend{Host: "http://gpu:8000", Protocol: "openai", Model: "qwen3"},
		Embed: seedBackend{Host: "http://gpu:8000", Protocol: "openai", Model: "e"}}
	m := newInitMock(t, serverAdmin, nil)
	m.window = map[string]any{"tokens": 24576, "source": "llamacpp:/props default_generation_settings.n_ctx"}
	var err error
	stderr := captureStderr(t, func() {
		_ = captureStdout(t, func() { err = runBackendsSeed(func() (*Client, error) { return m.client(), nil }, spec, false, nil) })
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got := numberOf(createdByName(m)[seedChatName]["num_ctx"]); got != 24576 {
		t.Errorf("num_ctx = %d", got)
	}
	if !strings.Contains(stderr, "chat-primary: context window 24576 tokens (llamacpp:/props") {
		t.Errorf("stderr:\n%s", stderr)
	}

	m2 := newInitMock(t, serverAdmin, nil)
	m2.window = map[string]any{"tokens": 0, "reason": "not_listed", "served_models": []string{"harrier-oss-v1-0.6b"}}
	_ = captureStderr(t, func() {
		_ = captureStdout(t, func() { err = runBackendsSeed(func() (*Client, error) { return m2.client(), nil }, spec, false, nil) })
	})
	if err == nil || len(m2.creates) != 0 {
		t.Fatalf("no window must refuse with nothing written: err %v, creates %v", err, m2.creates)
	}
	for _, want := range []string{"no context window", "does not list qwen3", "it serves: harrier-oss-v1-0.6b", "--num-ctx", "Nothing was written"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %v", want, err)
		}
	}

	// A given window asks the server nothing.
	m3 := newInitMock(t, serverAdmin, nil)
	given := spec
	given.Chat.NumCtx = 8192
	_ = captureStderr(t, func() {
		_ = captureStdout(t, func() { err = runBackendsSeed(func() (*Client, error) { return m3.client(), nil }, given, false, nil) })
	})
	if err != nil || len(m3.probes) != 0 || numberOf(createdByName(m3)[seedChatName]["num_ctx"]) != 8192 {
		t.Errorf("given window: err %v, probes %v, row %v", err, m3.probes, createdByName(m3)[seedChatName])
	}
}

// A re-run of the seed over a chat row without a window names it with the
// update that repairs it — the window its server reports — and fails; a row
// whose window the operator floor plans, or that declares one, passes.
func TestSeedNamesAPresentChatRowWithoutAWindow(t *testing.T) {
	rows := func(numCtx any) []map[string]any {
		return []map[string]any{
			{"id": "id-chat", "name": seedChatName, "scope": "_global", "enabled": true, "protocol": "openai", "num_ctx": numCtx,
				"base_url": "http://gpu:8000", "roles": []string{"synthesis", "translate", "chat", "digest", "dream"}},
			{"id": "id-embed", "name": seedEmbedName, "scope": "_global", "enabled": true,
				"base_url": "http://gpu:8000", "roles": []string{"embed", "dream-embed"}},
		}
	}
	spec := seedSpec{Chat: seedBackend{Host: "http://gpu:8000", Protocol: "openai", Model: "qwen3"},
		Embed: seedBackend{Host: "http://gpu:8000", Protocol: "openai", Model: "e"}}
	run := func(m *initMock) (string, error) {
		var err error
		stderr := captureStderr(t, func() {
			_ = captureStdout(t, func() { err = runBackendsSeed(func() (*Client, error) { return m.client(), nil }, spec, false, nil) })
		})
		return stderr, err
	}

	m := newInitMock(t, serverAdmin, rows(nil))
	m.reachable["id-chat"] = true
	stderr, err := run(m)
	if err == nil || !strings.Contains(err.Error(), seedChatName) {
		t.Fatalf("a chat row without a window passed as seeded: %v", err)
	}
	if !strings.Contains(stderr, "declares no context window") || !strings.Contains(stderr, `ctx backends update id-chat '{"num_ctx":32768}'`) {
		t.Errorf("stderr:\n%s", stderr)
	}
	if len(m.creates) != 0 {
		t.Errorf("present rows are never rewritten: %v", m.creates)
	}

	floored := newInitMock(t, serverAdmin, rows(nil))
	floored.window = map[string]any{"tokens": 0, "reason": "no_field", "fallback": 8192}
	floored.reachable["id-chat"] = true
	if _, err := run(floored); err != nil {
		t.Errorf("the operator floor plans the row: %v", err)
	}
	declared := newInitMock(t, serverAdmin, rows(32768))
	if _, err := run(declared); err != nil || len(declared.probes) != 0 {
		t.Errorf("a declared window asks nothing: err %v, probes %v", err, declared.probes)
	}
}

// runInit's closing verdict follows the backend step (#701): a pool init read
// with a server-admin key and found unable to answer ends in "some steps need
// attention", not "ready". Hooks and statusline are in place, no question.
func TestRunInitIsNotReadyOverAPoolThatCannotAnswer(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	claudeDir := t.TempDir()
	settings := `{"hooks":{` +
		`"SubagentStart":[{"hooks":[{"type":"command","command":"` + hookCmdBrief + `"}]}],` +
		`"SubagentStop":[{"hooks":[{"type":"command","command":"` + hookCmdPersist + `"}]}]},` +
		`"statusLine":{"type":"command","command":"` + statuslineCmd2 + `"}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatalf("settings.json: %v", err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CTX_KEY", strings.Repeat("ab", 32))
	for _, c := range []struct {
		name      string
		reachable bool
		want      string
	}{
		{"dead_chat_row", false, "some steps need attention"},
		{"serving_pool", true, "[ok] ready"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rows := []map[string]any{
				{"id": "id-chat", "name": "chat-primary", "scope": "_global", "enabled": true, "num_ctx": 32768,
					"base_url": "http://gpu:8000", "roles": []string{"synthesis", "chat"}},
				{"id": "id-embed", "name": "embed-primary", "scope": "_global", "enabled": true,
					"base_url": "http://gpu:8000", "roles": []string{"embed"}},
			}
			m := newInitMock(t, serverAdmin, rows)
			m.reachable["id-chat"], m.reachable["id-embed"] = c.reachable, true
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/health" {
					_, _ = w.Write([]byte(`{"status":"ok","services":{"database":"ok","embed":"ok","chat":"ok"}}`))
					return
				}
				m.route(w, r)
			}))
			defer srv.Close()
			t.Setenv("CTX_BASE_URL", srv.URL)
			out := captureStdout(t, func() {
				if err := runInit(true); err != nil {
					t.Errorf("runInit: %v", err)
				}
			})
			if !strings.Contains(out, c.want) || (c.want != "[ok] ready" && strings.Contains(out, "[ok] ready")) {
				t.Errorf("want %q in the closing line:\n%s", c.want, out)
			}
		})
	}
}

// #704 review, point D2: the window probe of an unsaved row carries the
// payload's routing headers, as the row will.
func TestProbeWindowCarriesTheRowsHeaders(t *testing.T) {
	m := newInitMock(t, serverAdmin, nil)
	if _, err := probeWindow(m.client(), "", map[string]any{"base_url": "http://gpu:8000",
		"extra_headers": map[string]any{"X-Deployment": "blue"}, "trust": "full-trust"}); err != nil {
		t.Fatal(err)
	}
	h, _ := m.probes[0]["extra_headers"].(map[string]any)
	if len(m.probes) != 1 || h["X-Deployment"] != "blue" || m.probes[0]["trust"] != nil {
		t.Errorf("probe data = %v, want the headers along and nothing the probe does not read", m.probes)
	}
}

// #704 review, point D4: a chat row without a window on a server that has no
// window endpoint (404 on /v1/models and /props) is asked its window by hand,
// without a default, as a first seed asks it — before, init named the row and
// left the repair to `ctx backends update`. A server that does not answer at
// all is still not asked (its probe names that).
func TestInitBackendsStepAsksAWindowWhereTheEndpointsAreMissing(t *testing.T) {
	rows := func() []map[string]any {
		return []map[string]any{
			{"id": "id-chat", "name": "chat-primary", "scope": "_global", "enabled": true, "protocol": "openai",
				"base_url": "http://gpu:8000", "roles": []string{"synthesis", "chat"}},
			{"id": "id-embed", "name": "embed-primary", "scope": "_global", "enabled": true,
				"base_url": "http://gpu:8000", "roles": []string{"embed"}},
		}
	}
	var outcome backendsOutcome
	// "ok": the chat ctxd sends such a server with the probe since #708 was
	// answered; "": an older ctxd, which sends none.
	for _, check := range []string{"ok", ""} {
		m := newInitMock(t, serverAdmin, rows())
		m.reachable["id-chat"], m.reachable["id-embed"] = true, true
		m.window, m.windowCheck = map[string]any{"tokens": 0, "reason": "http_status_404"}, check
		var questions []string
		ask := backendsAsk{line: func(q string) string { questions = append(questions, q); return "16384" }}
		out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), ask) })
		if outcome != backendsServing || len(m.updates) != 1 || numberOf(m.updates[0]["data"].(map[string]any)["num_ctx"]) != 16384 {
			t.Fatalf("check %q: outcome %v, updates %v:\n%s", check, outcome, m.updates, out)
		}
		if len(questions) != 1 || strings.Contains(questions[0], "[") || !strings.Contains(out, "no endpoint that names a window") {
			t.Errorf("check %q: want one question without a default and the reason named; questions %q:\n%s", check, questions, out)
		}
	}

	dead := newInitMock(t, serverAdmin, rows())
	dead.reachable["id-embed"] = true
	ask2, _ := scriptedAsk([]string{"16384"}, "")
	_ = captureStdout(t, func() { outcome = runBackendsStep(dead.client(), ask2) })
	if len(dead.updates) != 0 {
		t.Errorf("an unreachable server's row is not repaired by hand: %v", dead.updates)
	}
}

// #704 review, point D3: the model names a server lists reach the operator's
// terminal in init's and the seed's lines; an escape sequence among them is
// dropped there (sanitizeTerminal), the names stay readable.
func TestServedModelNamesAreSanitizedForTheTerminal(t *testing.T) {
	hostile := []string{"harrier\x1b[2J\x1b]0;owned\x07", "qwen3\u009b31m"}
	gap := describeWindowGap("m", windowProbeAnswer{Window: windowAnswer{Reason: "not_listed", ServedModels: hostile}})
	hint := modelHint(backendRow{Name: "chat-primary", ID: "id", BaseURL: "http://gpu:8000"},
		&rowModel{Model: "m", Check: "error: bad_request", Served: new(bool), ServedModels: hostile})
	for _, s := range []string{gap, hint} {
		if strings.ContainsAny(s, "\x1b\x07\u009b") || !strings.Contains(s, "harrier[2J") || !strings.Contains(s, "qwen331m") {
			t.Errorf("not sanitized for the terminal: %q", s)
		}
	}
}

// #704 review, point C: a row whose base URL answers 404 at its root (vLLM)
// is reachable=false, but its model request was sent and answered. init names
// the request — here a model the server does not serve — not a dead host.
func TestInitBackendsStepNamesTheModelBehindARootThatAnswers404(t *testing.T) {
	rows := []map[string]any{
		{"id": "id-chat", "name": "chat-primary", "scope": "_global", "enabled": true, "num_ctx": 32768,
			"base_url": "http://vllm:8000", "roles": []string{"synthesis", "chat"}},
		{"id": "id-embed", "name": "embed-primary", "scope": "_global", "enabled": true,
			"base_url": "http://gpu:8081", "roles": []string{"embed"}},
	}
	m := newInitMock(t, serverAdmin, rows)
	m.reachable["id-embed"] = true
	served := false
	m.models = map[string][]map[string]any{"id-chat": {{"model": "qwen3", "roles": []string{"synthesis", "chat"},
		"check": "error: bad_request", "served": served, "served_models": []string{"Qwen4-35B-A3B"}}}}
	ask, _ := scriptedAsk(nil, "")
	var outcome backendsOutcome
	out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), ask) })
	if outcome != backendsBroken || !strings.Contains(out, "chat: chat-primary (model qwen3 not served)") ||
		!strings.Contains(out, "it serves: Qwen4-35B-A3B") || strings.Contains(out, "(unreachable)") {
		t.Errorf("outcome %v:\n%s", outcome, out)
	}
}

// A second synthesis row of the chain without a window: the budget refuses
// the whole chain, so init names it although the head serves.
func TestInitBackendsStepNamesAChainRowWithoutAWindow(t *testing.T) {
	rows := []map[string]any{
		{"id": "id-chat", "name": "chat-primary", "scope": "_global", "enabled": true, "num_ctx": 32768, "priority": 100,
			"base_url": "http://gpu:8000", "roles": []string{"synthesis", "chat"}},
		{"id": "id-chat2", "name": "chat-fallback", "scope": "_global", "enabled": true, "priority": 10,
			"base_url": "http://gpu2:8000", "roles": []string{"synthesis"}},
		{"id": "id-embed", "name": "embed-primary", "scope": "_global", "enabled": true,
			"base_url": "http://gpu:8000", "roles": []string{"embed"}},
	}
	m := newInitMock(t, serverAdmin, rows)
	m.reachable["id-chat"], m.reachable["id-embed"] = true, true
	ask, _ := scriptedAsk(nil, "")
	var outcome backendsOutcome
	out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), ask) })
	if outcome != backendsBroken || !strings.Contains(out, "chat-fallback declares no context window") {
		t.Errorf("outcome %v:\n%s", outcome, out)
	}
}

// #708 point 1: init can give the confirm a ctx model key on a plain http://
// host needs. It asks for it, default no; the answer reaches the window probe
// and every row that carries the key. Declined, nothing is sealed or written.
// No other key and no https:// host is asked.
func TestInitBackendsStepAsksTheConfirmForAPlaintextModelKey(t *testing.T) {
	const refusal = "base_url is plain http:// …; requires confirm_plaintext_credential:true (or an https:// base_url)"
	const modelKey = "ctxm_not-a-real-key"
	run := func(host, key string, answers ...string) (*initMock, []string, string, backendsOutcome) {
		t.Helper()
		m := newInitMock(t, serverAdmin, nil)
		if strings.HasPrefix(host, "http://") && key == modelKey {
			m.windowRefusal = refusal
		}
		var questions []string
		answers = append([]string{host, "openai", "qwen3", "e"}, answers...)
		ask := backendsAsk{
			line: func(q string) string {
				questions = append(questions, q)
				if len(answers) == 0 {
					return ""
				}
				a := answers[0]
				answers = answers[1:]
				return a
			},
			secret: func(string) (string, error) { return key, nil },
		}
		var outcome backendsOutcome
		out := captureStdout(t, func() {
			_ = captureStderr(t, func() { outcome = runBackendsStep(m.client(), ask) })
		})
		return m, questions, out, outcome
	}
	asked := func(questions []string) int {
		n := 0
		for _, q := range questions {
			if strings.Contains(q, "unencrypted") {
				n++
			}
		}
		return n
	}

	// One host for both rows: one question, the confirm on both.
	m, questions, out, outcome := run("http://peer:8080", modelKey, "", "y", "y")
	if outcome != backendsServing || asked(questions) != 1 {
		t.Fatalf("outcome %v, questions %q:\n%s", outcome, questions, out)
	}
	for _, name := range []string{seedChatName, seedEmbedName} {
		if createdByName(m)[name]["confirm_plaintext_credential"] != true {
			t.Errorf("%s: %v, want the confirm", name, createdByName(m)[name])
		}
	}
	if m.probes[0]["probe"] != "window" || m.probes[0]["confirm_plaintext_credential"] != true {
		t.Errorf("window probe = %v, want the confirm along", m.probes[0])
	}
	if strings.Contains(out, modelKey) || !strings.Contains(out, "http://peer:8080 is plain http://") {
		t.Errorf("the hint names the host, never the key:\n%s", out)
	}

	// Declined, and the empty answer: nothing leaves init.
	for _, answer := range []string{"n", ""} {
		m, questions, out, outcome = run("http://peer:8080", modelKey, "", "y", answer)
		if outcome != backendsBroken || asked(questions) != 1 || len(m.creates) != 0 || len(m.secrets) != 0 || len(m.probes) != 0 {
			t.Errorf("answer %q: outcome %v, creates %v, secrets %v, probes %v", answer, outcome, m.creates, m.secrets, m.probes)
		}
		if !strings.Contains(out, "https://") || !strings.Contains(out, "nothing was written") {
			t.Errorf("answer %q:\n%s", answer, out)
		}
	}

	// An embedding host of its own: only the leg that carries the key.
	m, questions, out, outcome = run("https://chat:8443", modelKey, "http://peer:8080", "", "n", "y", "y")
	if outcome != backendsServing || asked(questions) != 1 {
		t.Fatalf("own embedding host: outcome %v, questions %q:\n%s", outcome, questions, out)
	}
	rows := createdByName(m)
	if rows[seedEmbedName]["confirm_plaintext_credential"] != true || rows[seedChatName]["confirm_plaintext_credential"] != nil {
		t.Errorf("confirm on chat %v, embed %v — want the embed row alone",
			rows[seedChatName]["confirm_plaintext_credential"], rows[seedEmbedName]["confirm_plaintext_credential"])
	}

	// The chat host's key next to an embedding host of its own, and the two
	// keys of the anthropic branch: every key init reads is asked about.
	m, questions, out, outcome = run("http://peer:8080", modelKey, "https://embed:8443", "", "y", "y", "n")
	rows = createdByName(m)
	if outcome != backendsServing || asked(questions) != 1 ||
		rows[seedChatName]["confirm_plaintext_credential"] != true || rows[seedEmbedName]["confirm_plaintext_credential"] != nil {
		t.Errorf("own embedding host, key on the chat host: outcome %v, questions %q, rows %v:\n%s", outcome, questions, rows, out)
	}
	for name, c := range map[string]struct {
		chat, embed string
		confirmed   []string
	}{
		"embedding key": {"https://api.anthropic.com", "http://peer:8080", []string{seedEmbedName}},
		"chat key":      {"http://proxy:8080", "https://embed:8443", []string{seedChatName}},
	} {
		m := newInitMock(t, serverAdmin, nil)
		var questions []string
		answers := []string{c.chat, "anthropic", "claude", "e", "", c.embed, "openai", "y", "y"}
		ask := backendsAsk{
			line: func(q string) string {
				questions = append(questions, q)
				if len(answers) == 0 {
					return ""
				}
				a := answers[0]
				answers = answers[1:]
				return a
			},
			secret: func(string) (string, error) { return modelKey, nil },
		}
		out := captureStdout(t, func() {
			_ = captureStderr(t, func() { _ = runBackendsStep(m.client(), ask) })
		})
		var confirmed []string
		for _, name := range []string{seedChatName, seedEmbedName} {
			if createdByName(m)[name]["confirm_plaintext_credential"] == true {
				confirmed = append(confirmed, name)
			}
		}
		if len(m.creates) != 2 || asked(questions) != 1 || !slices.Equal(confirmed, c.confirmed) {
			t.Errorf("anthropic, %s: creates %d, questions %q, confirmed %v, want %v:\n%s", name, len(m.creates), questions, confirmed, c.confirmed, out)
		}
	}

	// No question where there is nothing to confirm.
	for _, c := range []struct{ host, key string }{{"https://peer:8443", modelKey}, {"http://gpu:8000", "sk-provider"}} {
		m, questions, out, outcome = run(c.host, c.key, "", "y")
		if outcome != backendsServing || asked(questions) != 0 || createdByName(m)[seedChatName]["confirm_plaintext_credential"] != nil {
			t.Errorf("%s: outcome %v, questions %q, chat %v:\n%s", c.host, outcome, questions, createdByName(m)[seedChatName], out)
		}
	}
}

// #708 point 2: a pool with a chat row without a window and no embedding row
// is put right in ONE run: the window is asked and declared before the seed,
// which names a chat row without one as unserved and ends the run. Before,
// the first run wrote the embedding row and failed, and a second repaired the
// chat row.
func TestInitBackendsStepRepairsTheChatRowBeforeItSeedsTheEmbeddingRow(t *testing.T) {
	m := newInitMock(t, serverAdmin, []map[string]any{
		{"id": "id-chat", "name": seedChatName, "scope": "_global", "enabled": true, "protocol": "ollama",
			"base_url": "http://gpu:11434", "roles": []string{"synthesis", "translate", "chat", "digest", "dream"}},
	})
	m.reachable["id-chat"] = true
	ask, _ := scriptedAsk([]string{
		"",                                                          // the window: the server's
		"http://gpu:11434", "", "qwen3", "qwen3-embedding", "", "n", // the seed's questions
	}, "")
	var outcome backendsOutcome
	out := captureStdout(t, func() {
		_ = captureStderr(t, func() { outcome = runBackendsStep(m.client(), ask) })
	})
	if outcome != backendsServing {
		t.Fatalf("one run must leave a serving pool; outcome %v:\n%s", outcome, out)
	}
	if len(m.updates) != 1 || m.updates[0]["id"] != "id-chat" || numberOf(m.updates[0]["data"].(map[string]any)["num_ctx"]) != 32768 {
		t.Errorf("updates = %v, want chat-primary's num_ctx 32768", m.updates)
	}
	if len(m.creates) != 1 || createdByName(m)[seedEmbedName] == nil {
		t.Errorf("creates = %v, want the embedding row alone", m.creates)
	}
	if strings.Contains(out, "seed failed") {
		t.Errorf("output:\n%s", out)
	}
}

// #708 point 5: a base URL that answers 404 to every request, the chat
// included, is named before anybody is asked for a window: nothing is written
// by a first seed, interactive or not, and a found row is left to the model
// probe that names the failed request. Where only the window endpoints are
// missing the question stays, with a failed chat named next to it.
func TestWindowQuestionComesAfterTheBaseURLsVerdict(t *testing.T) {
	refuse := func(string) string { t.Error("a question was asked"); return "8192" }
	noAPI := map[string]any{"tokens": 0, "reason": "no_api"}
	spec := seedSpec{Chat: seedBackend{Host: "http://gpu:8000/v1", Protocol: "openai", Model: "qwen3"},
		Embed: seedBackend{Host: "http://gpu:8000/v1", Protocol: "openai", Model: "e"}}
	for name, ask := range map[string]askWindowFunc{"seed": nil, "init": initAskWindow(backendsAsk{line: refuse})} {
		m := newInitMock(t, serverAdmin, nil)
		m.window, m.windowCheck = noAPI, "error: bad_request"
		var err error
		_ = captureStderr(t, func() {
			_ = captureStdout(t, func() {
				err = runBackendsSeed(func() (*Client, error) { return m.client(), nil }, spec, false, ask)
			})
		})
		if err == nil || len(m.creates) != 0 {
			t.Fatalf("%s: err %v, creates %v", name, err, m.creates)
		}
		for _, want := range []string{"http://gpu:8000/v1 does not answer for qwen3", "404 to every request", "before /v1", "Nothing was written"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: refusal lacks %q: %v", name, want, err)
			}
		}
		if strings.Contains(err.Error(), "--num-ctx") {
			t.Errorf("%s: a window does not help here: %v", name, err)
		}
	}

	rows := func() []map[string]any {
		return []map[string]any{
			{"id": "id-chat", "name": "chat-primary", "scope": "_global", "enabled": true, "protocol": "openai",
				"base_url": "http://gpu:8000/v1", "roles": []string{"synthesis", "chat"}},
			{"id": "id-embed", "name": "embed-primary", "scope": "_global", "enabled": true,
				"base_url": "http://gpu:8000", "roles": []string{"embed"}},
		}
	}
	for name, c := range map[string]struct{ window map[string]any }{
		"no_api":                       {noAPI},
		"no_window_endpoint_and_error": {map[string]any{"tokens": 0, "reason": "http_status_404"}},
	} {
		m := newInitMock(t, serverAdmin, rows())
		m.reachable["id-chat"], m.reachable["id-embed"] = true, true
		m.window, m.windowCheck = c.window, "error: bad_request"
		m.models = map[string][]map[string]any{"id-chat": {{"model": "qwen3", "roles": []string{"synthesis", "chat"}, "check": "error: bad_request"}}}
		var outcome backendsOutcome
		out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), backendsAsk{line: refuse}) })
		if outcome != backendsBroken || len(m.updates) != 0 || !strings.Contains(out, "answered the request for qwen3 with error: bad_request") {
			t.Errorf("%s: outcome %v, updates %v:\n%s", name, outcome, m.updates, out)
		}
	}

	gap := describeWindowGap("qwen3", windowProbeAnswer{Check: "error: auth", Window: windowAnswer{Reason: "http_status_404"}})
	if !strings.Contains(gap, "no endpoint that names a window") || !strings.Contains(gap, "chat request for qwen3 failed too (error: auth)") {
		t.Errorf("gap = %q", gap)
	}
	if ok := describeWindowGap("qwen3", windowProbeAnswer{Check: "ok", Window: windowAnswer{Reason: "http_status_404"}}); strings.Contains(ok, "failed") {
		t.Errorf("gap = %q", ok)
	}
}

// #708 point 6: a 400 that is not ctxd's refusal of the row — a proxy's in
// front of it, with a body of its own — says nothing about the row: the seed
// shows it and says how to give the window, as for every other failed read.
func TestSeedReadsAProxys400AsAFailedProbe(t *testing.T) {
	spec := seedSpec{Chat: seedBackend{Host: "http://gpu:8000", Protocol: "openai", Model: "qwen3"},
		Embed: seedBackend{Host: "http://gpu:8000", Protocol: "openai", Model: "e"}}
	for name, body := range map[string]string{
		"html": "<html><body><h1>400 Bad request</h1>Your browser sent an invalid request.</body></html>",
		"json": `{"error":"request blocked by policy"}`,
	} {
		m := newInitMock(t, serverAdmin, nil)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), `"probe":"window"`) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(body))
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			m.route(w, r)
		}))
		c := NewClient(Config{BaseURL: proxy.URL, Key: "k"})
		var err error
		_ = captureStderr(t, func() {
			_ = captureStdout(t, func() { err = runBackendsSeed(func() (*Client, error) { return c, nil }, spec, false, nil) })
		})
		proxy.Close()
		if err == nil || len(m.creates) != 0 {
			t.Fatalf("%s: err %v, creates %v", name, err, m.creates)
		}
		var refused windowProbeRefusal
		if errors.As(err, &refused) || strings.Contains(err.Error(), "older ctxd") {
			t.Errorf("%s: read as ctxd's word on the row: %v", name, err)
		}
		for _, want := range []string{"HTTP 400", "--num-ctx", "Nothing was written"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: lacks %q: %v", name, want, err)
			}
		}
	}
}

// #708 point 3 on init's side: a model the row's extra_body sends is named as
// such, and the repair points there, not at the model_map it replaces.
func TestModelHintNamesTheExtraBodyModel(t *testing.T) {
	row := backendRow{Name: "chat-primary", ID: "id", BaseURL: "http://gpu:8000"}
	h := modelHint(row, &rowModel{Model: "qwen5", Replaces: []string{"qwen3"}, Check: "error: bad_request", Served: new(bool)})
	if !strings.Contains(h, "does not serve qwen5, which the row's extra_body.model asks for instead of qwen3") ||
		!strings.Contains(h, "in its extra_body.model") || strings.Contains(h, "in its model_map") {
		t.Errorf("hint = %q", h)
	}
	if h = modelHint(row, &rowModel{Model: "qwen3", Check: "error: bad_request", Served: new(bool)}); !strings.Contains(h, "in its model_map") || strings.Contains(h, "extra_body") {
		t.Errorf("hint = %q", h)
	}
}

// #708: an openrouter-class row declares no window and gets one per request,
// where its providers name one. The server's answer says whether they do; init
// said "ready" over a row that has none and refuses every question.
func TestInitBackendsStepReadsTheWindowPerRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window map[string]any
		want   backendsOutcome
		says   string
	}{
		{"named", map[string]any{"tokens": 0, "reason": "no_discovery", "auto": map[string]any{"tokens": 122880}}, backendsServing, ""},
		{"a server before it", map[string]any{"tokens": 0, "reason": "no_discovery"}, backendsServing, ""},
		{"discovery off", map[string]any{"tokens": 0, "auto": map[string]any{"tokens": 0, "reason": "off"}}, backendsBroken, "pool.openrouter_window_ttl is 0"},
		{"none named", map[string]any{"tokens": 0, "auto": map[string]any{"tokens": 0, "reason": "no_provider_window"}}, backendsBroken, "no provider window was found"},
		{"none named, the fallback plans it", map[string]any{"tokens": 0, "fallback": 8192, "auto": map[string]any{"tokens": 0, "reason": "no_provider_window"}}, backendsServing, ""},
	} {
		m := newInitMock(t, serverAdmin, []map[string]any{
			{"id": "id-chat", "name": "chat-primary", "scope": "_global", "enabled": true, "protocol": "openai", "provider_class": "openrouter",
				"base_url": "https://openrouter.ai/api", "roles": []string{"synthesis", "chat"}},
			{"id": "id-embed", "name": "embed-primary", "scope": "_global", "enabled": true,
				"base_url": "http://gpu:8081", "roles": []string{"embed"}},
		})
		m.reachable["id-chat"], m.reachable["id-embed"] = true, true
		m.window = tc.window
		ask, _ := scriptedAsk(nil, "")
		var outcome backendsOutcome
		out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), ask) })
		if outcome != tc.want || !strings.Contains(out, tc.says) || (tc.says != "") != strings.Contains(out, "(no window)") {
			t.Errorf("%s: outcome %v, want %v and %q:\n%s", tc.name, outcome, tc.want, tc.says, out)
		}
	}
}

// A second openrouter-class row of the chain has no window either where its
// providers name none: the budget refuses the chain for it as for any other.
func TestInitBackendsStepReadsTheWindowPerRequestOfAFallbackRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		auto map[string]any
		want backendsOutcome
	}{
		{"named", map[string]any{"tokens": 122880}, backendsServing},
		{"none named", map[string]any{"tokens": 0, "reason": "no_provider_window"}, backendsBroken},
	} {
		m := newInitMock(t, serverAdmin, []map[string]any{
			{"id": "id-chat", "name": "chat-primary", "scope": "_global", "enabled": true, "num_ctx": 32768, "priority": 100,
				"base_url": "http://gpu:8000", "roles": []string{"synthesis", "chat"}},
			{"id": "id-or", "name": "chat-fallback", "scope": "_global", "enabled": true, "priority": 10, "protocol": "openai",
				"provider_class": "openrouter", "base_url": "https://openrouter.ai/api", "roles": []string{"synthesis"}},
			{"id": "id-embed", "name": "embed-primary", "scope": "_global", "enabled": true,
				"base_url": "http://gpu:8000", "roles": []string{"embed"}},
		})
		m.reachable["id-chat"], m.reachable["id-embed"], m.reachable["id-or"] = true, true, true
		m.window = map[string]any{"declared": 32768}
		m.windowOf = map[string]map[string]any{"id-or": {"tokens": 0, "auto": tc.auto}}
		ask, _ := scriptedAsk(nil, "")
		var outcome backendsOutcome
		out := captureStdout(t, func() { outcome = runBackendsStep(m.client(), ask) })
		if outcome != tc.want || (tc.want == backendsBroken) != strings.Contains(out, "chat-fallback declares no context window") {
			t.Errorf("%s: outcome %v, want %v:\n%s", tc.name, outcome, tc.want, out)
		}
	}
}
