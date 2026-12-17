//go:build integration

// Migration 202: the register's serving pointer and the cluster centroids move
// with the vector space, in the swap transactions.
//
//   - a confirm points the register at to_model and empties
//     graph_cluster_centroid (every centroid is a mean of the old space's
//     vectors); a rollback points it back at from_model and empties it again;
//   - a migration row that never swapped (aborted, with a from_model nobody
//     checked) does not move the pointer: ServingModel answers the pointer,
//     where the derivation from the newest row answered that from_model;
//
// Migration 202 itself: migration202_integration_test.go.
//
// The centroid rows are written by statement: the production writer
// (overview.BuildCentroids) needs a whole overview rebuild, and the swap only
// deletes the table's rows, whoever wrote them.
package events

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

func seedCentroid(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`WITH t AS (INSERT INTO graph_cluster_topic (scope) VALUES ('shared') RETURNING topic_id)
		 INSERT INTO graph_cluster_centroid (topic_id, scope, cluster_id, centroid, member_n, embedded_n, member_hash)
		 SELECT t.topic_id, 'shared', uuidv7(), ('[' || array_to_string(array_fill(0.03::real, ARRAY[1024]), ',') || ']')::halfvec(1024),
		        3, 3, '\x00'::bytea FROM t`); err != nil {
		t.Fatalf("seed centroid: %v", err)
	}
}

func centroidCount(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*)::int FROM graph_cluster_centroid`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func servingOf(t *testing.T, pool *pgxpool.Pool) (string, bool) {
	t.Helper()
	m, ok, err := embedmigration.ServingModel(context.Background(), pool)
	if err != nil {
		t.Fatal(err)
	}
	return m, ok
}

func TestEmbedCutoverServingPointerAndCentroids(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	defer resetCutoverFixture(t, pool)

	migID := seedConfirmReady(t, pool, 0)
	seedCentroid(t, pool)
	if p := pointerOf(t, pool); p != "" {
		t.Fatalf("fixture: pointer %q before the first confirm, want none", p)
	}

	if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if p := pointerOf(t, pool); p != migToModel {
		t.Errorf("pointer after the confirm = %q, want %q", p, migToModel)
	}
	if n := centroidCount(t, pool); n != 0 {
		t.Errorf("centroids after the confirm = %d, want 0 (means of the old space)", n)
	}

	seedCentroid(t, pool)
	if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "serving pointer test"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if p := pointerOf(t, pool); p != migFromModel {
		t.Errorf("pointer after the rollback = %q, want %q", p, migFromModel)
	}
	if n := centroidCount(t, pool); n != 0 {
		t.Errorf("centroids after the rollback = %d, want 0 (means of the space it leaves)", n)
	}

	// A migration that never swapped names a from_model nobody checked: the
	// pointer stays, the derivation from the newest row would have moved.
	if _, err := pool.Exec(ctx, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims)
		VALUES ('test-embed-other', 'test', 1024, 1024) ON CONFLICT (model_key) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status)
		VALUES ('test-embed-other', $1, 'embed-a', 'aborted')`, migToModel); err != nil {
		t.Fatal(err)
	}
	if m, ok := servingOf(t, pool); !ok || m != migFromModel {
		t.Errorf("ServingModel after an aborted migration from another model = %q (known %v), want the pointer %q", m, ok, migFromModel)
	}
}
