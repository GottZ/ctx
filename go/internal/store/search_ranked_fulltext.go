package store

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
)

// The full-text search that leaves the never-ranked types out: the statement
// that declares the predicate of the two partial full-text indexes
// (impliesHardFTSDeny). It is planned with what reading a block's text vectors
// costs, because PostgreSQL does not know.
//
// To the planner a row costs cpu_tuple_cost, 0.01 of a page, and an operator on
// one of its columns 0.0025. The two text vectors of a block lie outside the
// row, in TOAST: testing or ranking one row reads about six pages and unpacks
// both. So a scan that tests every ranked block looked cheap, and any page the
// indexes cost looked dear: beside two pending lists of 1 MB a word in 5 % of
// the ranked blocks tipped the plan into a scan of the whole table, 41 583
// buffers instead of 2 045 on a store of 12 600 blocks (issue #342, review of
// migration 215). The way over the indexes is the cheaper one for every word,
// also for one that stands in all ranked blocks.
//
// Taking the scan away does not help: with enable_seqscan off the planner
// walked a partial btree index of the active blocks from end to end and read
// the same rows. Holding the statement to the two indexes does harm: a key
// that reads 1 000 blocks of a store of 1 000 000 has them ranked in 12 ms over
// the index of their scope, and a word in half of all blocks costs 118 ms
// over the full-text indexes, which hold every tenant's entries. Which way is
// cheap depends on the word and on the scopes, so the planner goes on deciding
// it, once for every search (CustomPlanMode), and is told the costs.

// searchRankedPlan are the planner settings of such a search, for its
// transaction alone. A page in memory is the unit (seq_page_cost 1, measured
// about 1.4 µs):
//
//   - cpu_tuple_cost 6: a row this statement takes from the table has its two
//     vectors read, three pages each: two of the TOAST index, one of the
//     vector (6.3 buffers and 8.7 µs a row, measured).
//   - cpu_index_tuple_cost 0.15: an entry of a posting list or of a scope's
//     index that goes into a bitmap (0.2 µs, measured). Without it the planner
//     reads the entries of every tenant to spare a small one a few rows.
//   - parallel_setup_cost times 600, the factor cpu_tuple_cost grows by from
//     its default: a parallel worker has to be worth as many rows as before.
//   - jit off: compiling the statement never pays, and the higher costs would
//     have it compiled (searchTitlePlan).
//   - work_mem, raised where the bitmap of the matching rows would not fit:
//     64 bytes for each page of the table, 0.8 % of its size, used only as far
//     as a word's blocks spread. In a smaller one PostgreSQL keeps whole pages
//     instead of rows and then tests every row of such a page, its vectors
//     before its type: that is how this search read the vectors of the types
//     it leaves out (1 000 000 blocks at the default of 4 MB: 7.5 million
//     buffers instead of 2.1 for a word in 80 % of the blocks).
const searchRankedPlan = `SET LOCAL jit = off; SET LOCAL cpu_tuple_cost = 6; SET LOCAL cpu_index_tuple_cost = 0.15;
SELECT set_config('parallel_setup_cost', (current_setting('parallel_setup_cost')::float8 * 600)::text, true),
	set_config('work_mem', CASE WHEN pg_size_bytes(current_setting('work_mem')) < bitmap THEN bitmap / 1024 + 1 || 'kB' ELSE current_setting('work_mem') END, true)
	FROM (SELECT pg_relation_size('context_blocks') / current_setting('block_size')::bigint * 64 AS bitmap) AS b`

// searchRanksOverIndexes reports whether p is such a search: full text, not by
// exact title (searchTitleSQL), and with filters that keep every type of the
// indexes' deny-list out.
func searchRanksOverIndexes(p searchParams) bool {
	return p.Title == "" && p.Query != "" && impliesHardFTSDeny(p.Types, p.TypesExclude)
}

// runSearchRanked runs a statement of searchBlocksSQL for which
// searchRanksOverIndexes holds, in a read-only transaction under
// searchRankedPlan. The settings change which way the rows are read, never
// which rows: the order is total (rank, then id).
func runSearchRanked(ctx context.Context, pool *pgxpool.Pool, set *blocktype.Set, sql string, args []any, compact bool) ([]BlockPreview, error) {
	var rows []BlockPreview
	if err := readTx(ctx, pool, "store: full-text search", searchRankedPlan, func(tx pgx.Tx) (err error) {
		rows, err = runSearchBlocks(ctx, tx, set, sql, args, compact)
		return err
	}); err != nil {
		return nil, err
	}
	return rows, nil
}
