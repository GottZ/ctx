//go:build integration

// Migration 202 sets the register's serving pointer from the migration rows
// of before, sets none without them, and gives qwen3-embedding-8b the guard
// thresholds ctx shipped for it.
package events

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func pointerOf(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var m string
	err := pool.QueryRow(context.Background(), `SELECT COALESCE(string_agg(model_key, ','), '') FROM context_embed_models WHERE serving`).Scan(&m)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMigration202SetsThePointerFromTheMigrationRows(t *testing.T) {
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
			cal, err := embedmigration.ReadCalibration(ctx, pool, "qwen3-embedding-8b")
			if err != nil {
				t.Fatal(err)
			}
			if cal == nil || cal.Guard == nil || cal.Guard.ThresholdDuplicate != 0.98 || cal.Guard.ThresholdReview != 0.92 {
				t.Errorf("calibration of qwen3-embedding-8b = %+v, want the shipped 0.98 / 0.92", cal)
			}
			if cal, err := embedmigration.ReadCalibration(ctx, pool, "test-embed-next"); c.status != "" && (err != nil || cal != nil) {
				t.Errorf("calibration of another model = %+v (%v), want none", cal, err)
			}
		})
	}
}
