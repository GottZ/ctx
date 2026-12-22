//go:build integration

// Issue #701 end to end: a pool seeded the way `ctx backends seed` seeds it —
// the full cobra tree against the production manage surface on a real PG18 —
// answers a question through the real synthesis path (llm.Synthesize with the
// settings a query takes), with a stand-in model server on the other side.
// Before #701 the README's seed shorthand wrote a chat row without num_ctx and
// every question failed at the prompt budget (promptguard.ErrUndeclaredWindow,
// `synthesis failed`); the probe behind the issue ran it on the openai wire,
// these tests run it on both.
//
//	cd go && go test -tags=integration ./internal/handler/ -run 'TestSeedWindow|TestBackendWindowWarning' -count=1 -v
package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/settings"
)

// askQuestion synthesizes one answer over the pool as it stands now.
func (sh *seedHarness) askQuestion() (*llm.SynthesisResult, error) {
	sh.t.Helper()
	if err := sh.bp.Reload(sh.ctx); err != nil {
		sh.t.Fatalf("pool reload: %v", err)
	}
	sources := []llm.Source{{
		ID: "00000000-0000-0000-0000-000000000701", Title: "Backups", Category: "ops",
		Content: "The nightly backup runs at 02:00 and keeps 14 days.", Score: 0.9, AgeDays: 1,
	}}
	return llm.Synthesize(sh.ctx, sh.pool, sh.bp, nil, sh.cfg.Snapshot().SynthesisSettings(), backends.SensPersonal,
		"When does the backup run?", sources, nil, "", backends.GlobalScope,
		llm.Admission{Admitter: sh.adm, Class: dispatch.ClassInteractive})
}

// numCtxOf reads a row's declared window from the table.
func (sh *seedHarness) numCtxOf(name string) int {
	sh.t.Helper()
	var n *int
	if err := sh.pool.QueryRow(sh.ctx, `SELECT num_ctx FROM context_backends WHERE name = $1`, name).Scan(&n); err != nil {
		sh.t.Fatalf("num_ctx of %s: %v", name, err)
	}
	if n == nil {
		return 0
	}
	return *n
}

func (sh *seedHarness) baseURLOf(name string) string {
	sh.t.Helper()
	var u string
	if err := sh.pool.QueryRow(sh.ctx, `SELECT base_url FROM context_backends WHERE name = $1`, name).Scan(&u); err != nil {
		sh.t.Fatalf("base_url of %s: %v", name, err)
	}
	return u
}

// assertAnswers is the functional check: the question is answered by the
// stand-in's chat model.
func assertAnswers(t *testing.T, sh *seedHarness) {
	t.Helper()
	res, err := sh.askQuestion()
	if err != nil {
		t.Fatalf("the seeded pool answers no question: %v", err)
	}
	if !strings.Contains(res.Answer, standInAnswer) {
		t.Fatalf("answer = %q, want the stand-in's", res.Answer)
	}
}

// The README quickstart, verbatim in form: `ctx backends seed --host …
// --model … --embed-model …` against an Ollama. The seed reads the window
// Ollama runs the chat model with (the model loaded by the one-token chat, its
// context_length in /api/ps), declares it, and the question is answered — with
// that window sent to Ollama as num_ctx.
func TestSeedWindowShorthandOnOllamaAnswersAQuestion(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	ollama := newModelStandIn(t, "ollama", []string{"qwen3:latest"}, []string{"qwen3-embedding:latest"})
	ollama.runCtx = 4096

	out, err := sh.seed("--host", ollama.URL(), "--model", "qwen3", "--embed-model", "qwen3-embedding")
	if err != nil {
		t.Fatalf("seed: %v (%s)", err, out)
	}
	if got := sh.numCtxOf("chat-primary"); got != 4096 {
		t.Fatalf("chat-primary num_ctx = %d, want the 4096 Ollama runs the model with", got)
	}
	var res struct {
		Windows map[string]struct {
			Tokens int    `json:"tokens"`
			Source string `json:"source"`
		} `json:"windows"`
	}
	if jerr := json.Unmarshal([]byte(out), &res); jerr != nil || res.Windows["chat-primary"].Tokens != 4096 ||
		res.Windows["chat-primary"].Source != backends.WindowSourceOllamaPS {
		t.Errorf("result document windows = %+v (%v), want chat-primary 4096 from /api/ps", res.Windows, jerr)
	}
	if got := sh.numCtxOf("embed-primary"); got != 0 {
		t.Errorf("embed-primary num_ctx = %d, want none: the seed declares the chat window only", got)
	}
	assertAnswers(t, sh)
	sent := ollama.numCtxSent()
	if len(sent) < 2 || sent[len(sent)-1] != 4096 {
		t.Errorf("num_ctx on the wire = %v, want the declared 4096 on the question's chat", sent)
	}
}

