package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestOrdersTaking: what each kind of order takes of a row, and what it does not:
// by the time, by the owner, by the block. That the deletions take the same in
// the table is TestApplyTakesWhatTheTableLost (internal/callarchive/cold).
func TestOrdersTaking(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	x, y, z := uuid.New(), uuid.New(), uuid.New()
	owned := ArchiveRow{At: at, CallStart: at.Add(-time.Minute), Scopes: []string{"x", "y"}, Owners: []string{"t1", ""}, NoBlocks: true}
	shows := ArchiveRow{At: at, CallStart: at.Add(-time.Minute), Scopes: []string{"x"}, Owners: []string{"t1"}, Blocks: []uuid.UUID{x, y, x}}
	for i, c := range []struct {
		row  ArchiveRow
		o    ArchiveOrder
		want bool
	}{
		{owned, ArchiveOrder{Covers: "scopes", Scopes: []string{"x"}, AsOf: at}, true},
		{owned, ArchiveOrder{Covers: "scopes", Scopes: []string{"x"}, AsOf: at.Add(-time.Microsecond)}, false},
		{writtenAt(owned, at), ArchiveOrder{Covers: "scopes", Scopes: []string{"x"}, AsOf: at}, true},
		{writtenAt(owned, at.Add(time.Millisecond)), ArchiveOrder{Covers: "scopes", Scopes: []string{"x"}, AsOf: at}, false}, // began before, written after
		{owned, ArchiveOrder{Covers: "scopes", Scopes: []string{"x"}, Tenant: "t1", AsOf: at}, true},
		{owned, ArchiveOrder{Covers: "scopes", Scopes: []string{"x"}, Tenant: "t2", AsOf: at}, false},
		{owned, ArchiveOrder{Covers: "scopes", Scopes: []string{"y"}, Tenant: "t2", AsOf: at}, true},
		{owned, ArchiveOrder{Covers: "scopes", Scopes: []string{"z"}, AsOf: at}, false},
		{ArchiveRow{At: at, Scopes: []string{"x"}}, ArchiveOrder{Covers: "scopes", Scopes: []string{"x"}, Tenant: "t2", AsOf: at}, true},
		{shows, ArchiveOrder{Covers: "scopes", Scopes: []string{"x"}, AsOf: at}, true},
		{owned, ArchiveOrder{Covers: "scopes_without_blocks", Scopes: []string{"x"}, AsOf: at.Add(-time.Minute)}, true},
		{owned, ArchiveOrder{Covers: "scopes_without_blocks", Scopes: []string{"x"}, AsOf: at.Add(-time.Minute - time.Microsecond)}, false},
		{owned, ArchiveOrder{Covers: "scopes_without_blocks", Scopes: []string{"x"}, Tenant: "t2", AsOf: at}, false},
		{shows, ArchiveOrder{Covers: "scopes_without_blocks", Scopes: []string{"x"}, AsOf: at}, false},
		{owned, ArchiveOrder{Covers: "blocks", Scopes: []string{"x"}, AsOf: at}, false},
	} {
		o := ArchiveOrders{List: []ArchiveOrder{c.o}}
		if got := len(o.Taking(c.row)) == 1; got != c.want {
			t.Errorf("%d: %+v takes %+v: %v", i, c.o, c.row, got)
		}
	}
	// Every order that takes a row is named, each once.
	o := ArchiveOrders{List: []ArchiveOrder{{Covers: "blocks"}, {Covers: "blocks"}, {Covers: "scopes", Scopes: []string{"x"}, AsOf: at}, {Covers: "blocks"}},
		byBlock: map[uuid.UUID][]int{x: {0, 1}, y: {0}, z: {3}}}
	got := o.Taking(shows)
	slices.Sort(got)
	if fmt.Sprint(got) != "[0 1 2]" {
		t.Errorf("taken by %v, want 0, 1 and 2", got)
	}
}

func writtenAt(r ArchiveRow, at time.Time) ArchiveRow {
	r.Written = at
	return r
}
