package embed_test

// The batched embed arms (embed-parallel, part B): EmbedBatch sends several
// texts in one wire call. The answer is re-aligned by data[].index (OpenAI
// wire) or read in input order (ollama wire), its count and every vector's
// length are checked, and one text alone goes out exactly as Embed sends it.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
)

// batchVec is a 1024-component answer that passes the quality gate and
// carries seed in its first component, so a vector in the wrong place shows.
func batchVec(n, seed int) []float64 {
	v := make([]float64, n)
	for i := range v {
		v[i] = float64((i % 2) * 2)
	}
	v[0] = float64(seed + 1)
	return v
}

// batchServer answers /v1/embeddings and /api/embed. answer builds the body
// from the decoded inputs; bodies records the raw request bodies.
type batchServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []string
}

func newBatchServer(t *testing.T, answer func(path string, inputs []string) (int, any)) *batchServer {
	t.Helper()
	bs := &batchServer{}
	bs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bs.mu.Lock()
		bs.bodies = append(bs.bodies, string(raw))
		bs.mu.Unlock()
		var req struct {
			Input json.RawMessage `json:"input"`
		}
		_ = json.Unmarshal(raw, &req)
		var inputs []string
		if err := json.Unmarshal(req.Input, &inputs); err != nil {
			var one string
			_ = json.Unmarshal(req.Input, &one)
			inputs = []string{one}
		}
		code, body := answer(r.URL.Path, inputs)
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(bs.srv.Close)
	return bs
}

func (bs *batchServer) recorded() []string {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	return append([]string(nil), bs.bodies...)
}

