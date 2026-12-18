package oai_test

// The window check before the call through the real chat route (#721): a
// row that declares metadata.prompt_floor and a window the prompt cannot
// fit is never called; the answer is the context_length_exceeded of an
// upstream refusal, and the walk goes on to a row with a larger window.

import (
	"bytes"
	"encoding/json"
	"fmt"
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
	t.Run("without an alias context_length the chain's smallest window is named", func(t *testing.T) {
		u := newUpstream(t, answerSGLang)
		r := newChatRig(t, []backends.Backend{floorRow(u, "engine", 10, 1000, true)}, 4, 1)
		a := r.post(t, wordsBody("pub", 1500))
		if code, _, _ := a.envelope(t); a.status != http.StatusBadRequest || code != oai.CodeContextLengthExceeded || !bytes.Contains(a.body, []byte("1000 tokens")) {
			t.Fatalf("%d %s, want 400 context_length_exceeded naming 1000", a.status, a.body)
		}
	})
}
