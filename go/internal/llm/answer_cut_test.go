package llm

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

// checkpointQuestion is a question the way ctx_checkpoint's recall sends one: a
// message of 1736 bytes (issue #950).
var checkpointQuestion = strings.Repeat("Bitte prüfe den Zustand des Datenbankservers nach dem Umzug. ", 28)

// answeringRow is a row of the translate role on the wire protocol whose
// server gives one answer: content, the wire's stop reason ("" leaves the
// field out) and the output tokens it counts.
func answeringRow(t *testing.T, protocol backends.Protocol, content, stop string, tokens int) backends.Backend {
	t.Helper()
	var answer map[string]any
	switch protocol {
	case backends.ProtocolOllama:
		answer = map[string]any{"message": map[string]any{"role": "assistant", "content": content}, "done": true, "eval_count": tokens}
		if stop != "" {
			answer["done_reason"] = stop
		}
	case backends.ProtocolOpenAI:
		choice := map[string]any{"message": map[string]any{"role": "assistant", "content": content}}
		if stop != "" {
			choice["finish_reason"] = stop
		}
		answer = map[string]any{"choices": []any{choice}, "usage": map[string]any{"completion_tokens": tokens}}
	case backends.ProtocolAnthropic:
		answer = map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "stop_reason": stop,
			"content": []any{map[string]any{"type": "text", "text": content}}, "usage": map[string]any{"output_tokens": tokens}}
	default:
		t.Fatalf("no wire %q", protocol)
	}
	body, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	row := budgetBackend(srv.URL, 65536)
	if protocol == backends.ProtocolAnthropic {
		row = anthropicTestBackend(srv.URL)
		row.ID, row.Name, row.Enabled, row.Trust = "b", "b", true, backends.TrustFull
	}
	row.Protocol, row.Roles = protocol, []string{backends.RoleTranslate}
	return row
}

// countedRow is row behind a server that counts its calls.
func countedRow(t *testing.T, row backends.Backend) (backends.Backend, *atomic.Int32) {
	t.Helper()
	to, err := url.Parse(row.Host)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	proxy := httputil.NewSingleHostReverseProxy(to)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	row.Host = srv.URL
	return row, &calls
}

func translateOver(t *testing.T, row backends.Backend, question string) (string, error) {
	t.Helper()
	return TranslateQuery(testPrincipalCtx(), nil, questionPool([]backends.Backend{row}), nil, "t",
		backends.SensPersonal, question, "", 0, testAdmission(t, dispatch.ClassInteractive))
}

// TestTranslateQueryKeepsTheQuestionWhenTheAnswerIsCut: an answer the
// provider ended before the model did is the translation of a part of the
// question at best, and the translation replaces the whole question in every
// retrieval arm (issue #950, point 1).
func TestTranslateQueryKeepsTheQuestionWhenTheAnswerIsCut(t *testing.T) {
	const part = "Please check the state of the database server after the move. Since the"
	capOf := func(tokens int) map[string]backends.ModelSpec {
		return map[string]backends.ModelSpec{backends.RoleTranslate: {Model: "m", Params: map[string]any{"max_tokens": float64(tokens)}}}
	}
	tests := []struct {
		name     string
		protocol backends.Protocol
		stop     string
		tokens   int
		models   map[string]backends.ModelSpec
		replaces bool
	}{
		{name: "ollama, cut at the cap", protocol: backends.ProtocolOllama, stop: "length", tokens: 100},
		{name: "openai, cut at the cap", protocol: backends.ProtocolOpenAI, stop: "length", tokens: 100},
		{name: "anthropic, cut at the cap", protocol: backends.ProtocolAnthropic, stop: "max_tokens", tokens: 100},
		{name: "openai, stopped by the content filter", protocol: backends.ProtocolOpenAI, stop: "content_filter", tokens: 14},
		{name: "openai, stopped by the content filter, in capitals", protocol: backends.ProtocolOpenAI, stop: "CONTENT_FILTER", tokens: 14},
		{name: "anthropic, refused", protocol: backends.ProtocolAnthropic, stop: "refusal", tokens: 14},
		{name: "openai, the context window is full", protocol: backends.ProtocolOpenAI, stop: "model_length", tokens: 14},
		{name: "openai, the generation failed", protocol: backends.ProtocolOpenAI, stop: "error", tokens: 14},
		{name: "openai, the generation was aborted", protocol: backends.ProtocolOpenAI, stop: "abort", tokens: 14},
		{name: "ollama, no stop reason, at the cap", protocol: backends.ProtocolOllama, tokens: 100},
		{name: "openai, no stop reason, at the cap", protocol: backends.ProtocolOpenAI, tokens: 100},
		{name: "no stop reason, at the row's lower cap", protocol: backends.ProtocolOpenAI, tokens: 40, models: capOf(40)},

		{name: "ollama, ended by the model", protocol: backends.ProtocolOllama, stop: "stop", tokens: 14, replaces: true},
		{name: "openai, ended by the model", protocol: backends.ProtocolOpenAI, stop: "stop", tokens: 14, replaces: true},
		{name: "anthropic, ended by the model", protocol: backends.ProtocolAnthropic, stop: "end_turn", tokens: 14, replaces: true},
		{name: "ended by the model, in another server's word", protocol: backends.ProtocolOpenAI, stop: "eos", tokens: 14, replaces: true},
		{name: "ended by the model on the cap's last token", protocol: backends.ProtocolOpenAI, stop: "stop", tokens: 100, replaces: true},
		{name: "no stop reason, below the cap", protocol: backends.ProtocolOpenAI, tokens: 99, replaces: true},
		{name: "no stop reason, below the row's higher cap", protocol: backends.ProtocolOpenAI, tokens: 100, models: capOf(200), replaces: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := answeringRow(t, tt.protocol, part, tt.stop, tt.tokens)
			row.ModelMap = tt.models
			want := checkpointQuestion
			if tt.replaces {
				want = part
			}
			got, err := translateOver(t, row, checkpointQuestion)
			if err != nil || got != want {
				t.Errorf("err %v, the question of %d bytes became %q", err, len(checkpointQuestion), got)
			}
		})
	}
}