// The probe behind #701 on the openai wire: a chat row seeded from a file
// without num_ctx. llama.cpp names its window in /props; the row carries it
// and the question is answered.
func TestSeedWindowFileOnOpenAIAnswersAQuestion(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	llama := newModelStandIn(t, "openai", []string{"qwen4"}, []string{"harrier-oss-v1-0.6b"})
	llama.propsNCtx["qwen4"] = 24576

	spec := `{"chat":{"host":"` + llama.URL() + `","protocol":"openai","model":"qwen4"},` +
		`"embed":{"host":"` + llama.URL() + `","protocol":"openai","model":"harrier-oss-v1-0.6b"}}`
	if out, err := sh.seed("--file", sh.specFile(spec)); err != nil {
		t.Fatalf("seed: %v (%s)", err, out)
	}
	if got := sh.numCtxOf("chat-primary"); got != 24576 {
		t.Fatalf("chat-primary num_ctx = %d, want llama.cpp's 24576", got)
	}
	assertAnswers(t, sh)
}

// A keyed server: the seed seals the key first and the window probe reaches
// the server with it, so the window of a keyed engine is read too.
func TestSeedWindowOfAKeyedServer(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	vllm := newModelStandIn(t, "openai", []string{"qwen4"}, []string{"embed"})
	vllm.maxModelLen["qwen4"] = 65536
	vllm.requireKey = "sk-engine"
	spec := `{"chat":{"host":"` + vllm.URL() + `","protocol":"openai","model":"qwen4","api_key":"sk-engine"},` +
		`"embed":{"host":"` + vllm.URL() + `","protocol":"openai","model":"embed","api_key":"sk-engine"}}`
	if out, err := sh.seed("--file", sh.specFile(spec)); err != nil {
		t.Fatalf("seed: %v (%s)", err, out)
	}
	if got := sh.numCtxOf("chat-primary"); got != 65536 {
		t.Fatalf("num_ctx = %d, want the keyed server's 65536", got)
	}
	// The question runs over a pool that resolves sealed keys, as ctxd's does
	// (the harness pool resolves none).
	sh.bp = backends.NewPool(sh.pool, settings.BackendSecretResolver(sh.pool))
	assertAnswers(t, sh)
}

// A server that names no window: the seed refuses before any row is written
// and says how to give one; given, the store answers.
func TestSeedWindowRefusesWithoutAWindowAndTakesAGivenOne(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	srv := newModelStandIn(t, "openai", []string{"qwen4"}, []string{"embed"})
	host := srv.URL()

	spec := `{"chat":{"host":"` + host + `","protocol":"openai","model":"qwen4"},` +
		`"embed":{"host":"` + host + `","protocol":"openai","model":"embed"}}`
	out, err := sh.seed("--file", sh.specFile(spec))
	if err == nil {
		t.Fatalf("a chat row without a window must be refused, the seed succeeded: %s", out)
	}
	for _, want := range []string{"no context window", "--num-ctx", "num_ctx", "synthesis failed", "Nothing was written"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %v", want, err)
		}
	}
	if rows := sh.rows(); len(rows) != 0 {
		t.Fatalf("the refusal wrote rows: %v", rows)
	}

	spec = `{"chat":{"host":"` + host + `","protocol":"openai","model":"qwen4","num_ctx":8192},` +
		`"embed":{"host":"` + host + `","protocol":"openai","model":"embed"}}`
	if out, err := sh.seed("--file", sh.specFile(spec)); err != nil {
		t.Fatalf("seed with num_ctx: %v (%s)", err, out)
	}
	if got := sh.numCtxOf("chat-primary"); got != 8192 {
		t.Fatalf("num_ctx = %d, want the given 8192", got)
	}
	assertAnswers(t, sh)
}

