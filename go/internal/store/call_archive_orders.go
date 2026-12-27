package store

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// The erasure orders of a file, asked row by row (call_archive_erasure.go has
// the deletions that write them). A DELETE does not reach a file, so whoever has
// a row of one asks here which orders take it: a drop, for the rows that the
// table lacks; a rewrite, for every row. There is one function per kind of
// order, and each says in Go what the deletion's SQL says of the table.

// The kinds of an order (context_call_archive_erasures.covers).
const (
	coversBlocks              = "blocks"
	coversScopes              = "scopes"
	coversScopesWithoutBlocks = "scopes_without_blocks"
)

// ArchiveRow is what an order goes by in a row of a file.
type ArchiveRow struct {
	At time.Time // created_at
	// Written is when the row was written, by its id (uuidv7, to the millisecond, never
	// late); zero: the id does not say. A call that takes minutes, or a row that waited
	// for a lock, is written long after At.
	Written time.Time
	// CallStart is when its call began (archiveCallStart).
	CallStart time.Time
	Scopes    []string
	// Owners had the scopes when the file was written, in their order; "": nobody.
	Owners []string
	Blocks []uuid.UUID
	// NoBlocks: block_ids is NULL, and it is known when the call began.
	NoBlocks bool
}

// ArchiveOrder is one order that waits for a file.
type ArchiveOrder struct {
	ID     string
	Covers string
	Scopes []string
	Tenant string // "": whoever owned the scopes
	AsOf   time.Time
}

// takesScopes is pruneCallArchiveSQL and clearCallArchiveSQL: a row that names a
// scope of the order. In the table the scope had to be the tenant's still; in a
// file it had to be the tenant's, or nobody's, when the file was written. AsOf
// stands for what the pass has seen in the table: a row that was written later was not
// there, whenever its call began. (A file that the order named when it was given has no
// such row. One that is adopted can, and the order then is one that was given a time.)
func (o *ArchiveOrder) takesScopes(r ArchiveRow) bool {
	return !r.At.After(o.AsOf) && !r.Written.After(o.AsOf) && o.names(r)
}

// takesScopesWithoutBlocks is purgeCallArchiveSQL for a whole scope: a row that
// names it and shows no block, of a call that began up to AsOf. Rows that show a
// block which is gone are taken in the table and not in a file
// (call_archive_erasure.go says why).
func (o *ArchiveOrder) takesScopesWithoutBlocks(r ArchiveRow) bool {
	return r.NoBlocks && !r.CallStart.After(o.AsOf) && o.names(r)
}

func (o *ArchiveOrder) names(r ArchiveRow) bool {
	for i, s := range r.Scopes {
		owner := "" // the index of the file counts a scope without one as nobody's too
		if i < len(r.Owners) {
			owner = r.Owners[i]
		}
		if slices.Contains(o.Scopes, s) && (o.Tenant == "" || owner == "" || owner == o.Tenant) {
			return true
		}
	}
	return false
}

// ArchiveOrders are the orders that wait for one file.
type ArchiveOrders struct {
	List []ArchiveOrder
	// byBlock are the orders over blocks, by place in List, for each block that
	// was asked about.
	byBlock map[uuid.UUID][]int
}

// takesBlocks is archiveOfBlocksSQL: a row that shows one of the blocks of an
// order, whatever scopes it names. It returns the places of those orders.
func (o *ArchiveOrders) takesBlocks(r ArchiveRow) (taking []int) {
	for _, b := range r.Blocks {
		for _, i := range o.byBlock[b] {
			if !slices.Contains(taking, i) {
				taking = append(taking, i)
			}
		}
	}
	return taking
}

// Taking returns the places in List of the orders that take r; none: no order
// names it, and nothing may take it out of the file.
func (o *ArchiveOrders) Taking(r ArchiveRow) []int {
	taking := o.takesBlocks(r)
	for i := range o.List {
		order := &o.List[i]
		if order.Covers == coversScopes && order.takesScopes(r) || order.Covers == coversScopesWithoutBlocks && order.takesScopesWithoutBlocks(r) {
			taking = append(taking, i)
		}
	}
	return taking
}

// openOrders are the orders for generation $2 of the file $1: those that wait, and
// those that a later generation was written for, which are in that one and not in
// this. The first ones have an index of their own. For the others the table is asked
// only when the catalog has a later generation, which one statement sees together
// with the orders that made it.
const openOrders = `(
    SELECT erasure_id, false AS applied FROM context_call_archive_erasure_targets WHERE archive_id = $1::uuid AND applied_at IS NULL
    UNION ALL
    SELECT erasure_id, true FROM context_call_archive_erasure_targets WHERE archive_id = $1::uuid AND applied_generation > $2
       AND (SELECT c.generation FROM context_call_archive_cold c WHERE c.id = $1::uuid) > $2
  ) g JOIN context_call_archive_erasures e ON e.id = g.erasure_id`

