//go:build integration

package main

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/schemacontract"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// Issue #693 at the boot: a confirmed re-embed migration that waits for its
// cleanup, days on a store whose operator watches the new space, does not
// stop a restart in mode enforce, and neither does a rollback anchor that
// lost a part.

// confirmedMigration693 confirms a re-embed migration over the production
// path and returns its id: the anchor of its rollback stands.
func confirmedMigration693(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	ctx := context.Background()
	for _, k := range []string{"boot-embed", "boot-embed-next"} {
		if _, err := pool.Exec(ctx, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims) VALUES ($1, 'boot', 1024, 1024)`, k); err != nil {
			t.Fatalf("model %s: %v", k, err)
		}
	}
	if err := embedmigration.SetCalibration(ctx, pool, "boot-embed-next", &embedmigration.Calibration{
		Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.995, ThresholdReview: 0.935}, Source: "test fixture"}); err != nil {
		t.Fatalf("calibrate: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
		Name: "boot-embed", Host: "http://127.0.0.1:11434", Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull, Locality: backends.LocalityLocal,
		Roles:    []string{backends.RoleEmbed},
		ModelMap: map[string]backends.ModelSpec{"embed": {Model: "boot-embed"}, "embed_next": {Model: "boot-embed-next"}},
		Enabled:  true, Scope: backends.GlobalScope,
	}, nil); err != nil {
		t.Fatalf("backend: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// The _next twins of the verify gate: every index of context_blocks that
	// names the serving column, on embedding_next. The confirm compares each
	// with the definition the gate builds and refuses another.
	rows, err := pool.Query(ctx, `SELECT indexname, indexdef FROM pg_indexes
		WHERE schemaname = 'public' AND tablename = 'context_blocks' AND indexdef ~ '\membedding\M'`)
	if err != nil {
		t.Fatal(err)
	}
	var twins []string
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatal(err)
		}
		twin := name + "_next"
		if name == "idx_embedding_hnsw" {
			twin = "idx_embedding_next_hnsw"
		}
		def = strings.Replace(def, "INDEX "+name+" ON", "INDEX "+twin+" ON", 1)
		twins = append(twins, regexp.MustCompile(`\bembedding\b`).ReplaceAllString(def, "embedding_next"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, ddl := range twins {
		if _, err := pool.Exec(ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}

	var id string
	if err := pool.QueryRow(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, verify_started_at, verify_report, reference_text, reference_vector)
		VALUES ('boot-embed', 'boot-embed-next', 'boot-embed', 'verifying', now(), '{"result":"green"}', 'text', array_fill(1::real, ARRAY[1024])::vector) RETURNING id::text`).Scan(&id); err != nil {
		t.Fatalf("migration: %v", err)
	}
	if _, err := events.ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), id); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	return id
}

// TestSchemaContractBoot_Enforce_StartsWithARollbackAnchor: green before #693
// as well, with ten param drifts in the log (an unknown passive object never
// stopped a start); it holds that line for the anchor's own finding, and the
// log of a boot in mode warn names no drift while the anchor is whole.
func TestSchemaContractBoot_Enforce_StartsWithARollbackAnchor(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	id := confirmedMigration693(t, pool)

	for _, mode := range []string{schemacontract.ModeEnforce, schemacontract.ModeWarn} {
		out, exitCode := runContractBootHelper(t, dsn, mode)
		if exitCode != 0 || !strings.Contains(out, "schemaContractBoot returned") {
			t.Fatalf("mode %s: exit code = %d, want 0: a rollback anchor must not stop a start\noutput:\n%s", mode, exitCode, out)
		}
		if strings.Contains(out, "drift") {
			t.Errorf("mode %s: the boot logs a drift while the anchor is whole:\n%s", mode, out)
		}
	}

	// The vectors of the way back are gone: a finding, and no reason to keep
	// a store that serves from starting.
	if _, err := pool.Exec(context.Background(), `ALTER TABLE context_blocks DROP COLUMN embedding_old`); err != nil {
		t.Fatal(err)
	}
	out, exitCode := runContractBootHelper(t, dsn, schemacontract.ModeEnforce)
	if exitCode != 0 {
		t.Fatalf("broken anchor: exit code = %d, want 0\noutput:\n%s", exitCode, out)
	}
	out, _ = runContractBootHelper(t, dsn, schemacontract.ModeWarn)
	if !strings.Contains(out, "rollback_anchor") || !strings.Contains(out, id) || !strings.Contains(out, "embedding_old") {
		t.Errorf("broken anchor: the boot in mode warn does not name the finding:\n%s", out)
	}
}
