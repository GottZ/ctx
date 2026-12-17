//go:build integration

package settings_test

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/testdb"
)

// A calibration on the serving row that does not read (written past
// SetCalibration, by SQL) takes no override with it: the override layer reads
// the serving model's name only, every row stays, the cosine-scale ones bound
// as before (migration 202, review B2).
func TestOverridesSurviveAnUnreadableServingCalibration(t *testing.T) {
	resetEnvIT(t)
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
		ModelKey: "ur-model", Family: "test", NativeDims: 1024, StoredDims: 1024}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_models
		SET serving = true, calibration = '{"guard":{"threshold_duplicate":"0.98","threshold_review":0.92}}'::jsonb
		WHERE model_key = 'ur-model'`); err != nil {
		t.Fatal(err)
	}
	upsertIT(t, pool, "rerank.blend_weight", `0.6`)
	upsertIT(t, pool, "query.semantic_floor", `0.4`)
	if _, err := pool.Exec(ctx, `UPDATE context_settings SET metadata = '{"embed_model":"ur-model"}' WHERE key = 'query.semantic_floor'`); err != nil {
		t.Fatal(err)
	}
	envCfg, envIssues := config.FromEnv()
	eff, _ := settings.Bootstrap(ctx, pool, envCfg, envIssues)
	if eff.Rerank.BlendWeight != 0.6 || eff.Query.SemanticFloor != 0.4 {
		t.Errorf("after Bootstrap with an unreadable serving calibration: blend_weight %v, semantic_floor %v; want 0.6 and 0.4 from their rows",
			eff.Rerank.BlendWeight, eff.Query.SemanticFloor)
	}
	s, err := embedmigration.ReadServing(ctx, pool)
	if err != nil || s.Model != "ur-model" || s.Calibration != nil || s.Unreadable == nil {
		t.Errorf("ReadServing = %+v, %v; want the model, no calibration, the reason it does not read", s, err)
	}
	for _, raw := range []string{`{"guard":{"threshold_duplicate":0.1,"threshold_review":0.9}}`, `{"guard":{"threshold_duplicate":0.98,"threshold_review":2}}`} {
		if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET calibration = $1::jsonb WHERE model_key = 'ur-model'`, raw); err != nil {
			t.Fatal(err)
		}
		if s, err := embedmigration.ReadServing(ctx, pool); err != nil || s.Calibration != nil || s.Unreadable == nil {
			t.Errorf("calibration %s written by hand: ReadServing = %+v, %v; want it not used", raw, s, err)
		}
	}
}