// A base URL with a wrong path (#708 point 5): it answers 404 to every
// request, so no window given by hand helps. The seed names that and writes
// nothing, on both wires; with the right one it answers.
func TestSeedWindowNamesABaseURLWithAWrongPath(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	openai := newModelStandIn(t, "openai", []string{"qwen4"}, []string{"embed"})
	openai.maxModelLen["qwen4"] = 32768
	ollama := newModelStandIn(t, "ollama", []string{"qwen3:latest"}, []string{"qwen3-embedding:latest"})
	for _, c := range []struct{ host, protocol, model, embed string }{
		{openai.URL() + "/v1", "openai", "qwen4", "embed"},
		{ollama.URL() + "/api", "ollama", "qwen3", "qwen3-embedding"},
	} {
		spec := `{"chat":{"host":"` + c.host + `","protocol":"` + c.protocol + `","model":"` + c.model + `"},` +
			`"embed":{"host":"` + c.host + `","protocol":"` + c.protocol + `","model":"` + c.embed + `"}}`
		out, err := sh.seed("--file", sh.specFile(spec))
		if err == nil {
			t.Fatalf("%s: a base URL without any API was seeded: %s", c.host, out)
		}
		for _, want := range []string{c.host + " does not answer for " + c.model, "404 to every request", "Nothing was written"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: refusal lacks %q: %v", c.host, want, err)
			}
		}
		if strings.Contains(err.Error(), "--num-ctx") {
			t.Errorf("%s: a window does not help here: %v", c.host, err)
		}
		if rows := sh.rows(); len(rows) != 0 {
			t.Fatalf("%s: the refusal wrote rows: %v", c.host, rows)
		}
	}
	spec := `{"chat":{"host":"` + openai.URL() + `","protocol":"openai","model":"qwen4"},` +
		`"embed":{"host":"` + openai.URL() + `","protocol":"openai","model":"embed"}}`
	if out, err := sh.seed("--file", sh.specFile(spec)); err != nil {
		t.Fatalf("the right base URL: %v (%s)", err, out)
	}
	assertAnswers(t, sh)
}

// A chat model named by an alias of a llama.cpp router (#708 point 4): the
// router's window is the row's, and the question asked under the alias is
// answered. Before, the seed refused with not_listed.
func TestSeedWindowOfARouterModelNamedByItsAlias(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	router := newModelStandIn(t, "openai", []string{"Qwen4-35B-A3B"}, []string{"harrier-oss-v1-0.6b"})
	router.propsNCtx["Qwen4-35B-A3B"] = 24576
	router.aliases = map[string]string{"chat": "Qwen4-35B-A3B"}
	spec := `{"chat":{"host":"` + router.URL() + `","protocol":"openai","model":"chat"},` +
		`"embed":{"host":"` + router.URL() + `","protocol":"openai","model":"harrier-oss-v1-0.6b"}}`
	if out, err := sh.seed("--file", sh.specFile(spec)); err != nil {
		t.Fatalf("seed: %v (%s)", err, out)
	}
	if got := sh.numCtxOf("chat-primary"); got != 24576 {
		t.Fatalf("num_ctx = %d, want the router's 24576 for the alias", got)
	}
	assertAnswers(t, sh)
}

// The shorthand's own window: --num-ctx is declared as given, nothing asked
// of the server; --embed-host puts the embedding row on its own server.
func TestSeedWindowShorthandNumCtxAndEmbedHost(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	chat := newModelStandIn(t, "ollama", []string{"qwen3:latest"}, nil)
	emb := newModelStandIn(t, "ollama", nil, []string{"qwen3-embedding:latest"})

	if out, err := sh.seed("--host", chat.URL(), "--embed-host", emb.URL(), "--model", "qwen3",
		"--embed-model", "qwen3-embedding", "--num-ctx", "16384"); err != nil {
		t.Fatalf("seed: %v (%s)", err, out)
	}
	if got := sh.numCtxOf("chat-primary"); got != 16384 {
		t.Errorf("num_ctx = %d, want the given 16384", got)
	}
	if sh.baseURLOf("chat-primary") != chat.URL() || sh.baseURLOf("embed-primary") != emb.URL() {
		t.Errorf("hosts: chat %s, embed %s — want the two servers", sh.baseURLOf("chat-primary"), sh.baseURLOf("embed-primary"))
	}
	for _, r := range chat.seen() {
		if strings.HasPrefix(r, "POST /api/show") || strings.HasPrefix(r, "GET /api/ps") {
			t.Errorf("a given window asks the server nothing; it was asked %q", r)
		}
	}
	assertAnswers(t, sh)
}

