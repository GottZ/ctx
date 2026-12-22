//go:build integration

package events

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestRootMapLeftAloneWhenOnlyItsTimesMove (issue #369): every rebuild computes
// the partition anew and stamps it, and the map's head prints that time, so a
// rebuild that changed no cluster wrote the map all the same. The map now
// stays, and names the rebuild that last changed it.
//
// The map under test is rendered from a partition stamped six hours ago, the
// default interval; the rebuild after it moves nothing but the stamps.
func TestRootMapLeftAloneWhenOnlyItsTimesMove(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	bt := backgroundTenant{scope: "private", owned: []string{"private"}}
	ids := seedTriangle(t, pool, "private", 70)
	s := stampScheduler(t, pool, wdConfig())
	read := func(what string) mapRow {
		t.Helper()
		m, ok := readMap(t, pool, "private")
		if !ok {
			t.Fatalf("no root map %s", what)
		}
		return m
	}
	stamp := func() (at time.Time) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT computed_at FROM graph_overview_meta WHERE scope = 'private'`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	minute := func(at time.Time) string { return at.UTC().Format("2006-01-02T15:04Z") }

	s.rebuildOverviewOnce(ctx, bt) // creates the map, which is one block more for the next one
	if _, err := pool.Exec(ctx, `UPDATE graph_overview_meta SET computed_at = computed_at - interval '6 hours', last_attempt_at = last_attempt_at - interval '6 hours'`); err != nil {
		t.Fatal(err)
	}
	s.renderRootMap(ctx, bt)
	first, built := read("of the earlier partition"), stamp()
	if !strings.Contains(first.content, minute(built)) {
		t.Fatalf("the map does not name the earlier partition (%s):\n%s", minute(built), first.content)
	}

	s.rebuildOverviewOnce(ctx, bt)
	if at := stamp(); at.Sub(built) < 5*time.Hour {
		t.Fatalf("the rebuild did not stamp the partition anew (%s after %s), nothing is measured", at, built)
	}
	second := read("after the second rebuild")
	if !second.updatedAt.Equal(first.updatedAt) || second.content != first.content {
		t.Errorf("a rebuild that changed no cluster wrote the map (updated_at %v → %v):\n--- 1 ---\n%s\n--- 2 ---\n%s",
			first.updatedAt, second.updatedAt, first.content, second.content)
	}

	// A type set by hand is not the map's to change: its text stands.
	retype := func(source string) (at time.Time) {
		t.Helper()
		if err := pool.QueryRow(ctx, `UPDATE context_blocks SET type_name = 'knowledge', type_source = $2 WHERE id = $1::uuid RETURNING updated_at`, second.id, source).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	retyped := retype("manual")
	s.renderRootMap(ctx, bt)
	if m := read("after the retyping by hand"); !m.updatedAt.Equal(retyped) || m.typeName != "knowledge" {
		t.Errorf("a map retyped by hand was written (updated_at %v → %v, type %q)", retyped, m.updatedAt, m.typeName)
	}
	// A map whose classification failed is written again although its text would
	// stand: the hook that takes it out of retrieval runs on a write only.
	retype("auto")
	s.renderRootMap(ctx, bt)
	if m := read("after the retyping"); m.typeName != "system-meta" {
		t.Errorf("the map stays of type %q, want it written and classified again", m.typeName)
	}

	// A changed cluster is written, with the time of its rebuild.
	grown := wdID(73)
	stampBlock(t, pool, grown, "private", "wd-private-grown")
	wdLink(t, pool, ids[0], grown)
	wdLink(t, pool, ids[1], grown)
	s.rebuildOverviewOnce(ctx, bt)
	if m, at := read("after the corpus grew"), stamp(); m.content == first.content || !strings.Contains(m.content, minute(at)) {
		t.Errorf("the grown cluster is not in the map, or not under its rebuild (%s):\n%s", minute(at), m.content)
	}
}