// repeatingModel answers the temporal prompt the way a model does that keeps
// to it: one date, and the question again behind it if the prompt's JSON line
// asks for it. It writes four bytes a token and stops at the request's cap.
func repeatingModel(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ollamaChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Errorf("request with %d messages: %v", len(req.Messages), err)
			return
		}
		answer := map[string]any{"dates": []any{map[string]any{"ref": "gestern", "date": "2026-12-26", "end": nil, "dir": "past"}}}
		system := strings.TrimSpace(req.Messages[0].Content)
		if strings.Contains(system[strings.LastIndex(system, "\n")+1:], `"query"`) {
			answer["query"] = req.Messages[1].Content
		}
		content, err := json.Marshal(answer)
		if err != nil {
			t.Error(err)
			return
		}
		stop, tokens := "stop", (len(content)+3)/4
		if tokens > req.Options.NumPredict {
			stop, tokens = "length", req.Options.NumPredict
			content = content[:4*tokens]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"message": Message{Role: "assistant", Content: string(content)},
			"done": true, "done_reason": stop, "eval_count": tokens})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func normalizeOver(t *testing.T, row backends.Backend, question string) (*TemporalResult, error) {
	t.Helper()
	return NormalizeTemporal(testPrincipalCtx(), nil, questionPool([]backends.Backend{row}), nil, "t", backends.SensPersonal,
		question, time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC), "", 0, testAdmission(t, dispatch.ClassInteractive))
}

// TestNormalizeTemporalAnswersALongQuestion: a long question gets its dates
// from a model that keeps to the prompt, although the repetition the prompt
// asks for runs into the output cap (issue #950, point 2).
func TestNormalizeTemporalAnswersALongQuestion(t *testing.T) {
	row := budgetBackend(repeatingModel(t).URL, 65536)
	row.Roles = []string{backends.RoleTranslate}
	got, err := normalizeOver(t, row, checkpointQuestion)
	if err != nil || got == nil || len(got.Dates) != 1 || got.Dates[0].Date != "2026-12-26" {
		t.Errorf("a question of %d bytes: result %+v, err %v", len(checkpointQuestion), got, err)
	}
}

// TestNormalizeTemporalNamesTheCut: an answer the provider ended inside its
// dates says so in its error; one the model ended itself does not, and a cut
// behind the closed JSON takes nothing from it.
func TestNormalizeTemporalNamesTheCut(t *testing.T) {
	const date = `{"dates":[{"ref":"gestern","date":"2026-12-26","end":null,"dir":"past"}]}`
	for _, tt := range []struct {
		name, content, stop string
		parses, cut         bool
	}{
		{name: "cut inside the JSON", content: date[:40], stop: "length", cut: true},
		{name: "cut inside the JSON, no stop reason", content: date[:40], cut: true},
		{name: "malformed, ended by the model", content: date[:40], stop: "stop"},
		{name: "cut behind the JSON", content: "```json\n" + date + "\n```\nThe question asks about", stop: "length", parses: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeOver(t, answeringRow(t, backends.ProtocolOpenAI, tt.content, tt.stop, 301), checkpointQuestion)
			if tt.parses {
				if err != nil || got == nil || len(got.Dates) != 1 {
					t.Errorf("result %+v, err %v", got, err)
				}
				return
			}
			if err == nil || strings.Contains(err.Error(), "cut at its output cap (301 tokens, cap 300)") != tt.cut {
				t.Errorf("cut %v, error: %v", tt.cut, err)
			}
		})
	}
}

// TestTranslateQueryLogsTheCut: the question stays without an error, so the
// log is where an operator sees that the row's cap ends the translations. The
// line holds no text of the question or the answer.
func TestTranslateQueryLogsTheCut(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Writer(&buf), nil)))
	defer slog.SetDefault(prev)
	if _, err := translateOver(t, answeringRow(t, backends.ProtocolOpenAI, "Please check", "length", 99), checkpointQuestion); err != nil {
		t.Fatal(err)
	}
	log := buf.String()
	if !strings.Contains(log, "translation dropped") || !strings.Contains(log, "tokens=99 output_cap=100") {
		t.Errorf("no line about the cut: %s", log)
	}
	if strings.Contains(log, "Datenbankserver") || strings.Contains(log, "Please check") {
		t.Errorf("the line quotes the call: %s", log)
	}
}
