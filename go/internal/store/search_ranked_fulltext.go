package store

import (
	"context"
	"fmt"
	"strconv"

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
// migration 215).
//
// Taking the scan away does not help: with enable_seqscan off the planner
// walked a partial btree index of the active blocks from end to end and read
// the same rows. Holding the statement to the two indexes does harm: a key
// that reads 1 000 blocks of a store of 1 000 000 has them ranked in 12 ms over
// the index of their scope, and a word in half of all blocks costs 118 ms
// over the full-text indexes, which hold every tenant's entries. Which way is
// cheap depends on the word and on the scopes, so the planner goes on deciding
// it, once for every search (CustomPlanMode), and is told the costs.
//
// It counts a block that both language indexes hold twice, and nearly every
// match is one. So it leaves the indexes for a word in more than half of the
// blocks it would have to test otherwise, though they are the cheaper way for
// every word: at most two and a half times the buffers, of ranked blocks alone.

// searchRankedPlan returns the planner settings of such a search, for its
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
//     (An absurd value of the server's stays below what a float8 holds.)
//   - jit off: compiling the statement never pays, and the higher costs would
//     have it compiled (searchTitlePlan).
//   - work_mem, raised where the bitmap of the matching rows would not fit:
//     64 bytes for each page of 8 kB, 0.8 % of the table (10 MB at 1 000 000
//     blocks, 107 MB at 10 000 000), for each bitmap of the plan and only as
//     far as the matching blocks spread. In a smaller one PostgreSQL keeps
//     whole pages instead of rows and then tests every row of such a page, its
//     vectors before its type: that is how this search read the vectors of the
//     types it leaves out (1 000 000 blocks at the default of 4 MB: 7.5 million
//     buffers instead of 2.1 million for a word in 80 % of the blocks).
//     search.work_mem_max bounds it (maxKB, nil = no bound); least takes a NULL
//     for none.
func searchRankedPlan(maxKB *int64) string {
	bound := "NULL"
	if maxKB != nil {
		bound = strconv.FormatInt(*maxKB, 10)
	}
	return `SET LOCAL jit = off; SET LOCAL cpu_tuple_cost = 6; SET LOCAL cpu_index_tuple_cost = 0.15;
SELECT set_config('parallel_setup_cost', (least(current_setting('parallel_setup_cost')::float8, 1e300) * 600)::text, true),
	set_config('work_mem', CASE WHEN pg_size_bytes(current_setting('work_mem')) / 1024 < bitmap_kb THEN bitmap_kb || 'kB' ELSE current_setting('work_mem') END, true)
	FROM (SELECT least(pg_relation_size('context_blocks') / current_setting('block_size')::bigint * 64 / 1024 + 1, ` + bound + `::bigint) AS bitmap_kb) AS b`
}

// rankedFullTextSQL is the full-text condition of such a search over the words
// of parameter arg. It says what
//
//	(ts_de @@ q OR ts_en @@ q) AND type_name NOT IN (deny-list)
//
// says, and lets the planner into the two full-text indexes by a word alone.
// A partial index whose predicate the statement implies can also be walked from
// end to end, word or no word, to find the rows it covers. Now that a row has
// its price, that looked like a cheap list of the ranked blocks to the planner
// where a store has few different words: 18 s instead of 3.7 s at 1 000 000
// blocks for a word in 80 % of them. So the predicate stands beside each text
// condition and nowhere else, and the third arm, which no row fulfils (an id is
// not two values), keeps it from following from the whole; it costs one descent
// that ends before it reads a page. The type comes before the vector, so a row
// of a type left out is never unpacked.
func rankedFullTextSQL(arg int) string {
	return fmt.Sprintf(`((%[1]s AND ts_de @@ plainto_tsquery('german', $%[2]d)) OR (%[1]s AND ts_en @@ plainto_tsquery('english', $%[2]d)) OR (id = '00000000-0000-0000-0000-000000000000'::uuid AND id = 'ffffffff-ffff-ffff-ffff-ffffffffffff'::uuid))`,
		hardFTSDenyConjunct, arg)
}

// rankedExcludeSQL is the type exclusion of such a search: NOT (type_name =
// ANY(...)) in a form from which the planner does not conclude the predicate of
// the indexes (rankedFullTextSQL). type_name is never NULL.
const rankedExcludeSQL = "(type_name = ANY($%d::text[])) IS NOT TRUE"

// rankedTypesSQL is the type filter of such a search, type_name = ANY(...), said
// twice. The second part finds the rows: the list goes through text and back,
// so the planner still reads it when it estimates rows, and the index on
// type_name takes it, but it proves nothing by it, because a proof wants a
// constant. From the plain list the planner proves the predicate of the
// full-text indexes. Where the index of the type is the cheaper one to read it
// then takes them for redundant beside it (choose_bitmap_and), never combines
// the two and tests every block of the type: 188 618 buffers instead of 20 836
// at 1 000 000 blocks, for two words that stand together in 10 % of them and a
// type of 3 %. The first part is the test of a row. It says the same, costs the
// planner next to nothing and drops no row in its estimate, so it comes before
// the text conditions and a row of another type is not unpacked.
const rankedTypesSQL = "array_position($%[1]d::text[], type_name) IS NOT NULL AND type_name = ANY($%[1]d::text[]::text::text[])"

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
func runSearchRanked(ctx context.Context, pool *pgxpool.Pool, set *blocktype.Set, sql string, args []any, p searchParams) ([]BlockPreview, error) {
	var rows []BlockPreview
	if err := readTx(ctx, pool, "store: full-text search", searchRankedPlan(p.WorkMemMaxKB), func(tx pgx.Tx) (err error) {
		rows, err = runSearchBlocks(ctx, tx, set, sql, args, p.Compact)
		return err
	}); err != nil {
		return nil, err
	}
	return rows, nil
}
