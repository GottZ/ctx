//go:build integration

// Migration 204: before the pack block type existed, a client
// could write any metadata key, including the six that became the pack mark.
// A pre-existing row with metadata.pack_name would be forced to type 'pack' by
// trg_block_a_pack_type on its next metadata UPDATE and would then be refused
// as a marked foreign block (packGateSQL) — an ordinary client block turned
// into an unclaimable pack by the migration. Migration 204 therefore renames
// the six keys to legacy_<key> on pre-existing rows BEFORE it creates the
// trigger.
package store_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/migrations"
)

const migration201File = "204_pack_block_type.sql"

func m201Meta(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) map[string]any {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT metadata FROM context_blocks WHERE id = $1::uuid`, id).Scan(&raw); err != nil {
		t.Fatalf("read metadata of %s: %v", id, err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode metadata of %s (%s): %v", id, raw, err)
	}
	return out
}

func m201Type(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var typ string
	if err := pool.QueryRow(ctx, `SELECT type_name FROM context_blocks WHERE id = $1::uuid`, id).Scan(&typ); err != nil {
		t.Fatalf("read type of %s: %v", id, err)
	}
	return typ
}

func m201Seed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, title string, meta map[string]any) string {
	t.Helper()
	// Raw fixture by necessity: the rows must exist BEFORE migration 204
	// (schema 199), where no pack write path and no mark-key gate exist yet —
	// they are the legacy client rows the migration has to rename.
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_blocks
		   (category, title, content, scope, metadata, type_name, type_source, sensitivity, sensitivity_source)
		 VALUES ('m201', $1, 'legacy client body', 'private', $2::jsonb, 'knowledge', 'manual', 'internal', 'manual')
		 RETURNING id::text`,
		title, raw).Scan(&id); err != nil {
		t.Fatalf("seed %q before migration 204: %v", title, err)
	}
	return id
}

