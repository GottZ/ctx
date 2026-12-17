//go:build integration

// The pack mark is exactly six keys —
// pack_name, pack_uuid, pack_version, pack_id, pack_sha256,
// pack_manifest_sha256. Only those are stripped from a client's metadata; any
// other client key that merely starts with "pack_" (pack_size, pack_manager,
// package) is ordinary metadata and must survive EVERY writer: upsert,
// update (replace and metadata merge) and batch.
package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func packmarkMetadata(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) map[string]any {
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

func packmarkAssertMetadata(t *testing.T, label string, meta map[string]any) {
	t.Helper()
	for _, k := range []string{"pack_name", "pack_uuid", "pack_version", "pack_id", "pack_sha256", "pack_manifest_sha256"} {
		if v, ok := meta[k]; ok {
			t.Errorf("%s: mark key %q was stored as %v", label, k, v)
		}
	}
	for k, want := range map[string]any{
		"pack_size":    float64(42),
		"pack_manager": "npm",
		"package":      "not-a-mark",
		"note":         "kept",
	} {
		if meta[k] != want {
			t.Errorf("%s: client key %q = %v, want %v (full metadata %v)", label, k, meta[k], want, meta)
		}
	}
}

func packmarkClientMetadata() map[string]any {
	return map[string]any{
		"pack_name":            "forged-pack",
		"pack_uuid":            "019a0000-0000-7000-8000-0000000000f1",
		"pack_version":         float64(9),
		"pack_id":              "forged-id",
		"pack_sha256":          strings.Repeat("a", 64),
		"pack_manifest_sha256": strings.Repeat("b", 64),
		"pack_size":            float64(42),
		"pack_manager":         "npm",
		"package":              "not-a-mark",
		"note":                 "kept",
	}
}

func TestPackMarkKeysSix_Writers_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	scope := "private"

	t.Run("upsert", func(t *testing.T) {
		b, err := store.UpsertBlock(ctx, pool, "packmark-upsert", "packmark upsert", "upsert body", nil,
			packmarkClientMetadata(), scope, true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("upsert: %v", err)
		}
		packmarkAssertMetadata(t, "upsert", packmarkMetadata(t, ctx, pool, b.ID))
	})

	t.Run("update_replace", func(t *testing.T) {
		b, err := store.UpsertBlock(ctx, pool, "packmark-update", "packmark update", "update body", nil,
			nil, scope, true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		if _, _, err := store.UpdateBlock(ctx, pool, b.ID, store.UpdateBlockData{
			Metadata: packmarkClientMetadata(),
		}, []string{scope}); err != nil {
			t.Fatalf("update: %v", err)
		}
		packmarkAssertMetadata(t, "update", packmarkMetadata(t, ctx, pool, b.ID))
	})

	t.Run("update_metadata_merge", func(t *testing.T) {
		b, err := store.UpsertBlock(ctx, pool, "packmark-merge", "packmark merge", "merge body", nil,
			map[string]any{"note": "before"}, scope, true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		if _, _, err := store.UpdateBlock(ctx, pool, b.ID, store.UpdateBlockData{
			MetadataMerge: packmarkClientMetadata(),
		}, []string{scope}); err != nil {
			t.Fatalf("update metadata_merge: %v", err)
		}
		packmarkAssertMetadata(t, "update_metadata_merge", packmarkMetadata(t, ctx, pool, b.ID))
	})

	t.Run("batch_upsert", func(t *testing.T) {
		res, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{{
			Category: "packmark-batch", Title: "packmark batch", Content: "batch body",
			Metadata: packmarkClientMetadata(), Scope: scope, ScopeExplicit: true,
		}}, "", nil, nil)
		if err != nil {
			t.Fatalf("batch upsert: %v", err)
		}
		if len(res) != 1 || res[0].Block == nil {
			t.Fatalf("batch upsert returned %+v, want one written block", res)
		}
		packmarkAssertMetadata(t, "batch_upsert", packmarkMetadata(t, ctx, pool, res[0].Block.ID))
	})

	t.Run("batch_update", func(t *testing.T) {
		b, err := store.UpsertBlock(ctx, pool, "packmark-batch-upd", "packmark batch update", "batch update body", nil,
			nil, scope, true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		if _, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{{
			Update: &store.BatchUpdate{
				ID:          b.ID,
				Data:        store.UpdateBlockData{Metadata: packmarkClientMetadata()},
				WriteScopes: []string{scope},
			},
		}}, "", nil, nil); err != nil {
			t.Fatalf("batch update: %v", err)
		}
		packmarkAssertMetadata(t, "batch_update", packmarkMetadata(t, ctx, pool, b.ID))
	})
}
