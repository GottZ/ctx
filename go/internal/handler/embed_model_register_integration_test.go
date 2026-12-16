//go:build integration

// Harrier wave 1: the embedding model register is the operator's through the
// manage surface (embed-migration-register / embed-migration-models; CLI
// `ctx admin embed-migration register` / `models`), not only through SQL.
// A register row carries the model's instruction prefixes (migration 200);
// the write reloads this instance's backend pool at once (the NOTIFY reloads
// the others), so the next embed call of the model uses them.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedModelRegister -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

const registerCardQuery = "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: "

func registerSeedRow(t *testing.T, pool *pgxpool.Pool, name string, enabled bool, modelMap map[string]backends.ModelSpec) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b := &backends.Backend{
		Name: name, Host: "http://127.0.0.1:11434", Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull,
		Locality: backends.LocalityLAN, Roles: []string{backends.RoleEmbed, backends.RoleDreamEmbed},
		ModelMap: modelMap, Enabled: enabled, Scope: backends.GlobalScope,
	}
	if _, err := store.CreateBackend(ctx, tx, b, nil); err != nil {
		t.Fatalf("create backend %s: %v", name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit backend %s: %v", name, err)
	}
}

func decodeBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return m
}

func TestEmbedModelRegister(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	registerSeedRow(t, pool, "serving-8b", true, map[string]backends.ModelSpec{
		"default": {Model: "qwen3-embedding-8b"},
	})
	registerSeedRow(t, pool, "alias-row", true, map[string]backends.ModelSpec{
		"default":     {Model: "qwen3-embedding-8b"},
		"dream-embed": {Model: "some-alias-of-8b"},
		"embed_next":  {Model: "harrier-like"},
	})
	h := emcHandler(pool)
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatalf("pool reload: %v", err)
	}
	register := func(data map[string]any) (int, map[string]any) {
		t.Helper()
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-register", "data": data})
		return rec.Code, decodeBody(t, rec.Body.Bytes())
	}
	card := map[string]any{
		"model_key": "harrier-like", "family": "harrier", "native_dims": 1024, "stored_dims": 1024,
		"quantization": "Q8_0", "query_prefix": registerCardQuery, "document_prefix": "",
	}

	t.Run("register_with_prefixes_reaches_the_pool", func(t *testing.T) {
		code, m := register(card)
		if code != http.StatusOK || m["success"] != true {
			t.Fatalf("register = %d %v, want 200", code, m)
		}
		model, _ := m["model"].(map[string]any)
		if model["query_prefix"] != registerCardQuery || model["document_prefix"] != "" {
			t.Errorf("stored prefixes = %q / %q, want the card's query prefix and an empty document prefix",
				model["query_prefix"], model["document_prefix"])
		}
		prof, ok := h.backendPool.EmbedProfiles()["harrier-like"]
		if !ok || prof.QueryPrefix == nil || *prof.QueryPrefix != registerCardQuery || prof.DocumentPrefix == nil || *prof.DocumentPrefix != "" {
			t.Errorf("pool register after the write = %+v ok=%v — the instance must reload synchronously", prof, ok)
		}
		var q, d *string
		if err := pool.QueryRow(ctx, `SELECT query_prefix, document_prefix FROM context_embed_models WHERE model_key = 'harrier-like'`).Scan(&q, &d); err != nil {
			t.Fatalf("read row: %v", err)
		}
		if q == nil || *q != registerCardQuery || d == nil || *d != "" {
			t.Errorf("row = %v / %v", q, d)
		}
	})

	t.Run("a_registered_model_is_not_changed", func(t *testing.T) {
		other := map[string]any{}
		for k, v := range card {
			other[k] = v
		}
		other["query_prefix"] = "changed> "
		code, m := register(other)
		if code != http.StatusConflict || !strings.Contains(m["error"].(string), "already registered") {
			t.Errorf("second register = %d %v, want 409 already registered", code, m)
		}
	})

	t.Run("prefixes_for_a_served_model_are_refused", func(t *testing.T) {
		code, m := register(map[string]any{
			"model_key": "some-alias-of-8b", "family": "qwen3-embedding", "native_dims": 4096, "stored_dims": 1024,
			"query_prefix": "Q> ",
		})
		if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), "alias-row") {
			t.Errorf("register of a served model with a prefix = %d %v, want 400 naming alias-row", code, m)
		}
		// Without prefixes the same model registers: nothing about its
		// embedding changes.
		code, m = register(map[string]any{
			"model_key": "some-alias-of-8b", "family": "qwen3-embedding", "native_dims": 4096, "stored_dims": 1024,
		})
		if code != http.StatusOK {
			t.Errorf("register of a served model without prefixes = %d %v, want 200", code, m)
		}
	})

	t.Run("validation", func(t *testing.T) {
		for _, c := range []struct {
			name string
			data map[string]any
		}{
			{"no model_key", map[string]any{"family": "x", "native_dims": 1024, "stored_dims": 1024}},
			{"padded model_key", map[string]any{"model_key": " m ", "family": "x", "native_dims": 1024, "stored_dims": 1024}},
			{"no family", map[string]any{"model_key": "m1", "native_dims": 1024, "stored_dims": 1024}},
			{"stored above native", map[string]any{"model_key": "m2", "family": "x", "native_dims": 512, "stored_dims": 1024}},
			{"prefix too long", map[string]any{"model_key": "m3", "family": "x", "native_dims": 1024, "stored_dims": 1024, "query_prefix": strings.Repeat("p", 4097)}},
			{"NUL in model_key", map[string]any{"model_key": "m\x00", "family": "x", "native_dims": 1024, "stored_dims": 1024}},
		} {
			if code, m := register(c.data); code != http.StatusBadRequest {
				t.Errorf("%s: register = %d %v, want 400", c.name, code, m)
			}
		}
	})

	t.Run("models_lists_the_register_and_the_unregistered_models_in_use", func(t *testing.T) {
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-models"})
		m := mustSuccess(t, rec)
		models, _ := m["models"].([]any)
		byKey := map[string]map[string]any{}
		for _, x := range models {
			row := x.(map[string]any)
			byKey[row["model_key"].(string)] = row
		}
		eightB := byKey["qwen3-embedding-8b"]
		if eightB == nil || eightB["query_prefix"] != nil || eightB["document_prefix"] != nil {
			t.Fatalf("114's row = %v, want registered with NULL prefixes", eightB)
		}
		if !strings.HasPrefix(eightB["effective_query_prefix"].(string), "Instruct: Represent the query") {
			t.Errorf("effective query prefix of the 8B = %q, want the built-in one", eightB["effective_query_prefix"])
		}
		hl := byKey["harrier-like"]
		if hl == nil || hl["effective_query_prefix"] != registerCardQuery || hl["effective_document_prefix"] != "" {
			t.Errorf("harrier-like = %v, want the card's prefixes as effective", hl)
		}
		if used := toStrings(hl["used_by"]); strings.Join(used, ",") != "alias-row:embed_next" {
			t.Errorf("harrier-like used_by = %v, want [alias-row:embed_next]", used)
		}
		if used := toStrings(eightB["used_by"]); strings.Join(used, ",") != "alias-row:embed,serving-8b:dream-embed,serving-8b:embed" {
			t.Errorf("8B used_by = %v", used)
		}
		if un, _ := m["unregistered_in_use"].([]any); len(un) != 0 {
			t.Errorf("unregistered_in_use = %v, want none (the alias was registered above)", un)
		}
	})

	t.Run("an_unregistered_model_in_use_is_named", func(t *testing.T) {
		registerSeedRow(t, pool, "fresh-install", true, map[string]backends.ModelSpec{
			"default": {Model: "nomic-like"},
		})
		if err := h.backendPool.Reload(ctx); err != nil {
			t.Fatalf("pool reload: %v", err)
		}
		m := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-models"}))
		un, _ := m["unregistered_in_use"].([]any)
		if len(un) != 1 {
			t.Fatalf("unregistered_in_use = %v, want the one model without a row", un)
		}
		row := un[0].(map[string]any)
		if row["model"] != "nomic-like" || strings.Join(toStrings(row["used_by"]), ",") != "fresh-install:dream-embed,fresh-install:embed" {
			t.Errorf("unregistered_in_use[0] = %v", row)
		}
	})
}
