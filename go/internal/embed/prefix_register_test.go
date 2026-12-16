package embed_test

// The instruction prefixes are the model's (migration 200): a register row in
// context_embed_models names them, the pool snapshot carries the register on
// every row (Backend.EmbedProfiles), and Embed puts the prefix of the model it
// calls in front of the text. NULL keeps ctx's built-in prefix, "" sends the
// text as it is, a model without a row keeps the built-in pair — for such a
// model the body stays the one of before (embed_bitident_test.go pins it).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
)

func strp(s string) *string { return &s }

// registerFixture is a register as Pool.Reload builds it: a row with both
// columns NULL, one that turns the document prefix off, one with a query
// prefix of its own (the harrier card's) and a NULL document side.
func registerFixture() backends.EmbedProfiles {
	return backends.EmbedProfiles{
		"null-row":   {},
		"no-doc":     {DocumentPrefix: strp("")},
		"card-query": {QueryPrefix: strp("Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: ")},
	}
}

func TestPrefixForReadsTheRegisterRowOfTheModel(t *testing.T) {
	b := &backends.Backend{EmbedProfiles: registerFixture()}
	q, d := embed.PrefixQuery, embed.PrefixDocument
	cases := []struct {
		name  string
		b     *backends.Backend
		model string
		side  embed.Prefix
		want  string
	}{
		{"NULL query column keeps the built-in prefix", b, "null-row", q, q.Builtin()},
		{"NULL document column keeps the built-in prefix", b, "null-row", d, d.Builtin()},
		{"an empty document column sends no prefix", b, "no-doc", d, ""},
		{"the other side of that row stays built-in", b, "no-doc", q, q.Builtin()},
		{"a query column is sent byte for byte", b, "card-query", q, "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: "},
		{"its NULL document column stays built-in", b, "card-query", d, d.Builtin()},
		{"a model without a row keeps the built-in pair", b, "unregistered", q, q.Builtin()},
		{"a row outside a reload has no register", &backends.Backend{}, "card-query", q, q.Builtin()},
	}
	for _, c := range cases {
		if got := embed.PrefixFor(c.b, c.model, c.side); got != c.want {
			t.Errorf("%s: PrefixFor(%q) = %q, want %q", c.name, c.model, got, c.want)
		}
	}
}

// TestEmbedSendsThePrefixOfTheModelItCalls runs Embed against both wires: the
// input on the wire is the prefix of b.Model's register row plus the text.
func TestEmbedSendsThePrefixOfTheModelItCalls(t *testing.T) {
	var mu sync.Mutex
	var inputs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Input string `json:"input"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		inputs = append(inputs, req.Input)
		mu.Unlock()
		vec := make([]float64, embed.TargetDims)
		for i := range vec {
			vec[i] = float64((i % 2) * 2)
		}
		if r.URL.Path == "/v1/embeddings" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"index": 0, "embedding": vec}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
	}))
	t.Cleanup(srv.Close)

	for _, proto := range []backends.Protocol{backends.ProtocolOllama, backends.ProtocolOpenAI} {
		for _, c := range []struct {
			model string
			side  embed.Prefix
			want  string
		}{
			{"card-query", embed.PrefixQuery, "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: hello"},
			{"no-doc", embed.PrefixDocument, "hello"},
			{"null-row", embed.PrefixDocument, embed.PrefixDocument.Builtin() + "hello"},
			{"unregistered", embed.PrefixQuery, embed.PrefixQuery.Builtin() + "hello"},
		} {
			mu.Lock()
			inputs = nil
			mu.Unlock()
			b := backends.Backend{Host: srv.URL, Protocol: proto, Model: c.model, EmbedProfiles: registerFixture()}
			if _, _, err := embed.Embed(context.Background(), b, "hello", c.side); err != nil {
				t.Fatalf("%s %s: Embed: %v", proto, c.model, err)
			}
			mu.Lock()
			got := append([]string(nil), inputs...)
			mu.Unlock()
			if len(got) != 1 || got[0] != c.want {
				t.Errorf("%s %s: wire input = %q, want [%q]", proto, c.model, got, c.want)
			}
		}
	}
}
