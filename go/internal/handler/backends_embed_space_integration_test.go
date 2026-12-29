//go:build integration

// Review finding M2 over backend-create/-update: once a re-embed migration
// records what the vector column holds, an enabled _global embed row that
// would embed another model into it is refused (422) — unless the
// equivalence probe proved it embeds like that model; a tenant row is not
// refused here (the confirm names those). And a row whose embed model has no
// register row, while a model with prefixes of its own is served, gets a
// warning: it embeds under the built-in prefixes.
//
//	go test -tags=integration ./internal/handler/ -run TestBackendEmbedSpace -count=1 -v
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestBackendEmbedSpace(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	createRow := func(name, model string, extra map[string]any) (int, map[string]any) {
		t.Helper()
		data := map[string]any{"name": name, "base_url": "http://10.0.0.7:8081", "protocol": "openai", "locality": "lan",
			"roles": []string{"embed", "dream-embed"}, "model_map": map[string]any{"default": model}}
		for k, v := range extra {
			data[k] = v
		}
		rec := manageAdminNoKey(t, h, map[string]any{"action": "backend-create", "data": data})
		return rec.Code, decodeBody(t, rec.Body.Bytes())
	}

	// No migration yet: the column's model is unknown, nothing is refused.
	if code, m := createRow("before-any-migration", "anything", nil); code != http.StatusOK {
		t.Fatalf("create without a migration history = %d %v", code, m)
	}

	// A done migration emc-embed → emc-embed-next: the column holds the new model.
	if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, finished_at)
		VALUES ($1, $2, 'x', 'done', now())`, emcFromModel, emcToModel); err != nil {
		t.Fatalf("seed done migration: %v", err)
	}
	if code, m := createRow("old-model-fallback", emcFromModel, nil); code != http.StatusUnprocessableEntity ||
		!strings.Contains(toJSON(m), emcToModel) {
		t.Errorf("an enabled _global row on the old model after the cutover = %d %v, want 422 naming %q", code, m, emcToModel)
	}
	if code, m := createRow("new-model-fallback", emcToModel, nil); code != http.StatusOK {
		t.Errorf("a row on the column's model = %d %v, want 200", code, m)
	}
	if code, m := createRow("disabled-old", emcFromModel, map[string]any{"enabled": false}); code != http.StatusOK {
		t.Errorf("a disabled row on the old model = %d %v, want 200 (it embeds nothing)", code, m)
	}
	// Switching it on is the same write as creating it enabled.
	var id string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM context_backends WHERE name = 'disabled-old'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if rec := manageAdminNoKey(t, h, map[string]any{"action": "backend-update", "id": id, "data": map[string]any{"enabled": true}}); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("enabling a row on the old model after the cutover = %d %s, want 422", rec.Code, rec.Body.String())
	}
	// An alias the equivalence probe proved to embed like the column's model.
	proof := map[string]any{"embed_equivalence_verified": true, "embed_equivalence_proof": map[string]any{
		"ref_model": emcToModel, "model": "alias-of-new", "min_cosine": 0.999, "reference": "x", "samples": 6, "checked_at": "2026-12-16T00:00:00Z"}}
	if code, m := createRow("proven-alias", "alias-of-new", map[string]any{"metadata": proof}); code != http.StatusOK {
		t.Errorf("a proven-equivalent alias row = %d %v, want 200", code, m)
	}

	// The warning: a prefixed model is served, a row names an unregistered model.
	if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET query_prefix = 'Q> ', document_prefix = '' WHERE model_key = $1`, emcToModel); err != nil {
		t.Fatal(err)
	}
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	// The proof of this row was made under the prefixes the column's model
	// has now (a proof binds the prefixes of both sides, PR #638 review).
	qp, dp := "Q> ", ""
	reproved := map[string]any{"embed_equivalence_verified": true, "embed_equivalence_proof": map[string]any{
		"ref_model": emcToModel, "model": "alias-of-new", "min_cosine": 0.999, "reference": "x", "samples": 6, "checked_at": "2026-12-16T00:00:00Z",
		"ref_prefixes": embedmigration.PrefixDigest(backends.EmbedProfile{QueryPrefix: &qp, DocumentPrefix: &dp}),
		"prefixes":     embedmigration.PrefixDigest(backends.EmbedProfile{})}}
	code, m := createRow("unregistered-alias", "alias-of-new", map[string]any{"metadata": reproved})
	warns, _ := m["warnings"].([]any)
	if code != http.StatusOK || len(warns) == 0 || !strings.Contains(toJSON(warns), "built-in prefixes") {
		t.Errorf("a row on an unregistered model beside a prefixed one = %d %v, want 200 with the prefix warning", code, m)
	}
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// manageAdminNoKey is manageAdmin with a server-admin whose key id is empty:
// a backend write stamps created_by with the key id, which must be a uuid
// of a real key or nothing.
func manageAdminNoKey(t *testing.T, h *ManageHandler, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	ar := adminAR()
	ar.ApiKeyID = ""
	req := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(raw))
	req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
	rec := httptest.NewRecorder()
	h.HandleManage(rec, req)
	return rec
}
