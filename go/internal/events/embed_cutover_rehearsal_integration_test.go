//go:build integration

// Issue #666, points 3 and 4, from the rehearsal of a model switch on a copy
// of a production store (2026-12-17):
//
//   - post_watermark_pending counted 8 283 blocks the backfill never embeds
//     (checkpoint, insight, system-meta: embed_excluded). It counts the
//     blocks the backfill embeds.
//
//   - the confirm and the rollback empty graph_cluster_centroid and nothing
//     rebuilt the centroids before the next overview rebuild. Their answers
//     carry the count and name overview-rebuild-start as the next step.
//
//     go test -tags=integration ./internal/events/ -run TestConfirmAndRollbackNameWhatIsLeft -count=1 -v
package events

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestConfirmAndRollbackNameWhatIsLeft(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	defer resetCutoverFixture(t, pool)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM graph_cluster_centroid`) })

	migID := seedConfirmReady(t, pool, 0)
	seedBothSpaces(t, pool, "migrated", 2*time.Hour, verifyUnitVec(1), verifyUnitVec(2), migToModel)
	// Through the production write path: a block the backfill embeds, and
	// two of the shipped types it never embeds.
	for _, b := range []struct{ title, typ string }{
		{"pending knowledge", ""}, {"a checkpoint", "checkpoint"}, {"a system meta", "system-meta"},
	} {
		if _, err := store.UpsertBlock(ctx, pool, "learnings", b.title, "body of "+b.title, nil, nil, "shared", true, store.SensitivityWrite{}, b.typ); err != nil {
			t.Fatalf("upsert %s: %v", b.title, err)
		}
	}
	var excluded, embeddable int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE embed_excluded)::int, count(*) FILTER (WHERE NOT embed_excluded)::int
		FROM context_blocks WHERE embedding IS NULL AND NOT is_archived`).Scan(&excluded, &embeddable); err != nil {
		t.Fatal(err)
	}
	if excluded != 2 || embeddable != 1 {
		t.Fatalf("fixture: %d never-embedded and %d embeddable blocks without a vector, want 2 and 1", excluded, embeddable)
	}
	seedCentroid(t, pool)
	seedCentroid(t, pool)

	res, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if res.PostWatermarkPending != 1 {
		t.Errorf("post_watermark_pending = %d, want 1: the block the backfill embeds, not the two of never-embedded types", res.PostWatermarkPending)
	}
	if res.CentroidsCleared != 2 || len(res.NextSteps) != 1 || !strings.Contains(res.NextSteps[0], "overview-rebuild-start") {
		t.Errorf("confirm: centroids_cleared %d, next_steps %q; want 2 and the overview rebuild", res.CentroidsCleared, res.NextSteps)
	}

	seedCentroid(t, pool)
	rb, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "issue 666")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if rb.CentroidsCleared != 1 || len(rb.NextSteps) != 1 || !strings.Contains(rb.NextSteps[0], "overview-rebuild-start") {
		t.Errorf("rollback: centroids_cleared %d, next_steps %q; want 1 and the overview rebuild", rb.CentroidsCleared, rb.NextSteps)
	}

	// Without centroids there is nothing to rebuild and nothing to name.
	resetCutoverFixture(t, pool)
	migID = seedConfirmReady(t, pool, 0)
	res, err = ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
	if err != nil {
		t.Fatalf("second confirm: %v", err)
	}
	if res.CentroidsCleared != 0 || res.NextSteps != nil {
		t.Errorf("confirm without centroids: centroids_cleared %d, next_steps %q; want 0 and none", res.CentroidsCleared, res.NextSteps)
	}
	if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "test baseline restore"); err != nil {
		t.Fatalf("baseline rollback: %v", err)
	}
}

// TestRollbackAndCleanupTakeOnlyTheNewestConfirmedMigration (review of issue
// #666): the _old anchor belongs to the newest confirmed migration. A
// rollback of an older confirmed one would put that anchor into the serving
// column under the older one's model names, a cleanup of it would drop the
// anchor; both are refused before any write, whether the id was given or
// defaulted.
func TestRollbackAndCleanupTakeOnlyTheNewestConfirmedMigration(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }

	older := seedConfirmReady(t, pool, 0)
	if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), older); err != nil {
		t.Fatalf("confirm older: %v", err)
	}
	if err := CleanupEmbedMigration(ctx, pool, older); err != nil {
		t.Fatalf("cleanup older: %v", err)
	}
	// The next migration, confirmed: its anchor stands.
	ensureNextIndexes(t, pool)
	if _, err := pool.Exec(ctx, `DELETE FROM context_backends`); err != nil {
		t.Fatal(err)
	}
	seedCutoverBackend(t, pool, cutoverBackendName, flippableModelMap())
	newer := seedMigrationRow(t, pool, "verifying")
	stampGreenReport(t, pool, newer, 0)
	if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), newer); err != nil {
		t.Fatalf("confirm newer: %v", err)
	}
	if got, err := NewestConfirmedMigration(ctx, pool); err != nil || got != newer {
		t.Fatalf("newest confirmed = %q, %v; want %s", got, err, newer)
	}

	if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), older, "the older one"); !errors.Is(err, ErrCutoverNotNewestConfirmed) {
		t.Errorf("rollback of the older confirmed migration: %v; want ErrCutoverNotNewestConfirmed", err)
	}
	if err := CleanupEmbedMigration(ctx, pool, older); !errors.Is(err, ErrCutoverNotNewestConfirmed) {
		t.Errorf("cleanup of the older confirmed migration: %v; want ErrCutoverNotNewestConfirmed", err)
	}
	if st := readMigrationRow(t, pool, older); st.Status != "done" {
		t.Errorf("older migration after the refusals: %s, want done", st.Status)
	}
	if !columnExistsT(t, pool, "embedding_old") {
		t.Error("embedding_old is gone after the refusals: the newer migration's anchor was dropped")
	}
	if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), newer, "the newer one"); err != nil {
		t.Fatalf("rollback of the newest confirmed migration: %v", err)
	}
}
