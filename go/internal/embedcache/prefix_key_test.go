package embedcache

// The cache key names the prefix the cached vector was made with (migration
// 200): a key under the built-in prefix is the key of before, byte for byte,
// so the cache of a model without a register prefix stays valid; any other
// prefix text gives other keys, so a changed prefix never answers with the
// vector of the old one. The probe keys on the chain head's model and its
// prefix.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/jackc/pgx/v5/pgxpool"
)

// legacyKey is HashKey as it was before migration 200, written out.
func legacyKey(side embed.Prefix, text string) []byte {
	h := sha256.New()
	h.Write([]byte{byte(side)})
	h.Write([]byte{0})
	h.Write([]byte(text))
	return h.Sum(nil)
}

func TestHashKeyUnderTheBuiltinPrefixIsTheKeyOfBefore(t *testing.T) {
	for _, side := range []embed.Prefix{embed.PrefixQuery, embed.PrefixDocument} {
		for _, text := range []string{"", "hello", "Grüße\nzwei Zeilen"} {
			if got, want := HashKey(side, side.Builtin(), text), legacyKey(side, text); string(got) != string(want) {
				t.Errorf("HashKey(%d, Builtin, %q) = %x, want the key of before %x", side, text, got, want)
			}
		}
	}
}

func TestHashKeySeparatesPrefixTexts(t *testing.T) {
	q := embed.PrefixQuery
	keys := map[string][]byte{
		"builtin":        HashKey(q, q.Builtin(), "x"),
		"empty":          HashKey(q, "", "x"),
		"card":           HashKey(q, "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: ", "x"),
		"other":          HashKey(q, "A", "Bx"),
		"other-shifted":  HashKey(q, "AB", "x"),
		"document-empty": HashKey(embed.PrefixDocument, "", "x"),
	}
	seen := map[string]string{}
	for name, k := range keys {
		if prev, dup := seen[string(k)]; dup {
			t.Errorf("keys %q and %q collide", prev, name)
		}
		seen[string(k)] = name
	}
	// The side still separates two texts under the same prefix text.
	if string(HashKey(embed.PrefixQuery, "P", "x")) == string(HashKey(embed.PrefixDocument, "P", "x")) {
		t.Error("query and document key collide under the same prefix text")
	}
}

// TestEmbedChainProbesUnderTheHeadModelsPrefix: the probe asks for the chain
// head's model under the key of that model's prefix — after a register change
// of the prefix the old key is not asked for.
func TestEmbedChainProbesUnderTheHeadModelsPrefix(t *testing.T) {
	var mu sync.Mutex
	var probed [][]byte
	restore := SetCacheProbeForTest(func(_ context.Context, _ *pgxpool.Pool, key []byte, model string) ([]float32, bool) {
		mu.Lock()
		probed = append(probed, append([]byte(nil), key...))
		mu.Unlock()
		return nil, false
	})
	t.Cleanup(restore)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{fakeRawVector()}})
	}))
	t.Cleanup(srv.Close)
	adm := interactiveAdmission(t, newRecordingAdmitter(t), "k1", "s")

	const card = "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: "
	chain := []backends.Backend{{
		ID: "e", Name: "e", Host: srv.URL, Scope: backends.GlobalScope,
		ModelMap:      map[string]backends.ModelSpec{"default": {Model: "m-card"}},
		EmbedProfiles: backends.EmbedProfiles{"m-card": {QueryPrefix: strp(card)}},
	}}
	if _, _, _, _, err := EmbedChain(context.Background(), nil, chain, backends.RoleEmbed, "what is ctx", embed.PrefixQuery, nil, adm); err != nil {
		t.Fatalf("EmbedChain: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(probed) != 1 {
		t.Fatalf("probes = %d, want 1", len(probed))
	}
	if want := HashKey(embed.PrefixQuery, card, "what is ctx"); string(probed[0]) != string(want) {
		t.Errorf("probe key = %x, want the key under the model's register prefix %x", probed[0], want)
	}
	if string(probed[0]) == string(legacyKey(embed.PrefixQuery, "what is ctx")) {
		t.Error("probe asked for the built-in prefix's key — a vector made under another prefix would answer")
	}
}

func strp(s string) *string { return &s }
