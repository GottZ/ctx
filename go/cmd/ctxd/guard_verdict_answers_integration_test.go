//go:build integration

// The guard verdict a block carries in its metadata — guard_matched_id,
// guard_similarity, guard_is_cross_scope — names, or describes, the block the
// duplicate guard matched it with. The guard matches across the scopes of one
// tenant, so that block can lie in a scope the caller does not read. Every
// answer that returns a block's metadata, a read or a write, drops the three
// keys when the matched block lies outside the request's read scopes (under a
// narrowing the named ones): the read paths in SQL (guardRedactedMetadataSQL),
// the write answers of /api/store and /api/store/batch through
// store.RedactGuardVerdicts. A caller that reads the matched block's scope
// gets the verdict whole, as before.
//
// The verdict comes from a real guard run (guard.RunGuardBatch) over vectors
// the query backfill wrote: an embed stub gives the twin block a vector at
// cosine 0.95 from every other text, between the review threshold (0.92) and
// the archive threshold (0.98), so both blocks are flagged needs_review and
// neither is archived.
//
//	go test -tags=integration -p 1 -count=1 -run '^TestGuardVerdict' ./cmd/ctxd/
package main

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
)

// gwTwinWord marks the text of the twin block; the stub embeds it apart.
const gwTwinWord = "gwtwinbeta"

// gwVerdictKeys are the guard verdict keys an answer keeps or drops together.
var gwVerdictKeys = []string{"guard_matched_id", "guard_similarity", "guard_is_cross_scope"}

