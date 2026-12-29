//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestAKeyThatOnlyBeginsLikeTheGuardsIsTheCallers (review of #538): the guard's
// keys begin with "guard_", and every write keeps the stored ones. The prefix
// stands twice, in Go (guardKeyPrefix) and in SQL (guardVerdictSQL). With the
// SQL one shorter, a caller's own key such as "guardrail" would count as the
// guard's there: no later write could change it or drop it.
func TestAKeyThatOnlyBeginsLikeTheGuardsIsTheCallers(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	upsert := func(content string, meta map[string]any) string {
		t.Helper()
		b, err := store.UpsertBlock(ctx, pool, "learnings", "guard prefix", content, nil, meta, "private", true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatal(err)
		}
		return b.ID
	}
	want := func(when, id string, value any) {
		t.Helper()
		var raw []byte
		if err := pool.QueryRow(ctx, `SELECT metadata FROM context_blocks WHERE id = $1::uuid`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		if m["guardrail"] != value {
			t.Errorf("%s: guardrail = %v, want %v (metadata %s)", when, m["guardrail"], value, raw)
		}
	}
	id := upsert("one", map[string]any{"guardrail": "a"})
	want("the first write", id, "a")
	upsert("two", map[string]any{"guardrail": "b"})
	want("another content", id, "b")
	upsert("two", map[string]any{"guardrail": "c"})
	want("the same content again", id, "c")
	meta := map[string]any{"guardrail": "d"}
	if _, _, err := store.UpdateBlock(ctx, pool, id, store.UpdateBlockData{Metadata: meta}, []string{"private"}); err != nil {
		t.Fatal(err)
	}
	want("an update of the metadata", id, "d")
	upsert("three", nil)
	want("another content without the key", id, nil)
}
