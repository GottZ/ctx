package embed_test

// Review finding H1a: an embed call holds the answer's length against the
// model's register row. A server that answers every model name with its one
// loaded model returns that model's length — 4096 for qwen3-embedding-8b
// under the name of a 1024-component model — and the answer used to be cut
// to 1024 and stored under the wrong label. A model without a row is not
// checked.
//
// Review finding H1 (round 3): a Matryoshka row admits native_dims only, like
// every other row. It used to admit every length from stored_dims to
// native_dims ("a server may cut on its side"), and harrier-oss-v1-0.6b's
// 1024 components passed the row of qwen3-embedding-8b (4096 native, 1024
// stored, Matryoshka) — the way back of a cutover, a fallback row or a pin on
// an endpoint that only loads harrier would store harrier vectors as qwen's.
// No internal embed call asks for fewer dimensions (the bodies carry no
// dimensions field), so a model that answers it with fewer is another model.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
)

func lengthServer(t *testing.T, n int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		vec := make([]float64, n)
		for i := range vec {
			vec[i] = float64((i % 2) * 2)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestEmbedRefusesALengthTheRegisterRulesOut(t *testing.T) {
	reg := backends.EmbedProfiles{
		"harrier-like": {NativeDims: 1024, StoredDims: 1024},
		"qwen-like":    {NativeDims: 4096, StoredDims: 1024, Matryoshka: true},
	}
	for _, c := range []struct {
		model  string
		answer int
		refuse bool
	}{
		{"harrier-like", 4096, true},   // the 8B answering under the new name
		{"harrier-like", 1024, false},  // the model itself
		{"qwen-like", 4096, false},     // native length
		{"qwen-like", 1024, true},      // harrier's length under the qwen name (H1)
		{"qwen-like", 2048, true},      // nothing between stored and native either
		{"qwen-like", 8192, true},      // longer than the model can answer
		{"unregistered", 4096, false},  // no row: no check (fresh installs, aliases)
		{"unregistered", 1024, false},
	} {
		b := backends.Backend{Host: lengthServer(t, c.answer), Protocol: backends.ProtocolOllama, Model: c.model, EmbedProfiles: reg}
		vec, _, err := embed.Embed(context.Background(), b, "text", embed.PrefixDocument)
		if c.refuse {
			if !errors.Is(err, embed.ErrRegisterDimensions) || vec != nil {
				t.Errorf("%s answering %d: err = %v, want ErrRegisterDimensions and no vector", c.model, c.answer, err)
			}
			continue
		}
		if err != nil || len(vec) != embed.TargetDims {
			t.Errorf("%s answering %d: (%d, %v), want a %d-component vector", c.model, c.answer, len(vec), err, embed.TargetDims)
		}
	}
}

// TestEmbedRawIsNotHeldAgainstTheRegister: the gateway's raw path takes the
// client's texts to the row's model and answers what the endpoint answers at
// its native length; a client's dimensions cut happens in the route after the
// answer (oai, never on the wire), and the alias policy holds the length. The
// register's length check belongs to ctx's own embeds only, so a 1024
// answer under a row whose register says 4096 is not refused here.
func TestEmbedRawIsNotHeldAgainstTheRegister(t *testing.T) {
	reg := backends.EmbedProfiles{"qwen-like": {NativeDims: 4096, StoredDims: 1024, Matryoshka: true}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		vec := make([]float32, 1024)
		for i := range vec {
			vec[i] = float32((i%2)*2) + 0.5
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{vec}})
	}))
	t.Cleanup(srv.Close)
	b := backends.Backend{Host: srv.URL, Protocol: backends.ProtocolOllama, Model: "qwen-like", EmbedProfiles: reg}
	vecs, _, err := embed.EmbedRaw(context.Background(), b, "qwen-like", []string{"text"}, 0, 0)
	if err != nil || len(vecs) != 1 || len(vecs[0]) != 1024 {
		t.Fatalf("EmbedRaw = (%d vectors, %v), want one of 1024 components", len(vecs), err)
	}
}
