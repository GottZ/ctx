//go:build integration

package embedcache_test

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestEvictKeepsTheLastUsed: over its row cap the cache drops the entries
// that were used longest ago and keeps the newest. It dropped the newest: the
// size cap skipped maxRows rows in ascending order of use and deleted the
// rest.
func TestEvictKeepsTheLastUsed(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	vec := make([]float32, 1024)
	vec[0] = 1
	for i, name := range []string{"used now", "yesterday", "three days ago", "five days ago", "forty days ago"} {
		if _, err := pool.Exec(ctx, `INSERT INTO context_embed_cache (text_hash, model, embedding, text_preview, last_access)
		  VALUES ($1, 'evict-model', $2, $3, now() - make_interval(days => $4))`,
			[]byte{byte(i)}, pgvec.NewVector(vec), name, []int{0, 1, 3, 5, 40}[i]); err != nil {
			t.Fatal(err)
		}
	}
	left := func() []string {
		rows, err := pool.Query(ctx, `SELECT text_preview FROM context_embed_cache ORDER BY last_access DESC`)
		if err != nil {
			t.Fatal(err)
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	if n, err := embedcache.Evict(ctx, pool, 30, 2); err != nil || n != 3 {
		t.Fatalf("evicted %d (err %v), want the one past the TTL and the two over the cap", n, err)
	}
	if got := left(); !slices.Equal(got, []string{"used now", "yesterday"}) {
		t.Errorf("left %q, want the two used last", got)
	}
	if n, err := embedcache.Evict(ctx, pool, 30, 2); err != nil || n != 0 {
		t.Errorf("at the cap: evicted %d (err %v), want none", n, err)
	}
}
