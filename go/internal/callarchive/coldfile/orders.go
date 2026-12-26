package coldfile

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/rows"
	"github.com/GottZ/ctx/internal/store"
)

// Deletable is what an erasure order goes by in a row of a file.
type Deletable struct {
	at, callStart  time.Time
	scopes, owners []string // owners: when the file was written, "" for nobody
	blocks         []uuid.UUID
	noBlocks       bool
}

// DeletableOf reads it. It keeps nothing of row.
func DeletableOf(row *arcfile.Row) Deletable {
	d := view(row)
	d.scopes, d.owners, d.blocks = slices.Clone(d.scopes), slices.Clone(d.owners), slices.Clone(d.blocks)
	return d
}

func view(row *arcfile.Row) Deletable {
	scopes, blocks, unknown := row.Names()
	d := Deletable{at: row.CreatedAt(), callStart: row.CreatedAt(), scopes: scopes, owners: row.ScopeTenants,
		blocks: blocks, noBlocks: len(blocks) == 0 && !unknown}
	if !d.noBlocks {
		return d // the start of the call says nothing about it
	}
	var c struct {
		Decode json.RawMessage `json:"decode"`
	}
	var decode map[string]json.RawMessage
	if rows.Exact(row.Columns, &c) == nil && json.Unmarshal(c.Decode, &decode) == nil {
		if v, ok := decode[store.ArchiveCallStartKey]; ok && string(v) != "null" && json.Unmarshal(v, &d.callStart) != nil {
			d.noBlocks = false // no start to go by: no order by the start takes it
		}
	}
	return d
}

// scopeOrder is an erasure order that does not go by blocks.
type scopeOrder struct {
	Covers string
	Scopes []string
	Tenant string // "": whoever owned the scopes
	AsOf   time.Time
}

// takes says whether the deletion that wrote o took d.
func (o *scopeOrder) takes(d *Deletable) bool {
	if o.Covers == "scopes" && d.at.After(o.AsOf) || o.Covers != "scopes" && (!d.noBlocks || d.callStart.After(o.AsOf)) {
		return false
	}
	for i, s := range d.scopes {
		if slices.Contains(o.Scopes, s) && (o.Tenant == "" || i < len(d.owners) && cmp.Or(d.owners[i], o.Tenant) == o.Tenant) {
			return true
		}
	}
	return false
}

// Orders are the erasure orders that wait for a file (migration 216, "THE
// ORDERS"): the file still holds the rows they name, which are deleted.
type Orders struct {
	blocks map[uuid.UUID]bool // of those the file shows
	scopes []scopeOrder
}

// OrdersOf reads the orders for the file of the archive id. Orders and their
// targets are never taken back, so a row they name is deleted for good.
func OrdersOf(ctx context.Context, tx pgx.Tx, id string) (*Orders, error) {
	const open = ` FROM context_call_archive_erasure_targets g JOIN context_call_archive_erasures e ON e.id = g.erasure_id`
	o := &Orders{blocks: map[uuid.UUID]bool{}}
	// An order can name many more blocks than the file has.
	found, err := tx.Query(ctx, `SELECT DISTINCT u.id`+open+` CROSS JOIN LATERAL unnest(e.block_ids) AS u(id)
	  WHERE g.archive_id = $1::uuid AND g.applied_at IS NULL AND e.covers = 'blocks'
	    AND u.id IN (SELECT unnest(c.block_ids) FROM context_call_archive_cold c WHERE c.id = $1::uuid)`, id)
	if err != nil {
		return nil, fmt.Errorf("call archive: the orders of the file: %w", err)
	}
	var block uuid.UUID
	if _, err := pgx.ForEachRow(found, []any{&block}, func() error { o.blocks[block] = true; return nil }); err != nil {
		return nil, fmt.Errorf("call archive: the orders of the file: %w", err)
	}
	if found, err = tx.Query(ctx, `SELECT e.covers, e.scopes, coalesce(e.tenant_id::text, ''), e.as_of`+open+`
	  WHERE g.archive_id = $1::uuid AND g.applied_at IS NULL AND e.covers <> 'blocks'`, id); err != nil {
		return nil, fmt.Errorf("call archive: the orders of the file: %w", err)
	}
	if o.scopes, err = pgx.CollectRows(found, pgx.RowToStructByPos[scopeOrder]); err != nil {
		return nil, fmt.Errorf("call archive: the orders of the file: %w", err)
	}
	return o, nil
}

// Names says whether an order names d.
func (o *Orders) Names(d Deletable) bool {
	return slices.ContainsFunc(d.blocks, func(b uuid.UUID) bool { return o.blocks[b] }) ||
		slices.ContainsFunc(o.scopes, func(s scopeOrder) bool { return s.takes(&d) })
}

// Deleted says whether an order names row.
func (o *Orders) Deleted(row *arcfile.Row) bool {
	return len(o.blocks)+len(o.scopes) > 0 && o.Names(view(row))
}