// OpenArchiveOrders reads the orders for the file that is this generation of the
// archive: every row of it that is deleted is one that they take. Who works on
// the current generation gets the orders that wait. Who still has an older one, or
// a copy of it, gets those applied since as well: its rows are still in there.
//
// An order can name many more blocks than the file shows. Of those that wait only
// the blocks are read that the catalog lists for the file. That list is the one of
// the current generation, and has no block any more that went with an applied order;
// of those orders every block is read. Orders and their targets are never taken
// back or changed, so what they name now they name for good.
func OpenArchiveOrders(ctx context.Context, q pgxdb.Querier, archive string, generation int) (*ArchiveOrders, error) {
	return readArchiveOrders(ctx, q, openOrders, `g.applied OR u.id IN (SELECT unnest(c.block_ids) FROM context_call_archive_cold c WHERE c.id = $1::uuid)`, archive, generation)
}

// ArchiveOrdersSince reads the orders that were given after since, for rows of a
// file that no order can name because the catalog never had it as published. The file
// was read from the table by since, so the rows that such an order takes were there for
// it to delete. An older one says nothing of them, whatever its words are: they were in
// the table after it, or it ran while they were read. The same goes for one that was
// given now and names a time before since, which is a deletion that is run again: the
// first run left these rows. (An order over rows without blocks always names the time
// its purge counted at, and the rows go after that.) blocks are those that the rows show.
func ArchiveOrdersSince(ctx context.Context, q pgxdb.Querier, since time.Time, blocks []uuid.UUID) (*ArchiveOrders, error) {
	return readArchiveOrders(ctx, q, `(SELECT * FROM context_call_archive_erasures WHERE created_at > $1 AND (as_of > $1 OR covers = 'scopes_without_blocks')
	  AND (covers <> 'blocks' OR block_ids && $2::uuid[])) e`, `u.id = ANY($2::uuid[])`, since, blocks)
}

// readArchiveOrders reads the orders e of from, and of the blocks u that they name
// those of which which is true. Both have the same args.
func readArchiveOrders(ctx context.Context, q pgxdb.Querier, from, which string, args ...any) (*ArchiveOrders, error) {
	o := &ArchiveOrders{byBlock: map[uuid.UUID][]int{}}
	found, err := q.Query(ctx, `SELECT e.id::text, e.covers, coalesce(e.scopes, '{}'), coalesce(e.tenant_id::text, ''), e.as_of FROM `+from+`
	 ORDER BY e.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: the orders of a file: %w", err)
	}
	if o.List, err = pgx.CollectRows(found, pgx.RowToStructByPos[ArchiveOrder]); err != nil {
		return nil, fmt.Errorf("store: the orders of a file: %w", err)
	}
	at := map[string]int{}
	for i, order := range o.List {
		if order.Covers != coversBlocks && order.Covers != coversScopes && order.Covers != coversScopesWithoutBlocks {
			return nil, fmt.Errorf("store: the order %s covers %q, which this release does not know", order.ID, order.Covers)
		}
		at[order.ID] = i
	}
	if len(o.List) == 0 {
		return o, nil
	}
	if found, err = q.Query(ctx, `SELECT e.id::text, u.id FROM `+from+` CROSS JOIN LATERAL (SELECT DISTINCT b.id FROM unnest(e.block_ids) AS b(id)) u
	 WHERE e.covers = 'blocks' AND (`+which+`)`, args...); err != nil {
		return nil, fmt.Errorf("store: the blocks of a file's orders: %w", err)
	}
	var id string
	var block uuid.UUID
	if _, err := pgx.ForEachRow(found, []any{&id, &block}, func() error {
		if i, known := at[id]; known { // else it came between the two statements
			o.byBlock[block] = append(o.byBlock[block], i)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("store: the blocks of a file's orders: %w", err)
	}
	return o, nil
}

// OfflineFile is a file that an operator has put where ctx cannot read it.
type OfflineFile struct {
	ID         string `json:"id"`
	State      string `json:"state"` // of the archive: packed or cold
	Generation int    `json:"generation"`
	File       string `json:"file"`
	SHA256     string `json:"sha256"`
	Note       string `json:"note"`
	OrdersOpen int64  `json:"orders_open"`
}

// SetArchiveFilesOffline enters the file of the archive, or with archive empty
// the files of the UTC day, as offline with a note, in every place that has its
// current generation. None: there is no such file.
func SetArchiveFilesOffline(ctx context.Context, q pgxdb.Querier, archive string, day *time.Time, note string) ([]OfflineFile, error) {
	found, err := q.Query(ctx, `UPDATE context_call_archive_copies p SET state = 'offline', note = $3
	  FROM context_call_archive_cold c
	 WHERE p.archive_id = c.id AND p.generation = c.generation AND p.state IN ('present', 'offline', 'damaged', 'missing')
	   AND `+publishedFile+` AND CASE WHEN $1 <> '' THEN c.id = NULLIF($1, '')::uuid ELSE c.range_start = $2::timestamptz END
	RETURNING c.id::text, c.state, c.generation, p.file_name, encode(p.file_sha256, 'hex'), p.note,
	   (SELECT count(*) FROM context_call_archive_erasure_targets g WHERE g.archive_id = c.id AND g.applied_at IS NULL)`, archive, day, note)
	if err != nil {
		return nil, fmt.Errorf("store: call archive file offline: %w", err)
	}
	files, err := pgx.CollectRows(found, pgx.RowToStructByPos[OfflineFile])
	if err != nil {
		return nil, fmt.Errorf("store: call archive file offline: %w", err)
	}
	return files, nil
}