func TestMigration204_LegacyPackKeys_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDBUpTo(t, 199)

	legacyMeta := map[string]any{
		"pack_name":            "legacy-client-pack",
		"pack_uuid":            "019a0000-0000-7000-8000-0000000000a1",
		"pack_version":         float64(3),
		"pack_id":              "legacy-id",
		"pack_sha256":          strings.Repeat("a", 64),
		"pack_manifest_sha256": strings.Repeat("b", 64),
		"pack_size":            float64(7),
		"note":                 "kept",
	}
	legacyID := m201Seed(t, ctx, pool, "m201 legacy pack_name", legacyMeta)
	uuidOnlyID := m201Seed(t, ctx, pool, "m201 legacy pack_uuid only", map[string]any{
		"pack_uuid": "019a0000-0000-7000-8000-0000000000a2",
		"pack_size": float64(4),
		"note":      "kept",
	})
	plainID := m201Seed(t, ctx, pool, "m201 plain pack_size", map[string]any{
		"pack_size": float64(4),
		"package":   "not-a-mark",
		"note":      "kept",
	})
	var plainBefore string
	if err := pool.QueryRow(ctx, `SELECT metadata::text FROM context_blocks WHERE id = $1::uuid`, plainID).Scan(&plainBefore); err != nil {
		t.Fatalf("read plain metadata before: %v", err)
	}

	if err := store.RunMigrationsUpTo(ctx, pool, 204); err != nil {
		t.Fatalf("apply migration 204: %v", err)
	}

	if typ := m201Type(t, ctx, pool, legacyID); typ == "pack" {
		t.Fatalf("a legacy client block with metadata.pack_name became type %q — it must stay ordinary", typ)
	}
	gotLegacy := m201Meta(t, ctx, pool, legacyID)
	for _, k := range []string{"pack_name", "pack_uuid", "pack_version", "pack_id", "pack_sha256", "pack_manifest_sha256"} {
		if v, ok := gotLegacy[k]; ok {
			t.Errorf("legacy row still carries mark key %q = %v after migration 204", k, v)
		}
	}
	for _, k := range []string{"pack_name", "pack_uuid", "pack_version", "pack_id", "pack_sha256", "pack_manifest_sha256"} {
		legacyKey := "legacy_" + k
		if !reflect.DeepEqual(gotLegacy[legacyKey], legacyMeta[k]) {
			t.Errorf("legacy %s = %v, want %v", legacyKey, gotLegacy[legacyKey], legacyMeta[k])
		}
	}
	if gotLegacy["pack_size"] != float64(7) || gotLegacy["note"] != "kept" {
		t.Errorf("ordinary keys changed on the legacy row: %v", gotLegacy)
	}

	gotUUIDOnly := m201Meta(t, ctx, pool, uuidOnlyID)
	if _, ok := gotUUIDOnly["pack_uuid"]; ok {
		t.Errorf("uuid-only legacy row still carries pack_uuid: %v", gotUUIDOnly)
	}
	if gotUUIDOnly["legacy_pack_uuid"] != "019a0000-0000-7000-8000-0000000000a2" ||
		gotUUIDOnly["pack_size"] != float64(4) || gotUUIDOnly["note"] != "kept" {
		t.Errorf("uuid-only legacy row = %v", gotUUIDOnly)
	}

	var plainAfter string
	if err := pool.QueryRow(ctx, `SELECT metadata::text FROM context_blocks WHERE id = $1::uuid`, plainID).Scan(&plainAfter); err != nil {
		t.Fatalf("read plain metadata after: %v", err)
	}
	if plainAfter != plainBefore {
		t.Errorf("plain client metadata changed by migration 204: before=%s after=%s", plainBefore, plainAfter)
	}

	// Single-shot migration must be idempotent: re-running the file on a
	// database whose legacy rows are already renamed touches no row.
	var fpBefore string
	if err := pool.QueryRow(ctx,
		`SELECT md5(string_agg(id::text || metadata::text || type_name, ',' ORDER BY id)) FROM context_blocks`).Scan(&fpBefore); err != nil {
		t.Fatalf("fingerprint before re-run: %v", err)
	}
	sql, err := migrations.FS.ReadFile(migration201File)
	if err != nil {
		t.Fatalf("read %s: %v", migration201File, err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin re-run tx: %v", err)
	}
	if _, err := tx.Exec(ctx, string(sql)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("re-run %s: %v", migration201File, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit re-run tx: %v", err)
	}
	var fpAfter string
	if err := pool.QueryRow(ctx,
		`SELECT md5(string_agg(id::text || metadata::text || type_name, ',' ORDER BY id)) FROM context_blocks`).Scan(&fpAfter); err != nil {
		t.Fatalf("fingerprint after re-run: %v", err)
	}
	if fpAfter != fpBefore {
		t.Fatalf("re-running migration 204 changed rows: fingerprint %s -> %s", fpBefore, fpAfter)
	}

	// The legacy block is normally editable now: the client write path neither
	// refuses it as a marked block nor gets its type forced to 'pack'.
	edited, err := store.UpsertBlock(ctx, pool, "m201", "m201 legacy pack_name", "edited body", nil,
		nil, "private", true, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatalf("legacy block is not normally editable after migration 204: %v", err)
	}
	if edited.ID != legacyID {
		t.Errorf("edit created a new block %s instead of updating legacy %s", edited.ID, legacyID)
	}
	if typ := m201Type(t, ctx, pool, legacyID); typ == "pack" {
		t.Errorf("normal edit of the legacy block forced type 'pack'")
	}

	// The trigger is armed after the migration: a NEW row carrying pack_name
	// is a pack block. Raw insert by necessity: it plays a direct SQL writer
	// (psql, an older binary) that bypasses the app's stripPackKeys gate, the
	// only way to prove the DB half of the invariant (trg_block_a_pack_type).
	var newID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_blocks (category, title, content, scope, metadata, type_name, type_source)
		 VALUES ('m201', 'm201 new marked', 'after migration', 'private', '{"pack_name":"after"}'::jsonb, 'knowledge', 'manual')
		 RETURNING id::text`).Scan(&newID); err != nil {
		t.Fatalf("insert marked row after migration: %v", err)
	}
	if typ := m201Type(t, ctx, pool, newID); typ != "pack" {
		t.Errorf("new row with metadata.pack_name has type %q, want pack (trigger not armed)", typ)
	}
}
