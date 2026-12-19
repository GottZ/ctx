package oai_test

// The answer of a walk that ran out of rows through the real routes (#732):
// the route answers by the attempt the walk names — the failure of a row
// that could still take the prompt, read against such rows only — not by
// the last attempt. Chat (non-stream and stream), embeddings and rerank map
// the walk's end the same way.

import (
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/oai"
)

// refuseContext answers 400 with an engine's context-length text.
func refuseContext(w http.ResponseWriter, window int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = fmt.Fprintf(w, `{"error":{"message":"This model's maximum context length is %d tokens."}}`, window)
}

// failWith answers status with a Retry-After of retryAfter seconds.
func failWith(w http.ResponseWriter, status int, retryAfter string) {
	w.Header().Set("Retry-After", retryAfter)
	w.WriteHeader(status)
}

// Three rows in every order: narrow (window 500) is rate limited with a short
// Retry-After, open (unknown window) answers 503 with a long one, engine
// (window 1000) refuses the prompt. narrow is ruled out by the floor the
// refusal sets, so the answer is open's: 503 upstream_unavailable with its
// Retry-After — never the refusal (point 6), never narrow's Retry-After.
func TestChatWalkEndAnswersByTheOpenRow(t *testing.T) {
	type spec struct {
		name    string
		numCtx  int
		respond func(w http.ResponseWriter, _ *http.Request)
	}
	specs := []spec{
		{"narrow", 500, func(w http.ResponseWriter, _ *http.Request) { failWith(w, http.StatusTooManyRequests, "1") }},
		{"open", 0, func(w http.ResponseWriter, _ *http.Request) { failWith(w, http.StatusServiceUnavailable, "9") }},
		{"engine", 1000, func(w http.ResponseWriter, _ *http.Request) { refuseContext(w, 1000) }},
	}
	orders := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	for _, stream := range []string{"", `,"stream":true`} {
		for _, order := range orders {
			var rows []backends.Backend
			var names []string
			for pos, j := range order {
				u := newUpstream(t, answerSGLang)
				u.setRespond(specs[j].respond)
				rows = append(rows, floorRow(u, specs[j].name, 30-10*pos, specs[j].numCtx, false))
				names = append(names, specs[j].name)
			}
			r := newChatRig(t, rows, 4, 1)
			a := r.post(t, wordsBody("chat", 1500, stream))
			code, _, _ := a.envelope(t)
			if a.status != http.StatusServiceUnavailable || code != oai.CodeUpstreamUnavailable || a.header.Get("Retry-After") != "9" {
				t.Errorf("stream=%q order %v: %d %s Retry-After %q, want 503 upstream_unavailable with open's Retry-After 9",
					stream, names, a.status, a.body, a.header.Get("Retry-After"))
			}
		}
	}
}

// A row that loops (508 federation_loop) is the only row that could still
// take the prompt; the other row refused it. In both orders the answer is
// the loop's 508, read against the open rows (every one of them looped) —
// not the refusal, not a 503.
func TestChatWalkEndAnswersTheLoopOfTheOpenRow(t *testing.T) {
	for _, loopFirst := range []bool{true, false} {
		loop, engine := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
		loop.setRespond(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusLoopDetected)
			_, _ = io.WriteString(w, `{"error":{"code":"federation_loop","message":"loop"}}`)
		})
		engine.setRespond(func(w http.ResponseWriter, _ *http.Request) { refuseContext(w, 1000) })
		pl, pe := 20, 10
		if !loopFirst {
			pl, pe = 10, 20
		}
		r := newChatRig(t, []backends.Backend{floorRow(loop, "loop", pl, 0, false), floorRow(engine, "engine", pe, 1000, false)}, 4, 1)
		a := r.post(t, wordsBody("chat", 1500))
		if code, _, _ := a.envelope(t); a.status != http.StatusLoopDetected || code != oai.CodeFederationLoop {
			t.Errorf("loop first %v: %d %s, want 508 federation_loop", loopFirst, a.status, a.body)
		}
	}
}