// seedOf reads the text number from "…text-N".
func seedOf(in string) int {
	i := strings.LastIndex(in, "text-")
	if i < 0 {
		return 0
	}
	n := 0
	for _, c := range in[i+5:] {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func batchRow(url string, p backends.Protocol) backends.Backend {
	return backends.Backend{ID: "b", Name: "b", Host: url, Protocol: p, Model: "m"}
}

// TestEmbedBatchOneTextIsEmbed: a batch of one text goes out byte for byte
// as Embed sends it (the bare string body) and returns Embed's vector.
func TestEmbedBatchOneTextIsEmbed(t *testing.T) {
	for _, p := range []backends.Protocol{backends.ProtocolOpenAI, backends.ProtocolOllama} {
		bs := newBatchServer(t, func(path string, inputs []string) (int, any) {
			if path == "/api/embed" {
				return 200, map[string]any{"embeddings": [][]float64{batchVec(1024, seedOf(inputs[0]))}, "prompt_eval_count": 5}
			}
			return 200, map[string]any{"data": []map[string]any{{"index": 0, "embedding": batchVec(1024, seedOf(inputs[0]))}}, "usage": map[string]int{"prompt_tokens": 5}}
		})
		b := batchRow(bs.srv.URL, p)
		want, wantTok, err := embed.Embed(context.Background(), b, "text-7", embed.PrefixDocument)
		if err != nil {
			t.Fatalf("%s: Embed: %v", p, err)
		}
		got, gotTok, err := embed.EmbedBatch(context.Background(), b, []string{"text-7"}, embed.PrefixDocument)
		if err != nil {
			t.Fatalf("%s: EmbedBatch: %v", p, err)
		}
		bodies := bs.recorded()
		if len(bodies) != 2 || bodies[0] != bodies[1] {
			t.Fatalf("%s: bodies %q, want the batch of one byte-identical to Embed's", p, bodies)
		}
		if len(got) != 1 || gotTok != wantTok || !sameVec(got[0], want) {
			t.Fatalf("%s: batch of one = %d vectors, %d tokens, want Embed's vector and %d tokens", p, len(got), gotTok, wantTok)
		}
	}
}

// TestEmbedBatchAlignsByIndex: an OpenAI-wire answer in another order than
// the inputs is re-aligned by index; every input carries the document
// prefix; the tokens are the answer's usage.
func TestEmbedBatchAlignsByIndex(t *testing.T) {
	bs := newBatchServer(t, func(_ string, inputs []string) (int, any) {
		data := make([]map[string]any, len(inputs))
		for i := range inputs {
			j := len(inputs) - 1 - i // reversed
			data[i] = map[string]any{"index": j, "embedding": batchVec(1024, seedOf(inputs[j]))}
		}
		return 200, map[string]any{"data": data, "usage": map[string]int{"prompt_tokens": 30}}
	})
	texts := []string{"text-1", "text-2", "text-3"}
	vecs, tok, err := embed.EmbedBatch(context.Background(), batchRow(bs.srv.URL, backends.ProtocolOpenAI), texts, embed.PrefixDocument)
	if err != nil {
		t.Fatalf("EmbedBatch: %v", err)
	}
	if tok != 30 || len(vecs) != 3 {
		t.Fatalf("got %d vectors, %d tokens, want 3 and 30", len(vecs), tok)
	}
	for i, text := range texts {
		one, _, err := embed.Embed(context.Background(), batchRow(singleServer(t, seedOf(text)), backends.ProtocolOpenAI), text, embed.PrefixDocument)
		if err != nil {
			t.Fatal(err)
		}
		if !sameVec(vecs[i], one) {
			t.Errorf("vector %d is not the one of %q — the answer was read in order, not by index", i, text)
		}
	}
	var req struct {
		Input []string `json:"input"`
	}
	if err := json.Unmarshal([]byte(bs.recorded()[0]), &req); err != nil || len(req.Input) != 3 {
		t.Fatalf("body %q: want a list of 3 inputs (%v)", bs.recorded()[0], err)
	}
	for i, in := range req.Input {
		if in != embed.PrefixDocument.Builtin()+texts[i] {
			t.Errorf("input %d = %q, want the document prefix before %q", i, in, texts[i])
		}
	}
}

// TestEmbedBatchOllamaListRefusesCut: the ollama wire carries the list and
// truncate:false (an overlong text is refused, never cut), and the answer is
// read in input order.
func TestEmbedBatchOllamaListRefusesCut(t *testing.T) {
	bs := newBatchServer(t, func(_ string, inputs []string) (int, any) {
		embs := make([][]float64, len(inputs))
		for i, in := range inputs {
			embs[i] = batchVec(1024, seedOf(in))
		}
		return 200, map[string]any{"embeddings": embs, "prompt_eval_count": 12}
	})
	vecs, tok, err := embed.EmbedBatch(context.Background(), batchRow(bs.srv.URL, backends.ProtocolOllama), []string{"text-4", "text-5"}, embed.PrefixDocument)
	if err != nil || len(vecs) != 2 || tok != 12 {
		t.Fatalf("EmbedBatch = %d vectors, %d tokens, %v; want 2, 12, nil", len(vecs), tok, err)
	}
	var req struct {
		Input    []string `json:"input"`
		Truncate *bool    `json:"truncate"`
	}
	if err := json.Unmarshal([]byte(bs.recorded()[0]), &req); err != nil || len(req.Input) != 2 || req.Truncate == nil || *req.Truncate {
		t.Fatalf("body %q: want a list of 2 inputs with truncate false", bs.recorded()[0])
	}
}

// TestEmbedBatchRefusesAWrongAnswer: a count other than the inputs', a
// repeated or missing index, or one vector of a length the register rules
// out fails the whole call — nothing of it is used.
func TestEmbedBatchRefusesAWrongAnswer(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer func(inputs []string) any
		is     error
	}{
		{"one vector short", func(inputs []string) any {
			return map[string]any{"data": []map[string]any{{"index": 0, "embedding": batchVec(1024, 0)}}}
		}, nil},
		{"repeated index", func(inputs []string) any {
			return map[string]any{"data": []map[string]any{{"index": 0, "embedding": batchVec(1024, 0)}, {"index": 0, "embedding": batchVec(1024, 1)}}}
		}, nil},
		{"one vector of another model's length", func(inputs []string) any {
			return map[string]any{"data": []map[string]any{{"index": 0, "embedding": batchVec(1024, 0)}, {"index": 1, "embedding": batchVec(4096, 1)}}}
		}, embed.ErrRegisterDimensions},
	} {
		t.Run(c.name, func(t *testing.T) {
			bs := newBatchServer(t, func(_ string, inputs []string) (int, any) { return 200, c.answer(inputs) })
			b := batchRow(bs.srv.URL, backends.ProtocolOpenAI)
			b.EmbedProfiles = backends.EmbedProfiles{"m": {NativeDims: 1024, StoredDims: 1024}}
			vecs, _, err := embed.EmbedBatch(context.Background(), b, []string{"text-0", "text-1"}, embed.PrefixDocument)
			if err == nil || vecs != nil {
				t.Fatalf("EmbedBatch = %d vectors, %v; want a refusal", len(vecs), err)
			}
			if c.is != nil && !errors.Is(err, c.is) {
				t.Fatalf("error %v, want %v", err, c.is)
			}
		})
	}
}

// TestEmbedBatchFailedListFailsAll: a list the server refuses (HTTP 400 for
// one overlong text, 500 for a crash) fails the call as one error carrying
// the status — the caller splits, EmbedBatch never guesses which text it was.
func TestEmbedBatchFailedListFailsAll(t *testing.T) {
	bs := newBatchServer(t, func(_ string, inputs []string) (int, any) {
		return 400, map[string]any{"error": map[string]any{"code": 400, "type": "exceed_context_size_error", "message": "request (24577 tokens) exceeds the available context size (24576 tokens)"}}
	})
	vecs, _, err := embed.EmbedBatch(context.Background(), batchRow(bs.srv.URL, backends.ProtocolOpenAI), []string{"text-0", "text-1"}, embed.PrefixDocument)
	if err == nil || vecs != nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("EmbedBatch = %d vectors, %v; want the 400 as the call's error", len(vecs), err)
	}
	if backends.Classify(err, "") != backends.ClassBadRequest {
		t.Fatalf("class %v, want bad_request", backends.Classify(err, ""))
	}
}

func singleServer(t *testing.T, seed int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"index": 0, "embedding": batchVec(1024, seed)}}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func sameVec(a, b []float32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
