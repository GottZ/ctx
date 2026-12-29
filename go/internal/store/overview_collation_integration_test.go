//go:build integration

package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestRootMapReadsOrderScopesByBytes (#525): the reads behind the root
// map order scope names by their bytes, whatever collation the database has.
// The map's text shows that order (the scope mix of a cluster, the stale
// scopes) or what the first scope of a tie carries (modularity and
// resolution), so in the database's collation the same partitions rendered
// other bytes on the production image than on the CI image.
func TestRootMapReadsOrderScopesByBytes(t *testing.T) {
	pool := testdb.SetupTestDBLinguistic(t)
	ctx := context.Background()
	scopes := []string{"alpha", "Zeta", "a-b", "ab"}
	want := slices.Sorted(slices.Values(scopes)) // Go sorts by bytes
	for i, s := range scopes {
		rmNode(t, pool, rmClusterX, s, 10+i)
	}

	ov, err := store.GraphOverview(ctx, pool, store.OverviewParams{MinClusterSize: 1, NodeLimit: 10}, scopes)
	if err != nil {
		t.Fatalf("GraphOverview: %v", err)
	}
	if len(ov.Nodes) != 1 || !slices.Equal(ov.Nodes[0].ScopeMix, want) {
		t.Errorf("scope mix of the cluster: %+v, want %q", ov.Nodes, want)
	}

	// The four partitions were built at one time; the first scope by bytes
	// gives the modularity and the resolution of the map.
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	for _, s := range scopes {
		i := float64(slices.Index(want, s))
		rmMeta(t, pool, s, &at, 1, 10, 10, nil, 0.25*(i+1), i+1)
	}
	m, err := store.OverviewMeta(ctx, pool, scopes)
	if err != nil {
		t.Fatalf("OverviewMeta: %v", err)
	}
	if m.Modularity != 0.25 || m.Resolution != 1 {
		t.Errorf("modularity %v, resolution %v: not those of %q, the first scope by bytes", m.Modularity, m.Resolution, want[0])
	}

	// Their clusters are gone: all four are stale, listed by bytes.
	if _, err := pool.Exec(ctx, `DELETE FROM graph_cluster_node`); err != nil {
		t.Fatal(err)
	}
	if m, err = store.OverviewMeta(ctx, pool, scopes); err != nil {
		t.Fatalf("OverviewMeta: %v", err)
	}
	if !slices.Equal(m.StaleScopes, want) {
		t.Errorf("stale scopes %q, want %q", m.StaleScopes, want)
	}
}