// The embeddings route: open (unknown window) fails, engine (window 1000)
// refuses — in both orders the answer is open's 503.
func TestEmbedWalkEndAnswersByTheOpenRow(t *testing.T) {
	for _, openFirst := range []bool{true, false} {
		open, engine := newEmbedEngine(t, 8), newEmbedEngine(t, 8)
		open.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool {
			failWith(w, http.StatusServiceUnavailable, "9")
			return true
		})
		engine.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool {
			refuseContext(w, 1000)
			return true
		})
		po, pe := 20, 10
		if !openFirst {
			po, pe = 10, 20
		}
		ro, re := open.row("open", backends.ProtocolOpenAI, po), engine.row("engine", backends.ProtocolOpenAI, pe)
		ro.NumCtx, re.NumCtx = 0, 1000
		rig := newEmbedRig(t, []backends.Backend{ro, re}, 2, 1)
		a := rig.postEmbed(t, embedBody("emb", []string{"x"}))
		if code, _, _ := a.envelope(t); a.status != http.StatusServiceUnavailable || code != oai.CodeUpstreamUnavailable {
			t.Errorf("open first %v: %d %s, want 503 upstream_unavailable (the open row may take the input on a retry)", openFirst, a.status, a.body)
		}
	}
}

// Every row of the embeddings chain refuses the input: the answer is the
// refusal at the largest known window, and its param names the inputs THAT
// row refused — engine's block of one input, not the two of the row of
// unknown window the walk asked last.
func TestEmbedWalkEndRefusalNamesItsOwnBlock(t *testing.T) {
	engine, open := newEmbedEngine(t, 8), newEmbedEngine(t, 8)
	engine.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool {
		refuseContext(w, 1000)
		return true
	})
	open.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"input rejected"}}`)
		return true
	})
	re, ro := engine.row("engine", backends.ProtocolOpenAI, 20), open.row("open", backends.ProtocolOpenAI, 10)
	re.NumCtx, ro.NumCtx = 1000, 0
	rig := newEmbedRig(t, []backends.Backend{re, ro}, 2, 1)
	// engine takes one input per block, open two.
	rig.disp.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{
		re.Host: {Slots: 2, InternalReserved: 1}, ro.Host: {Slots: 3, InternalReserved: 1},
	}})
	a := rig.postEmbed(t, embedBody("emb", []string{"x", "y"}))
	code, param, _ := a.envelope(t)
	if a.status != http.StatusBadRequest || code != oai.CodeContextLengthExceeded || param != "input[0]" {
		t.Fatalf("%d %s (param %q), want 400 context_length_exceeded for input[0]: engine's refusal of its own block", a.status, a.body, param)
	}
	if c := engine.allCalls(); len(c) != 1 || len(c[0]) != 1 {
		t.Fatalf("engine calls %v, want one block of one input", c)
	}
	if c := open.allCalls(); len(c) != 1 || len(c[0]) != 2 {
		t.Fatalf("open calls %v, want one block of two inputs", c)
	}
}

// The rerank route maps the walk's end as chat does.
func TestRerankWalkEndAnswersByTheOpenRow(t *testing.T) {
	for _, openFirst := range []bool{true, false} {
		open, engine := newRerankEngine(t), newRerankEngine(t)
		open.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ rerankCall) bool {
			failWith(w, http.StatusServiceUnavailable, "9")
			return true
		})
		engine.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ rerankCall) bool {
			refuseContext(w, 1000)
			return true
		})
		po, pe := 20, 10
		if !openFirst {
			po, pe = 10, 20
		}
		ro, re := open.row("open", po), engine.row("engine", pe)
		ro.NumCtx, re.NumCtx = 0, 1000
		rig := newRerankRig(t, []backends.Backend{ro, re}, 2, 1)
		a := rig.postRerank(t, "/v1/rerank", rerankBody("rr", "q", []string{"d1", "d2"}))
		if code, _, _ := a.envelope(t); a.status != http.StatusServiceUnavailable || code != oai.CodeUpstreamUnavailable {
			t.Errorf("open first %v: %d %s, want 503 upstream_unavailable (the open row may take the documents on a retry)", openFirst, a.status, a.body)
		}
	}
}
