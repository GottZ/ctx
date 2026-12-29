//go:build integration

package digest

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestMapsAmongKnowsAMapByItsRow (#525): a block is a scope's topic map while
// it is live and has the category, the title and the scope a run writes one
// under. Moved, renamed, filed elsewhere or archived it is none.
func TestMapsAmongKnowsAMapByItsRow(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	var ids []string
	want := map[string]string{} // id → what was done to the one that is no map
	for scope, change := range map[string]string{
		"kept":     ``,
		"moved":    `scope = 'elsewhere'`,
		"renamed":  `title = 'my map'`,
		"refiled":  `category = 'notes'`,
		"archived": `is_archived = true`,
	} {
		b, err := store.UpsertBlock(ctx, pool, "index", "topic-map-"+scope, "map", nil, nil, scope, true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatal(err)
		}
		if change != "" {
			want[b.ID] = change
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET `+change+` WHERE id = $1`, b.ID); err != nil {
				t.Fatal(err)
			}
		}
		ids = append(ids, b.ID)
	}
	maps, err := MapsAmong(ctx, pool, ids)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if change, changed := want[id]; maps[id] == changed {
			t.Errorf("a map after %q: MapsAmong answers %v", change, maps[id])
		}
	}
	if len(maps) != 1 {
		t.Errorf("%d maps among %d blocks, want 1", len(maps), len(ids))
	}
}