// gwEmbedHost serves /api/embed: the twin's text gets (0.95, √(1-0.95²), 0…),
// every other text (1, 0, 0…) — cosine 0.95.
func gwEmbedHost(t *testing.T) string {
	t.Helper()
	base := make([]float64, 1024)
	base[0] = 1
	twin := make([]float64, 1024)
	twin[0], twin[1] = 0.95, math.Sqrt(1-0.95*0.95)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/embed" {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			Input any `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var inputs []string
		switch in := req.Input.(type) {
		case string:
			inputs = []string{in}
		case []any:
			for _, e := range in {
				s, _ := e.(string)
				inputs = append(inputs, s)
			}
		}
		out := make([][]float64, len(inputs))
		for i, s := range inputs {
			out[i] = base
			if strings.Contains(s, gwTwinWord) {
				out[i] = twin
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// gwWorld: default tenant with scope default:k; block A in work, its twin B in
// default:k, both flagged by a guard run; key w reads work and default:k, key
// wo reads work only.
type gwWorld struct {
	*c1World
	a, b string
}

func gwSetup(t *testing.T) *gwWorld {
	t.Helper()
	pool, router := c1Router(t, backends.Backend{ID: "gw-embed", Name: "gw-embed", Scope: "_global", Host: gwEmbedHost(t),
		Protocol: backends.ProtocolOllama, Model: "gw-embed-model", Trust: backends.TrustFull, Enabled: true,
		Priority: 9, Roles: []string{backends.RoleEmbed}})
	w := &gwWorld{c1World: &c1World{pool: pool, router: router, keys: map[string]string{}, blocks: map[string]string{}}}
	w.manage(t, c1AdminKey, nil, map[string]any{"action": "scope-create", "data": map[string]any{"name": "k"}}).must(t, "scope-create k")
	w.keys["w"] = w.mintKey(t, map[string]any{"label": "gw-w", "home_scope": "work", "allowed_scopes": []string{"default:k"}})
	w.keys["wo"] = w.mintKey(t, map[string]any{"label": "gw-wo", "home_scope": "work", "allowed_scopes": []string{}})
	w.keys["kw"] = w.mintKey(t, map[string]any{"label": "gw-kw", "home_scope": "default:k"})

	w.b = w.storeBlock(t, w.keys["kw"], "", "gw twin "+gwTwinWord)
	w.a = w.storeBlock(t, w.keys["w"], "", "gw target")

	// The query backfill embeds the pending blocks of key w's read scopes.
	w.do(t, http.MethodPost, "/api/query", w.keys["w"], nil, map[string]any{"query": "gw fixture", "synthesize": false}).must(t, "query backfill")
	var embedded int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM context_blocks WHERE id = ANY($1::uuid[]) AND embedding IS NOT NULL`,
		[]string{w.a, w.b}).Scan(&embedded); err != nil || embedded != 2 {
		t.Fatalf("fixture: %d of the 2 blocks embedded (err %v)", embedded, err)
	}
	if _, err := guard.RunGuardBatch(context.Background(), pool, blocktype.NewRegistry().Snapshot(), 100,
		guard.Search{EfSearch: 800, ExactMaxCandidates: 400}); err != nil {
		t.Fatalf("fixture: guard run: %v", err)
	}
	var matched, status string
	var cross bool
	if err := pool.QueryRow(context.Background(), `SELECT coalesce(metadata->>'guard_matched_id',''), coalesce(guard_status,''),
		coalesce((metadata->>'guard_is_cross_scope')::bool, false) FROM context_blocks WHERE id = $1::uuid AND NOT is_archived`, w.a).
		Scan(&matched, &status, &cross); err != nil {
		t.Fatalf("fixture: read block A: %v", err)
	}
	if matched != w.b || status != "needs_review" || !cross {
		t.Fatalf("fixture: the guard run left block A with matched %q status %q cross %v, want %s needs_review true", matched, status, cross, w.b)
	}
	return w
}

// gwVerdict reports which verdict keys a block answer carries.
func gwVerdict(t *testing.T, blk any) map[string]bool {
	t.Helper()
	b, _ := blk.(map[string]any)
	md, _ := b["metadata"].(map[string]any)
	got := map[string]bool{}
	for _, k := range gwVerdictKeys {
		_, got[k] = md[k]
	}
	return got
}

// gwWant fails unless the answer carries all verdict keys (whole) or none.
func gwWant(t *testing.T, what string, blk any, whole bool) {
	t.Helper()
	for k, has := range gwVerdict(t, blk) {
		if has != whole {
			t.Errorf("%s: metadata.%s present %v, want %v", what, k, has, whole)
		}
	}
}

// TestGuardVerdictOfTheStoreAnswerFollowsTheReadScopes: /api/store overwriting
// block A answers A with its verdict only when the request reads B's scope.
func TestGuardVerdictOfTheStoreAnswerFollowsTheReadScopes(t *testing.T) {
	w := gwSetup(t)
	write := func(key string, h http.Header, content string) any {
		t.Helper()
		r := w.do(t, http.MethodPost, "/api/store", key, h,
			map[string]any{"category": "learnings", "title": "gw target", "content": content + " " + c1Probe})
		if r.status != http.StatusOK {
			t.Fatalf("store %s: HTTP %d %s", content, r.status, r.raw)
		}
		blk, _ := r.body["block"].(map[string]any)
		if id, _ := blk["id"].(string); id != w.a {
			t.Fatalf("store %s overwrote %v, want block A %s", content, blk["id"], w.a)
		}
		return blk
	}
	gwWant(t, "key w unnarrowed (reads default:k)", write(w.keys["w"], nil, "one"), true)
	gwWant(t, "key w narrowed to work,default:k", write(w.keys["w"], c1Narrow("work,default:k", "work"), "two"), true)
	gwWant(t, "key wo (reads work only)", write(w.keys["wo"], nil, "three"), false)
	gwWant(t, "key w narrowed to work", write(w.keys["w"], c1Narrow("work", "work"), "four"), false)
}

// TestGuardVerdictOfTheBatchAnswerFollowsTheReadScopes: the same for a store
// item of /api/store/batch (not a narrowed route).
func TestGuardVerdictOfTheBatchAnswerFollowsTheReadScopes(t *testing.T) {
	w := gwSetup(t)
	write := func(key, content string) any {
		t.Helper()
		r := w.do(t, http.MethodPost, "/api/store/batch", key, nil, map[string]any{"items": []any{
			map[string]any{"category": "learnings", "title": "gw target", "content": content + " " + c1Probe}}})
		if r.status != http.StatusOK {
			t.Fatalf("batch %s: HTTP %d %s", content, r.status, r.raw)
		}
		items, _ := r.body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("batch %s: %d items", content, len(items))
		}
		it, _ := items[0].(map[string]any)
		return it["block"]
	}
	gwWant(t, "batch, key w (reads default:k)", write(w.keys["w"], "one"), true)
	gwWant(t, "batch, key wo (reads work only)", write(w.keys["wo"], "two"), false)
}

// TestGuardVerdictOfTheReadAndUpdateAnswersDropsAllThreeKeys: the read paths
// and the update answer drop the whole verdict, not only the id, when the
// matched block lies outside the request's view.
func TestGuardVerdictOfTheReadAndUpdateAnswersDropsAllThreeKeys(t *testing.T) {
	w := gwSetup(t)
	get := func(key string, h http.Header) any {
		t.Helper()
		r := w.manage(t, key, h, map[string]any{"action": "get", "id": w.a}).must(t, "get")
		return r.body["block"]
	}
	gwWant(t, "get, key w", get(w.keys["w"], nil), true)
	gwWant(t, "get, key wo", get(w.keys["wo"], nil), false)
	gwWant(t, "get, key w narrowed to work", get(w.keys["w"], c1Narrow("work")), false)

	s := w.do(t, http.MethodPost, "/api/search", w.keys["wo"], nil, map[string]any{"query": "gw target", "compact": false}).must(t, "search")
	for _, e := range s.body["results"].([]any) {
		if m, _ := e.(map[string]any); m["id"] == w.a {
			gwWant(t, "search (full), key wo", m, false)
		}
	}

	upd := func(key, content string) any {
		t.Helper()
		r := w.manage(t, key, nil, map[string]any{"action": "update", "id": w.a, "data": map[string]any{"content": content}}).must(t, "update")
		return r.body["block"]
	}
	gwWant(t, "update, key wo", upd(w.keys["wo"], "upd one"), false)
}
