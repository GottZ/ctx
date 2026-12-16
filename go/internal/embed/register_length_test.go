package embed_test

// Review finding H1a: an embed call holds the answer's length against the
// model's register row. A server that answers every model name with its one
// loaded model returns that model's length — 4096 for qwen3-embedding-8b
// under the name of a 1024-component model — and the answer used to be cut
// to 1024 and stored under the wrong label. A Matryoshka row admits every
// length from stored_dims to native_dims (a server may cut on its side); a
// model without a row is not checked.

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
		{"qwen-like", 1024, false},     // a server-side Matryoshka cut
		{"qwen-like", 2048, false},     // any length in between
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
