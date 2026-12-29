//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGraphReadIsBookedPastItsRequest: a graph read that has succeeded books
// its row also when its request ends before the row is written, because its
// client left or its answer ran out of time. All three functions of the four
// graph routes, called with a context that has ended.
func TestGraphReadIsBookedPastItsRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	key, _, err := store.CreateApiKey(context.Background(), pool, "graph-booking", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	ended, end := context.WithCancel(context.Background())
	end()
	for action, book := range map[string]func(*pgxpool.Pool, string) error{
		"graph":          func(p *pgxpool.Pool, k string) error { return store.LogGraphAccess(ended, p, k, "", 0, 5, 3, 1) },
		"graph-overview": func(p *pgxpool.Pool, k string) error { return store.LogGraphOverviewAccess(ended, p, k, 3, 1) },
		"graph-cluster":  func(p *pgxpool.Pool, k string) error { return store.LogGraphClusterAccess(ended, p, k, 3, 1) },
	} {
		if err := book(pool, key.ID); err != nil {
			t.Errorf("%s: %v", action, err)
		}
		var rows, whole int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*)::int, count(*) FILTER (WHERE l.block_id IS NULL AND l.principal_id = k.principal_id
			                                          AND 3 IN ((l.metadata->>'node_count')::int, (l.metadata->>'member_count')::int))::int
			   FROM context_access_log l JOIN context_api_keys k ON k.id = l.api_key_id
			  WHERE l.action = $1 AND k.id = $2::uuid`, action, key.ID).Scan(&rows, &whole); err != nil {
			t.Fatal(err)
		}
		if rows != 1 || whole != 1 {
			t.Errorf("%s: %d rows of the read, %d of them whole, want 1", action, rows, whole)
		}
	}
}
