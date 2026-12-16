//go:build integration

// Review findings N4/M1 over /api/manage: the query prefix of a registered
// model may change while no row serves it under an embed role (before the
// cutover): its stored documents do not depend on it and the cache keys on
// the prefix text. A served model's query prefix stays; the document prefix
// never changes. A prefix holding a backslash followed by n gets a warning.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedModelQueryPrefix -count=1 -v
package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedModelQueryPrefix(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := emcHandler(pool)
	registerSeedRow(t, pool, "serving-row", true, map[string]backends.ModelSpec{"default": {Model: "served-model"}, "embed_next": {Model: "next-model"}})
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	for _, m := range []map[string]any{
		{"model_key": "next-model", "family": "f", "native_dims": 1024, "stored_dims": 1024, "query_prefix": `Typo\nQuery: `, "document_prefix": ""},
		{"model_key": "served-model", "family": "f", "native_dims": 1024, "stored_dims": 1024},
	} {
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-register", "data": m})
		body := decodeBody(t, rec.Body.Bytes())
		if rec.Code != http.StatusOK {
			t.Fatalf("register %v = %d %v", m["model_key"], rec.Code, body)
		}
		if m["model_key"] == "next-model" && !strings.Contains(toJSON(body["warnings"]), "backslash followed by n") {
			t.Errorf("register with a literal backslash-n: warnings = %v, want the quoting warning", body["warnings"])
		}
	}
	set := func(model string, prefix any) (int, map[string]any) {
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-query-prefix", "data": map[string]any{"model_key": model, "query_prefix": prefix}})
		return rec.Code, decodeBody(t, rec.Body.Bytes())
	}
	const fixed = "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: "
	if code, m := set("next-model", fixed); code != http.StatusOK || m["model"].(map[string]any)["query_prefix"] != fixed {
		t.Fatalf("fix the query prefix of an unserved model = %d %v", code, m)
	}
	if p := h.backendPool.EmbedProfiles()["next-model"]; p.QueryPrefix == nil || *p.QueryPrefix != fixed || p.DocumentPrefix == nil || *p.DocumentPrefix != "" {
		t.Errorf("pool register after the change = %+v, want the fixed query prefix and the document prefix unchanged", p)
	}
	if code, m := set("next-model", nil); code != http.StatusOK || m["model"].(map[string]any)["query_prefix"] != nil {
		t.Errorf("back to the built-in prefix = %d %v", code, m)
	}
	if code, m := set("served-model", "Q> "); code != http.StatusBadRequest || !strings.Contains(toJSON(m), "serving-row") {
		t.Errorf("query prefix of a served model = %d %v, want 400 naming the row", code, m)
	}
	if code, m := set("no-such-model", "Q> "); code != http.StatusNotFound {
		t.Errorf("query prefix of an unregistered model = %d %v, want 404", code, m)
	}
	if rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-query-prefix", "data": map[string]any{"model_key": "next-model"}}); rec.Code != http.StatusBadRequest {
		t.Errorf("without query_prefix = %d, want 400 (null must be said, not implied)", rec.Code)
	}
}