// A re-run of the seed over a chat row that declares no window (a pool seeded
// before #701): the row is not rewritten, it is named with the update that
// repairs it — the window its server reports — and the run fails. After the
// update the re-run is the clean no-op it was.
func TestSeedWindowNamesAPresentChatRowWithoutAWindow(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	srv := newModelStandIn(t, "openai", []string{"qwen4"}, []string{"embed"})
	srv.maxModelLen["qwen4"] = 32768
	host := srv.URL()
	for _, row := range []map[string]any{
		{"name": "chat-primary", "base_url": host, "protocol": "openai", "trust": "full-trust", "confirm_trust_elevation": true,
			"roles": []string{"synthesis", "translate", "chat", "digest", "dream"}, "model_map": map[string]any{"default": map[string]any{"model": "qwen4"}}, "priority": 100},
		{"name": "embed-primary", "base_url": host, "protocol": "openai", "trust": "full-trust", "confirm_trust_elevation": true,
			"roles": []string{"embed", "dream-embed"}, "model_map": map[string]any{"default": map[string]any{"model": "embed"}}, "priority": 100},
	} {
		sh.manage(map[string]any{"action": "backend-create", "data": row})
	}
	if _, err := sh.askQuestion(); err == nil {
		t.Fatal("fixture: a chat row without a window must not answer")
	}

	out, stderr, err := sh.seedWithStderr("--host", host, "--model", "qwen4", "--embed-model", "embed")
	if err == nil {
		t.Fatalf("a present chat row without a window passed as seeded: %s", out)
	}
	id := sh.idOf("chat-primary")
	var res struct {
		Unserved []string `json:"unserved"`
		Skipped  []string `json:"skipped"`
	}
	if jerr := json.Unmarshal([]byte(out), &res); jerr != nil || len(res.Unserved) != 1 || res.Unserved[0] != "chat-primary" ||
		len(res.Skipped) != 1 || res.Skipped[0] != "embed-primary" || !strings.Contains(err.Error(), "chat-primary") {
		t.Errorf("the run must name chat-primary as unserved, embed-primary as skipped: %v / %s", err, out)
	}
	repair := `ctx backends update ` + id + ` '{"num_ctx":32768}'`
	if !strings.Contains(stderr, "declares no context window") || !strings.Contains(stderr, repair) {
		t.Errorf("the line must name the missing window and the repair %q; stderr:\n%s", repair, stderr)
	}

	sh.manage(map[string]any{"action": "backend-update", "id": id, "data": map[string]any{"num_ctx": 32768}})
	if out, err := sh.seed("--host", host, "--model", "qwen4", "--embed-model", "embed"); err != nil {
		t.Fatalf("after the repair the re-run is a no-op success: %v (%s)", err, out)
	}
	assertAnswers(t, sh)
}

// seedWithStderr is seed with the seed's stderr lines (its per-row report)
// captured as well.
func (sh *seedHarness) seedWithStderr(args ...string) (string, string, error) {
	sh.t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		sh.t.Fatalf("pipe: %v", err)
	}
	os.Stderr = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	out, runErr := sh.seed(args...)
	_ = w.Close()
	os.Stderr = orig
	return out, <-done, runErr
}

