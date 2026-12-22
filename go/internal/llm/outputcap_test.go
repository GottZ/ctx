package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

// TestOutputCapIsWhatTheWireSent holds outputCap — what ChatChain reports on
// the answer and OutputCapFor predicts for a row — to the request bodies the
// three non-streaming wires send, over the ways a row changes the cap (issue
// #631).
func TestOutputCapIsWhatTheWireSent(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = nil
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body: %v", err)
		}
		switch r.URL.Path {
		case "/v1/messages":
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn"}`)
		case "/v1/chat/completions":
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`)
		default:
			_, _ = io.WriteString(w, `{"message":{"role":"assistant","content":"hi"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}

	// sent reads the cap out of a body as an engine does:
	// max_completion_tokens where the body states it, else max_tokens.
	sent := func(p backends.Protocol) int {
		v := body["max_completion_tokens"]
		if v == nil {
			v = body["max_tokens"]
		}
		if p == backends.ProtocolOllama {
			o, _ := body["options"].(map[string]any)
			v = o["num_predict"]
		}
		n, _ := v.(float64)
		return max(int(n), 0)
	}
	type kv = map[string]any
	for _, tc := range []struct {
		name          string
		opts          Options
		params, extra kv
		// the caps per wire
		openai, ollama, anthropic int
	}{
		{"the caller's", Options{NumPredict: 600}, nil, nil, 600, 600, 8792},
		{"none", Options{}, nil, nil, 0, 0, 24192},
		{"params.max_tokens", Options{NumPredict: 600}, kv{"max_tokens": float64(300)}, nil, 300, 300, 8492},
		{"params.num_predict", Options{NumPredict: 600}, kv{"num_predict": float64(1200)}, nil, 1200, 1200, 9392},
		{"params under a locked cap", Options{NumPredict: 200, CapLocked: true}, kv{"max_tokens": float64(1200)}, nil, 200, 200, 8392},
		{"scaled", Options{NumPredict: 600, NumPredictScale: 2}, kv{"max_tokens": float64(300)}, nil, 600, 600, 8792},
		{"extra_body.max_tokens", Options{NumPredict: 600, NumPredictScale: 2}, kv{"max_tokens": float64(300)}, kv{"max_tokens": float64(500)}, 500, 600, 500},
		{"extra_body.max_tokens, a Go int", Options{NumPredict: 600}, nil, kv{"max_tokens": 500}, 500, 600, 500},
		{"extra_body.max_tokens null", Options{NumPredict: 600}, nil, kv{"max_tokens": nil}, 0, 600, 0},
		{"extra_body.max_tokens no number", Options{NumPredict: 600}, nil, kv{"max_tokens": "500"}, 0, 600, 0},
		{"extra_body.max_tokens -1", Options{NumPredict: 600}, nil, kv{"max_tokens": float64(-1)}, 0, 600, 0},
		{"exact on the anthropic wire", Options{NumPredict: 1, ExactMaxTokens: true}, nil, nil, 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for p, want := range map[backends.Protocol]int{
				backends.ProtocolOpenAI: tc.openai, backends.ProtocolOllama: tc.ollama, backends.ProtocolAnthropic: tc.anthropic,
			} {
				checkOutputCap(t, srv.URL, p, tc.opts, tc.params, tc.extra, want, sent, adm)
			}
		})
	}
	// max_completion_tokens is a field of the openai wire only (the anthropic
	// one refuses it at validation, the ollama one sends no foreign key).
	for _, tc := range []struct {
		name          string
		params, extra kv
		want          int
	}{
		{"extra_body.max_completion_tokens below", nil, kv{"max_completion_tokens": float64(300)}, 300},
		{"extra_body.max_completion_tokens above", nil, kv{"max_completion_tokens": float64(900)}, 900},
		{"extra_body.max_completion_tokens null", nil, kv{"max_completion_tokens": nil}, 600},
		{"extra_body.max_completion_tokens instead", nil, kv{"max_tokens": nil, "max_completion_tokens": float64(900)}, 900},
		{"params.max_completion_tokens", kv{"max_completion_tokens": float64(300)}, nil, 300},
		{"extra_body over params", kv{"max_completion_tokens": float64(300)}, kv{"max_completion_tokens": float64(400)}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkOutputCap(t, srv.URL, backends.ProtocolOpenAI, Options{NumPredict: 600}, tc.params, tc.extra, tc.want, sent, adm)
		})
	}
}

// checkOutputCap sends one call through ChatChain on a row of protocol p and
// compares the cap its body states with want, with the answer's OutputCap and
// with OutputCapFor.
func checkOutputCap(t *testing.T, host string, p backends.Protocol, opts Options, params, extra map[string]any,
	want int, sent func(backends.Protocol) int, adm Admission,
) {
	t.Helper()
	row := backends.Backend{
		Name: "row", Host: host, Protocol: p, Trust: backends.TrustFull, ExtraBody: extra,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}, "dream": {Model: "m", Params: params}},
	}
	resp, _, _, err := ChatChain(context.Background(), []backends.Backend{row}, "dream", "sys", "usr", opts, "", 5*time.Second, nil, adm)
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	if got := sent(p); got != want {
		t.Errorf("%s: the body states %d, want %d", p, got, want)
	}
	if resp.OutputCap != want {
		t.Errorf("%s: OutputCap = %d, want the %d the body states", p, resp.OutputCap, want)
	}
	if got := OutputCapFor(&row, "dream", opts); got != want {
		t.Errorf("%s: OutputCapFor = %d, want %d", p, got, want)
	}
}

// TestAnthropicLimitErrorNamesTheCapSent: the error of an answer that ended
// at the limit without text names the max_tokens the request carried, a row's
// pin included — the number an operator has to change.
func TestAnthropicLimitErrorNamesTheCapSent(t *testing.T) {
	rec := newAnthropicRecorder(t, http.StatusOK, `{"content":[],"stop_reason":"max_tokens","usage":{"output_tokens":700}}`, nil)
	row := anthropicTestBackend(rec.srv.URL)
	row.ExtraBody = map[string]any{"max_tokens": float64(700)}
	_, err := Chat(context.Background(), row, "sys", "usr", Options{NumPredict: 100}, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "max_tokens=700,") {
		t.Fatalf("err %v, want it to name max_tokens=700", err)
	}

	// The stream, held to a ceiling of 52 over a limit of 40: with the reserve
	// of medium 8244.
	rec = newAnthropicRecorder(t, http.StatusOK, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{}}}\n\n"+
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":8244}}\n\n"+
		"data: {\"type\":\"message_stop\"}\n\n", nil)
	row = anthropicTestBackend(rec.srv.URL)
	row.ExtraBody = map[string]any{"max_tokens": float64(20000)}
	_, err = ChatStreamBackend(context.Background(), row, "m", []ChatMsg{{Role: "user", Content: "hi"}}, nil,
		Options{NumPredict: 40, OutputCeiling: 52}, 5*time.Second, func(StreamEvent) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "max_tokens=8244,") {
		t.Fatalf("stream: err %v, want it to name max_tokens=8244", err)
	}
	if _, body, _ := rec.recorded(); body["max_tokens"] != float64(8244) {
		t.Fatalf("stream: sent max_tokens %v, want 8244", body["max_tokens"])
	}
}
