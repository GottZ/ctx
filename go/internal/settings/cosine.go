package settings

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
)

// bindCosineRows binds the override rows of the cosine-scale keys
// (config.CosineScaleKeys: query.semantic_floor, recall_check.epsilon) to the
// serving embedding model (migration 202). Such a value is a cosine of one
// model's space; a row counts only for the model it was written under — its
// stamp (store.SettingOverride.EmbedModel) — and a row stamped with another
// model is left out of the build, so the key falls back to the next scope's
// bound row, else to its environment value or default. While no model is
// named every row counts, stamped or not, as before 202. An unstamped row
// counts only then: the first switch and migration 202 stamp it with the
// model it was in effect for.
//
// The rows stay in the table and in the API: a cutover back to the model they
// were written under brings them back without a write.
func bindCosineRows(ctx context.Context, pool *pgxpool.Pool, rows []store.SettingOverride) ([]store.SettingOverride, error) {
	model, err := embedmigration.ReadServingModel(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("settings: serving model for the cosine-scale keys: %w", err)
	}
	return bindCosineRowsTo(model, rows), nil
}

// bindCosineRowsTo is bindCosineRows for a known serving model ("" = none).
func bindCosineRowsTo(model string, rows []store.SettingOverride) []store.SettingOverride {
	if model == "" {
		return rows
	}
	out := rows[:0:0]
	for _, r := range rows {
		if config.IsCosineScale(r.Key) && r.EmbedModel != model {
			noteUnboundRow(r, model)
			continue
		}
		out = append(out, r)
	}
	return out
}

// unboundRowsNoted holds the rows left out already logged, per process: the
// override layer runs at every reload and every tenant overlay build, and a
// row of the other model stays left out as long as this one serves.
var unboundRowsNoted sync.Map

// noteUnboundRow logs a left-out row once per row, stamp and serving model.
func noteUnboundRow(r store.SettingOverride, serving string) {
	if _, seen := unboundRowsNoted.LoadOrStore(r.Key+"\x00"+r.Scope+"\x00"+r.EmbedModel+"\x00"+serving, struct{}{}); seen {
		return
	}
	slog.Info("settings: cosine-scale override written under another embedding model — not applied while this one serves",
		"key", r.Key, "scope", r.Scope, "written_under", r.EmbedModel, "serving", serving)
}

// warnCosineEnv names the environment variables that set a cosine-scale key
// (config.CosineEnvOverrides): such a value is bound to no model and applies
// to whichever serves, and a confirm refuses while one is set.
func warnCosineEnv() {
	if vars := config.CosineEnvOverrides(); len(vars) > 0 {
		slog.Warn("settings: an environment variable sets a cosine of the embedding model's space — it is bound to no model; write the value as a setting (bound to the serving model) and remove the variable before a re-embed migration: a confirm refuses while it is set",
			"env", vars)
	}
}