// manage posts one manage request to the installation and returns its
// answer; a failed envelope fails the test.
func (sh *seedHarness) manage(body map[string]any) map[string]any {
	sh.t.Helper()
	raw, _ := json.Marshal(body)
	resp, err := http.Post(sh.srv.URL+"/api/manage", "application/json", bytes.NewReader(raw))
	if err != nil {
		sh.t.Fatalf("manage %v: %v", body["action"], err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out["success"] != true {
		sh.t.Fatalf("manage %v: %v %v", body["action"], out, err)
	}
	return out
}

func (sh *seedHarness) idOf(name string) string {
	sh.t.Helper()
	var id string
	if err := sh.pool.QueryRow(sh.ctx, `SELECT id::text FROM context_backends WHERE name = $1`, name).Scan(&id); err != nil {
		sh.t.Fatalf("id of %s: %v", name, err)
	}
	return id
}

func warningsOf(answer map[string]any) string {
	ws, _ := answer["warnings"].([]any)
	parts := make([]string, 0, len(ws))
	for _, w := range ws {
		s, _ := w.(string)
		parts = append(parts, s)
	}
	return strings.Join(parts, "\n")
}

// backend-create and backend-update name a chat row that cannot answer
// (#701 point 3): it serves synthesis, declares no window, and nothing
// resolves one. The step 5 of the probe (`backends update … base_url`) got no
// word; now it does, until num_ctx is declared.
func TestBackendWindowWarningOnCreateAndUpdate(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	created := sh.manage(map[string]any{"action": "backend-create", "data": map[string]any{
		"name": "chat-a", "base_url": "http://chat-host:8000", "protocol": "openai", "trust": "full-trust",
		"confirm_trust_elevation": true, "roles": []string{"synthesis", "chat"},
		"model_map": map[string]any{"default": map[string]any{"model": "m"}}, "timeouts": map[string]any{"dream": 300},
	}})
	if w := warningsOf(created); !strings.Contains(w, "chat-a serves synthesis and declares no context window") ||
		!strings.Contains(w, "synthesis failed") {
		t.Errorf("create warnings = %q", w)
	}
	id := sh.idOf("chat-a")
	moved := sh.manage(map[string]any{"action": "backend-update", "id": id, "data": map[string]any{"base_url": "http://other:8000"}})
	if w := warningsOf(moved); !strings.Contains(w, "declares no context window") {
		t.Errorf("update warnings = %q", w)
	}
	fixed := sh.manage(map[string]any{"action": "backend-update", "id": id, "data": map[string]any{"num_ctx": 32768}})
	if w := warningsOf(fixed); strings.Contains(w, "context window") {
		t.Errorf("a declared window is still named: %q", w)
	}
	embedOnly := sh.manage(map[string]any{"action": "backend-create", "data": map[string]any{
		"name": "embed-a", "base_url": "http://embed-host:8081", "protocol": "openai", "trust": "full-trust",
		"confirm_trust_elevation": true, "roles": []string{"embed"},
		"model_map": map[string]any{"default": map[string]any{"model": "e"}},
	}})
	if w := warningsOf(embedOnly); strings.Contains(w, "context window") {
		t.Errorf("an embed row is named for a window: %q", w)
	}
}

// The third finding of the probe end to end: a chat row on a server that
// serves only an embedding model. `ctx backends test` (its default now sends
// the model's one-token chat) names the model as not served, with the list.
func TestSeedWindowBackendsTestNamesTheUnservedModel(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	harrierOnly := newModelStandIn(t, "openai", nil, []string{"harrier-oss-v1-0.6b"})
	spec := `{"chat":{"host":"` + harrierOnly.URL() + `","protocol":"openai","model":"Qwen4-35B-A3B-Spark","num_ctx":32768},` +
		`"embed":{"host":"` + harrierOnly.URL() + `","protocol":"openai","model":"harrier-oss-v1-0.6b"}}`
	if out, err := sh.seed("--file", sh.specFile(spec)); err != nil {
		t.Fatalf("seed: %v (%s)", err, out)
	}
	out, err := w5RunCLI(t, sh.srv.URL, "b6112026072800000000000000000000deadbeefdeadbeefdeadbeefdeadbeef",
		"backends", "test", sh.idOf("chat-primary"))
	if err != nil {
		t.Fatalf("backends test: %v (%s)", err, out)
	}
	var got struct {
		Reachable bool `json:"reachable"`
		Models    []struct {
			Served       *bool    `json:"served"`
			ServedModels []string `json:"served_models"`
		} `json:"models"`
	}
	if jerr := json.Unmarshal([]byte(out), &got); jerr != nil {
		t.Fatalf("answer: %v (%s)", jerr, out)
	}
	if !got.Reachable || len(got.Models) != 1 || got.Models[0].Served == nil || *got.Models[0].Served ||
		len(got.Models[0].ServedModels) != 1 || got.Models[0].ServedModels[0] != "harrier-oss-v1-0.6b" {
		t.Errorf("answer = %s, want the chat model named as not served next to harrier", out)
	}
}
