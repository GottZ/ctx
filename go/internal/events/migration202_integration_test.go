//go:build integration

// Migration 202 sets the register's serving pointer from the migration rows
// of before, sets none without them, and gives qwen3-embedding-8b the guard
// thresholds ctx shipped for it — the issue type's own included. A model it
// names the serving one without a calibration gets the same numbers: they
// were the values in effect for it, and an installation that migrated before
// 202 keeps its behaviour.
package events

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// sameGuardCalibration compares two guard calibrations by value.
func sameGuardCalibration(a, b *embedmigration.GuardCalibration) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.ThresholdDuplicate != b.ThresholdDuplicate || a.ThresholdReview != b.ThresholdReview || len(a.Types) != len(b.Types) {
		return false
	}
	eq := func(x, y *float64) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	for name, ta := range a.Types {
		tb, ok := b.Types[name]
		if !ok || !eq(ta.ThresholdDuplicate, tb.ThresholdDuplicate) || !eq(ta.ThresholdReview, tb.ThresholdReview) {
			return false
		}
	}
	return true
}

func pointerOf(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var m string
	err := pool.QueryRow(context.Background(), `SELECT COALESCE(string_agg(model_key, ','), '') FROM context_embed_models WHERE serving`).Scan(&m)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMigration202WritesTheShippedGuardThresholds(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, status string
		want         string
	}{
		{"no migration row", "", ""},
		{"a done migration", "done", "test-embed-next"},
		{"a rolled-back migration", "rolled_back", "test-embed"},
		// A migration that never swapped proves nothing about the column
		// (review B5): its from_model was never checked against it.
		{"an aborted migration", "aborted", ""},
		{"a done migration, then an aborted one from another model", "done,aborted", "test-embed-next"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testdb.SetupTestDBUpTo(t, 201)
			if c.status != "" {
				for _, m := range []string{"test-embed", "test-embed-next", "test-embed-other"} {
					if _, err := pool.Exec(ctx, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims)
						VALUES ($1, 'test', 1024, 1024)`, m); err != nil {
						t.Fatal(err)
					}
				}
				for i, status := range strings.Split(c.status, ",") {
					from, to := "test-embed", "test-embed-next"
					if i > 0 {
						from, to = "test-embed-other", "test-embed" // a from_model nobody checked
					}
					if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, created_at)
						VALUES ($1, $2, 'embed-a', $3, now() + make_interval(secs => $4))`, from, to, status, i); err != nil {
						t.Fatal(err)
					}
				}
			}
			// Type rows written before 202 by the type write path (on this
			// schema it reads no pointer and writes no stamp, without
			// aborting its transaction): one with its own thresholds, one
			// without.
			for name, cfg := range map[string]string{
				"m202-tuned": `{"v":1,"guard":{"threshold_duplicate":0.985}}`,
				"m202-plain": `{"v":1,"guard":{"check":true}}`,
			} {
				if _, err := store.CreateBlockType(ctx, pool, store.BlockTypeWrite{Name: name, Scope: store.GlobalScope,
					Config: []byte(cfg), StampGuardThresholds: true}, nil, ""); err != nil {
					t.Fatalf("create %s on schema 201: %v", name, err)
				}
			}
			for key, scope := range map[string]string{"query.semantic_floor": "_global", "recall_check.epsilon": "_global", "rerank.blend_weight": "_global"} {
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.UpsertSetting(ctx, tx, key, scope, []byte(`0.4`), nil); err != nil {
					t.Fatalf("setting %s on schema 201: %v", key, err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.RunMigrationsUpTo(ctx, pool, 202); err != nil {
				t.Fatalf("migration 202: %v", err)
			}
			// The cosine-scale settings rows likewise.
			for key, want := range map[string]string{"query.semantic_floor": c.want, "recall_check.epsilon": c.want, "rerank.blend_weight": ""} {
				var stamp string
				if err := pool.QueryRow(ctx, `SELECT COALESCE(metadata->>'embed_model', '') FROM context_settings
					WHERE key = $1 AND scope = '_global'`, key).Scan(&stamp); err != nil {
					t.Fatal(err)
				}
				if stamp != want {
					t.Errorf("stamp of setting %s = %q, want %q", key, stamp, want)
				}
			}
			if p := pointerOf(t, pool); p != c.want {
				t.Errorf("pointer = %q, want %q", p, c.want)
			}
			// The rows with their own thresholds carry the pointed model:
			// those were in effect for it. Without a pointer no row is
			// stamped (the first confirm stamps them).
			for name, want := range map[string]string{"m202-tuned": c.want, "issue": c.want, "m202-plain": ""} {
				var stamp string
				if err := pool.QueryRow(ctx, `SELECT COALESCE(metadata->>'embed_model', '') FROM context_block_types
					WHERE name = $1 AND scope = '_global'`, name).Scan(&stamp); err != nil {
					t.Fatal(err)
				}
				if stamp != want {
					t.Errorf("stamp of %s = %q, want %q", name, stamp, want)
				}
			}
			shipped := blocktype.ShippedGuardCalibration()
			cal, err := embedmigration.ReadCalibration(ctx, pool, "qwen3-embedding-8b")
			if err != nil {
				t.Fatal(err)
			}
			if cal == nil || !sameGuardCalibration(cal.Guard, shipped) {
				t.Errorf("calibration of qwen3-embedding-8b = %+v, want the shipped %+v", cal, shipped)
			}
			for _, m := range []string{"test-embed", "test-embed-next", "test-embed-other"} {
				if c.status == "" {
					continue
				}
				cal, err := embedmigration.ReadCalibration(ctx, pool, m)
				if err != nil {
					t.Fatal(err)
				}
				switch {
				case m == c.want && (cal == nil || !sameGuardCalibration(cal.Guard, shipped) || !strings.Contains(cal.Source, "migration 202")):
					t.Errorf("calibration of the serving %s = %+v, want the shipped values with a source naming migration 202", m, cal)
				case m != c.want && cal != nil:
					t.Errorf("calibration of %s, not serving = %+v, want none", m, cal)
				}
			}
		})
	}
}
