package cold

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/rows"
	"github.com/GottZ/ctx/internal/store"
)

// archiveRow reads out of a row of a file what an erasure order goes by. It
// keeps nothing of the row.
func archiveRow(row *arcfile.Row) store.ArchiveRow {
	scopes, blocks, _ := row.Names()
	a := store.ArchiveRow{At: row.CreatedAt(), CallStart: row.CreatedAt(), Scopes: slices.Clone(scopes), Owners: slices.Clone(row.ScopeTenants), Blocks: slices.Clone(blocks)}
	var c struct {
		Blocks *json.RawMessage `json:"block_ids"`
		Decode json.RawMessage  `json:"decode"`
	}
	if rows.Exact(row.Columns, &c) != nil {
		return a // what cannot be read says of no row that it shows no block
	}
	a.NoBlocks = c.Blocks == nil
	var decode map[string]json.RawMessage
	if json.Unmarshal(c.Decode, &decode) == nil {
		if v, ok := decode[store.ArchiveCallStartKey]; ok && string(v) != "null" && json.Unmarshal(v, &a.CallStart) != nil {
			a.NoBlocks = false // no start to go by: no order by the start takes it
		}
	}
	a.CallStart = asStored(a.CallStart)
	return a
}

// asStored is t as the database has it, and the deletions there compare it: to
// the microsecond, a half to the even one.
func asStored(t time.Time) time.Time {
	r := t.Round(time.Microsecond) // a half goes up
	if t.Nanosecond()%1000 == 500 && r.Nanosecond()/1000%2 == 1 {
		r = r.Add(-time.Microsecond)
	}
	return r
}
