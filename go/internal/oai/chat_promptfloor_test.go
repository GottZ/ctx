package oai_test

// The window check before the call through the real chat route (#721): a
// row that declares metadata.prompt_floor and a window the prompt cannot
// fit is never called; the answer is the context_length_exceeded of an
// upstream refusal, and the walk goes on to a row with a larger window.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/oai"
)

// floorRow is u's row with a window and the prompt_floor declaration.
func floorRow(u *upstream, name string, prio, numCtx int, declared bool) backends.Backend {
	row := u.row(name, backends.TrustFull, prio)
	row.NumCtx = numCtx
	if declared {
		row.Metadata = map[string]any{"prompt_floor": "word_digit_split"}
	}
	return row
}

// wordsBody is a chat request for model whose user message holds n words.
func wordsBody(model string, n int, extra ...string) string {
	content, _ := json.Marshal(strings.Repeat("word ", n))
	return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%s}]%s}`, model, content, strings.Join(extra, ""))
}

func TestChatWindowCheckBeforeTheCall(t *testing.T) {
	t.Run("over the only row's window: refused, never called", func(t *testing.T) {
		for _, stream := range []string{"", `,"stream":true`} {
			u := newUpstream(t, answerSGLang)
			r := newChatRig(t, []backends.Backend{floorRow(u, "engine", 10, 1000, true)}, 4, 1)
			a := r.post(t, wordsBody("chat", 1500, stream))
			if code, _, _ := a.envelope(t); a.status != http.StatusBadRequest || code != oai.CodeContextLengthExceeded {
				t.Fatalf("stream=%q: %d %s, want 400 context_length_exceeded", stream, a.status, a.body)
			}
			if !bytes.Contains(a.body, []byte("262144")) {
				t.Fatalf("the text does not carry the alias's context_length: %s", a.body)
			}
			if u.hits.Load() != 0 {
				t.Fatalf("stream=%q: the row was called %d times, want 0", stream, u.hits.Load())
			}
			if rows := r.rows.all(); len(rows) != 0 {
				t.Fatalf("stream=%q: %d llmlog rows for a request that reached no backend, want 0", stream, len(rows))
			}
		}
	})
	t.Run("a prompt that fits is served", func(t *testing.T) {
		u := newUpstream(t, answerSGLang)
		r := newChatRig(t, []backends.Backend{floorRow(u, "engine", 10, 1000, true)}, 4, 1)
		if a := r.post(t, wordsBody("chat", 600)); a.status != http.StatusOK || u.hits.Load() != 1 {
			t.Fatalf("%d %s, hits %d: want 200 from the row", a.status, a.body, u.hits.Load())
		}
	})
	t.Run("a row without the declaration is called as before", func(t *testing.T) {
		u := newUpstream(t, answerSGLang)
		r := newChatRig(t, []backends.Backend{floorRow(u, "engine", 10, 1000, false)}, 4, 1)
		if a := r.post(t, wordsBody("chat", 1500)); a.status != http.StatusOK || u.hits.Load() != 1 {
			t.Fatalf("%d %s, hits %d: want 200 from the row (its upstream decides)", a.status, a.body, u.hits.Load())
		}
	})
	t.Run("the walk goes on to a larger window", func(t *testing.T) {
		small, large := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
		r := newChatRig(t, []backends.Backend{floorRow(small, "small", 20, 1000, true), floorRow(large, "large", 10, 100000, true)}, 4, 1)
		if a := r.post(t, wordsBody("chat", 1500)); a.status != http.StatusOK || small.hits.Load() != 0 || large.hits.Load() != 1 {
			t.Fatalf("%d %s, hits small %d large %d: want 200 from the larger row only", a.status, a.body, small.hits.Load(), large.hits.Load())
		}
	})
	t.Run("no larger window behind it: no row is called", func(t *testing.T) {
		small, smaller := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
		r := newChatRig(t, []backends.Backend{floorRow(small, "small", 20, 1000, true), floorRow(smaller, "smaller", 10, 800, false)}, 4, 1)
		a := r.post(t, wordsBody("chat", 1500))
		if code, _, _ := a.envelope(t); a.status != http.StatusBadRequest || code != oai.CodeContextLengthExceeded {
			t.Fatalf("%d %s, want 400 context_length_exceeded", a.status, a.body)
		}
		if small.hits.Load() != 0 || smaller.hits.Load() != 0 {
			t.Fatalf("hits %d/%d, want no row called", small.hits.Load(), smaller.hits.Load())
		}
	})
	t.Run("a failed row of unknown window before it: the failure is the answer", func(t *testing.T) {
		// The row in front of the declaring one has no known window and
		// failed with a 503: the prompt may fit it on a retry, so the walk
		// ends as one that ran out of rows, not with a refusal of the prompt
		// (#726 review).
		open, engine := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
		open.setRespond(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
		r := newChatRig(t, []backends.Backend{floorRow(open, "open", 20, 0, false), floorRow(engine, "engine", 10, 1000, true)}, 4, 1)
		a := r.post(t, wordsBody("chat", 1500))
		if code, _, _ := a.envelope(t); code != oai.CodeUpstreamUnavailable {
			t.Fatalf("%d %s, want upstream_unavailable (the open row may serve the prompt on a retry), not context_length_exceeded", a.status, a.body)
		}
		if open.hits.Load() != 1 || engine.hits.Load() != 0 {
			t.Fatalf("hits open %d engine %d, want 1/0", open.hits.Load(), engine.hits.Load())
		}
	})
	t.Run("after a refusal by a smaller row: the refusal's row stands", func(t *testing.T) {
		// A wire attempt before the check: the smaller row refused the
		// prompt (it sets the floor), the check passes the declaring row
		// over, no row of the chain is left. The answer is the refusal of
		// the prompt; the request's row carries the refused attempt, and
		// its reservation ends by the wire contact (Keep), never a refund.
		narrow, engine := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
		narrow.setRespond(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 800 tokens."}}`)
		})
		r := newChatRig(t, []backends.Backend{floorRow(narrow, "narrow", 20, 800, false), floorRow(engine, "engine", 10, 1000, true)}, 4, 1)
		a := r.post(t, wordsBody("chat", 1500))
		if code, _, _ := a.envelope(t); a.status != http.StatusBadRequest || code != oai.CodeContextLengthExceeded {
			t.Fatalf("%d %s, want 400 context_length_exceeded", a.status, a.body)
		}
		if narrow.hits.Load() != 1 || engine.hits.Load() != 0 {
			t.Fatalf("hits narrow %d engine %d, want 1/0", narrow.hits.Load(), engine.hits.Load())
		}
		rows := r.rows.all()
		if len(rows) != 1 || len(rows[0].Attempts) != 1 || rows[0].Attempts[0].Backend != "narrow" ||
			rows[0].Err == nil || rows[0].Err.Code != oai.CodeContextLengthExceeded {
			t.Fatalf("llmlog rows %+v, want one row with the refused attempt on narrow and context_length_exceeded", rows)
		}
		if ab, kp := r.limiter.aborts.Load(), r.limiter.keeps.Load(); ab != 0 || kp != 1 {
			t.Fatalf("reservation aborts %d keeps %d, want 0/1: a request with wire contact is never refunded", ab, kp)
		}
	})
	t.Run("without an alias context_length the chain's smallest window is named", func(t *testing.T) {
		u := newUpstream(t, answerSGLang)
		r := newChatRig(t, []backends.Backend{floorRow(u, "engine", 10, 1000, true)}, 4, 1)
		a := r.post(t, wordsBody("pub", 1500))
		if code, _, _ := a.envelope(t); a.status != http.StatusBadRequest || code != oai.CodeContextLengthExceeded || !bytes.Contains(a.body, []byte("1000 tokens")) {
			t.Fatalf("%d %s, want 400 context_length_exceeded naming 1000", a.status, a.body)
		}
	})
}
