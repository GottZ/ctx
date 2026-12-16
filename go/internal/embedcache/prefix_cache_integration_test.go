//go:build integration

// Migration 200 — the cache under per-model prefixes, through the real table:
//
//   - a failover answer is written under the key of the model that answered
//     and that model's prefix, which is also the prefix its wire input carried;
//   - a register change of a model's prefix is a cache miss: the next call
//     goes to the wire under the new prefix instead of answering with the
//     vector the old prefix made.
//
//	go test -tags=integration ./internal/embedcache/ -run TestEmbedCachePrefix -count=1 -v
package embedcache_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedCachePrefix(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	type wireCall struct{ Model, Input string }
	var mu sync.Mutex
	var calls []wireCall
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		calls = append(calls, wireCall{req.Model, req.Input})
		mu.Unlock()
		raw := make([]float64, embed.TargetDims)
		for i := range raw {
			raw[i] = float64((i % 2) * 2)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{raw}})
	}))
	t.Cleanup(up.Close)
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)
	taken := func() []wireCall {
		mu.Lock()
		defer mu.Unlock()
		out := calls
		calls = nil
		return out
	}

	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	dispatch.SetPrincipalHook(func(context.Context) dispatch.Principal {
		return dispatch.Principal{ApiKeyID: "k1", TenantID: "t1", HomeScope: "s"}
	})
	t.Cleanup(func() { dispatch.SetPrincipalHook(nil) })
	adm := embedcache.Admission{Admitter: d, Class: dispatch.ClassInteractive}

	strp := func(s string) *string { return &s }
	row := func(name, host, model string, reg backends.EmbedProfiles, prio int) backends.Backend {
		return backends.Backend{
			ID: name, Name: name, Host: host, Scope: backends.GlobalScope, Priority: prio,
			ModelMap:      map[string]backends.ModelSpec{"default": {Model: model}},
			EmbedProfiles: reg,
		}
	}
	cachedUnder := func(key []byte, model string) bool {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM context_embed_cache WHERE text_hash = $1 AND model = $2`, key, model).Scan(&n); err != nil {
			t.Fatalf("count cache rows: %v", err)
		}
		return n == 1
	}

	t.Run("failover_writes_under_the_answering_models_prefix", func(t *testing.T) {
		reg := backends.EmbedProfiles{"m-head": {QueryPrefix: strp("HEAD> ")}, "m-fall": {QueryPrefix: strp("FALL> ")}}
		chain := []backends.Backend{row("head", down.URL, "m-head", reg, 20), row("fall", up.URL, "m-fall", reg, 10)}
		const text = "failover question"
		_, served, _, wired, err := embedcache.EmbedChain(ctx, pool, chain, backends.RoleEmbed, text, embed.PrefixQuery, nil, adm)
		if err != nil || !wired || served == nil || served.Name != "fall" {
			t.Fatalf("EmbedChain: served=%v wired=%v err=%v, want the fallback row on the wire", served, wired, err)
		}
		if got := taken(); len(got) != 1 || got[0] != (wireCall{"m-fall", "FALL> " + text}) {
			t.Errorf("wire calls = %q, want one call of m-fall under its own prefix", got)
		}
		if !cachedUnder(embedcache.HashKey(embed.PrefixQuery, "FALL> ", text), "m-fall") {
			t.Error("the answer is not cached under (m-fall, key of FALL>)")
		}
		if cachedUnder(embedcache.HashKey(embed.PrefixQuery, "HEAD> ", text), "m-fall") ||
			cachedUnder(embedcache.HashKey(embed.PrefixQuery, embed.PrefixQuery.Builtin(), text), "m-fall") {
			t.Error("the answer is cached under a prefix it was not made with")
		}
	})

	t.Run("a_changed_prefix_is_a_miss", func(t *testing.T) {
		const text = "same text, same model name"
		before := []backends.Backend{row("e", up.URL, "m-same", backends.EmbedProfiles{"m-same": {}}, 10)}
		if _, _, _, wired, err := embedcache.EmbedChain(ctx, pool, before, backends.RoleEmbed, text, embed.PrefixQuery, nil, adm); err != nil || !wired {
			t.Fatalf("first call: wired=%v err=%v", wired, err)
		}
		_ = taken()
		// The same text again under the unchanged register: a hit, no wire.
		if _, _, _, wired, err := embedcache.EmbedChain(ctx, pool, before, backends.RoleEmbed, text, embed.PrefixQuery, nil, adm); err != nil || wired {
			t.Fatalf("repeat call: wired=%v err=%v, want a cache hit", wired, err)
		}
		// The register now names another query prefix for the model.
		after := []backends.Backend{row("e", up.URL, "m-same", backends.EmbedProfiles{"m-same": {QueryPrefix: strp("NEW> ")}}, 10)}
		_, _, _, wired, err := embedcache.EmbedChain(ctx, pool, after, backends.RoleEmbed, text, embed.PrefixQuery, nil, adm)
		if err != nil {
			t.Fatalf("call after the register change: %v", err)
		}
		if !wired {
			t.Fatal("the call after the register change was answered from the cache — the vector of the old prefix")
		}
		if got := taken(); len(got) != 1 || got[0].Input != "NEW> "+text {
			t.Errorf("wire calls = %q, want one under the new prefix", got)
		}
	})
}
