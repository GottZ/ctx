//go:build integration

package dream

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardVerdictR3_C6_AWriteAnswerShowsTheBlockAsStored: a new text drops
// the LLM verdict's keys from the row (InvalidateEmbeddingTx); the answer of
// every write path shows the row as stored, without them — the upsert paths
// answered with the verdict their own statement had just read.
func TestGuardVerdictR3_C6_AWriteAnswerShowsTheBlockAsStored(t *testing.T) {
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	body := "ganz neuer Text"
	keys := []string{"guard_verdict", "guard_verdict_attempts", "guard_verdict_retry_at", "guard_verdict_deferred"}
	for name, write := range map[string]func(*pgxpool.Pool) (*store.Block, error){
		"UpsertBlock": func(p *pgxpool.Pool) (*store.Block, error) {
			return store.UpsertBlock(ctx, p, "learnings", "Messung Guard neu", body, nil, nil, "private", true, store.SensitivityWrite{}, "")
		},
		"UpsertBlocks": func(p *pgxpool.Pool) (*store.Block, error) {
			r, err := store.UpsertBlocks(ctx, p, []store.BatchUpsert{{Category: "learnings", Title: "Messung Guard neu", Content: body, Scope: "private", ScopeExplicit: true}}, "", set, nil)
			if err != nil || len(r) != 1 {
				return nil, err
			}
			return r[0].Block, nil
		},
		"UpsertBlockSupersedes": func(p *pgxpool.Pool) (*store.Block, error) {
			return store.UpsertBlockSupersedes(ctx, p, "learnings", "Messung Guard neu", body, nil, nil, "private", true, store.SensitivityWrite{}, "",
				store.SupersedesDeclaration{TargetID: gvOld, Types: set})
		},
		"UpdateBlock": func(p *pgxpool.Pool) (*store.Block, error) {
			b, _, err := store.UpdateBlock(ctx, p, gvNew, store.UpdateBlockData{Content: &body}, []string{"private"})
			return b, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			gvSeed(t, pool)
			gvSeam(t, gvLetter("E"))
			gvRun(t, pool)
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"guard_verdict_attempts": 3, "guard_verdict_deferred": "backend"}' WHERE id = $1::uuid`, gvNew); err != nil {
				t.Fatal(err)
			}
			b, err := write(pool)
			if err != nil || b == nil {
				t.Fatalf("write: %v %v", b, err)
			}
			var row int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM jsonb_object_keys((SELECT metadata FROM context_blocks WHERE id = $1::uuid)) k WHERE k = ANY($2::text[])`, gvNew, keys).Scan(&row); err != nil {
				t.Fatal(err)
			}
			if row != 0 {
				t.Fatalf("the row keeps %d verdict keys after a new text", row)
			}
			for _, k := range keys {
				if v, has := b.Metadata[k]; has {
					t.Errorf("the answer shows %s = %v, which the row no longer holds", k, v)
				}
			}
		})
	}
}
