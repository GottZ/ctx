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
		{"an aborted migration", "aborted", "test-embed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testdb.SetupTestDBUpTo(t, 201)
			if c.status != "" {
				for _, m := range []string{"test-embed", "test-embed-next"} {
					if _, err := pool.Exec(ctx, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims)
						VALUES ($1, 'test', 1024, 1024)`, m); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status)
					VALUES ('test-embed', 'test-embed-next', 'embed-a', $1)`, c.status); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.RunMigrationsUpTo(ctx, pool, 202); err != nil {
				t.Fatalf("migration 202: %v", err)
			}
			if p := pointerOf(t, pool); p != c.want {
				t.Errorf("pointer = %q, want %q", p, c.want)
			}
			shipped := blocktype.ShippedGuardCalibration()
			cal, err := embedmigration.ReadCalibration(ctx, pool, "qwen3-embedding-8b")
			if err != nil {
				t.Fatal(err)
			}
			if cal == nil || !sameGuardCalibration(cal.Guard, shipped) {
				t.Errorf("calibration of qwen3-embedding-8b = %+v, want the shipped %+v", cal, shipped)
			}
			for _, m := range []string{"test-embed", "test-embed-next"} {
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
