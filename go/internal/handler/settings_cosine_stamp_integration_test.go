//go:build integration

// Migration 202: a settings write of a cosine-scale key (query.semantic_floor,
// recall_check.epsilon) stamps the row with the serving embedding model in the
// upsert itself — one statement, one audit row — and the value applies while
// that model serves. Another key is written as before, without a stamp.
//
//	go test -tags=integration ./internal/handler/ -run TestSettingsCosineWriteStampsTheServingModel -count=1 -v
package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestSettingsCosineWriteStampsTheServingModel(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, v := range config.EnvVars() { // a clean env base, as the settings API test has it
		t.Setenv(v, "")
	}
	t.Setenv(settings.EnvDisable, "")
	t.Setenv("CONTEXT_DB_PASSWORD", "test") // required by the env build
	stampServe(t, pool, "cs-model")

	actor, _, err := store.CreateApiKey(ctx, pool, "settings-cosine-actor", "private", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	envCfg, envIssues := config.FromEnv()
	if envIssues = append(envIssues, config.Validate(envCfg)...); config.HasErrors(envIssues) {
		t.Fatalf("env fixture invalid: %v", envIssues)
	}
	cfgStore := config.NewStore(envCfg)
	ar := &auth.AuthResult{ApiKeyID: actor.ID, HomeScope: "private", ReadScopes: []string{"private"}, IsValid: true, IsAdmin: true}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), authResultKey, ar)))
		})
	})
	MountSettings(router, NewSettingsHandler(pool, cfgStore))
	api := &settingsAPI{router: router, cfg: cfgStore, pool: pool}

	row := func(t *testing.T, key string) (stamp string, audits int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT COALESCE(metadata->>'embed_model', ''),
			(SELECT count(*)::int FROM context_settings_audit WHERE entity_key = $1)
			  FROM context_settings WHERE key = $1 AND scope = '_global'`, key).Scan(&stamp, &audits); err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		return stamp, audits
	}

	if rec := api.do(t, http.MethodPut, "/api/settings/query.semantic_floor", `{"value":"0.485"}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT query.semantic_floor: %d %s", rec.Code, rec.Body.String())
	}
	if stamp, audits := row(t, "query.semantic_floor"); stamp != "cs-model" || audits != 1 {
		t.Errorf("query.semantic_floor: stamp %q, %d audit rows; want cs-model, 1", stamp, audits)
	}
	if got := cfgStore.Snapshot().Query.SemanticFloor; got != 0.485 {
		t.Errorf("effective query.semantic_floor = %v, want 0.485 (written under the serving model)", got)
	}
	if rec := api.do(t, http.MethodPut, "/api/settings/rerank.blend_weight", `{"value":"0.6"}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT rerank.blend_weight: %d %s", rec.Code, rec.Body.String())
	}
	if stamp, _ := row(t, "rerank.blend_weight"); stamp != "" {
		t.Errorf("rerank.blend_weight stamped %q, want no stamp (not on the cosine scale)", stamp)
	}

	// Under the next model the write replaces cs-model's value; the row holds
	// one per scope, so the answer names what left it (issue #651, point 2).
	stampServe(t, pool, "cs-next")
	rec := api.do(t, http.MethodPut, "/api/settings/query.semantic_floor", `{"value":"0.5"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT query.semantic_floor under cs-next: %d %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "replaced query.semantic_floor = 0.485") || !strings.Contains(body, "cs-model") {
		t.Errorf("answer of a write that replaced cs-model's value: %s; want a warning naming 0.485 and cs-model", body)
	}
	rec = api.do(t, http.MethodPut, "/api/settings/query.semantic_floor", `{"value":"0.49"}`)
	if body := rec.Body.String(); rec.Code != http.StatusOK || strings.Contains(body, "replaced") {
		t.Errorf("a second write under the same model: %d %s; want no warning about a replaced value", rec.Code, body)
	}
}
