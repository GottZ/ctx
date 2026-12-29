package store

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/clustersql"
)

// The search for a block by its exact title (issue #343).
//
// Two calls reach it. A search with the `title` filter (searchParams.Title)
// answers the blocks with exactly that title. And a full-text search whose
// `types` names only types query never ranks (namesOnlyNeverRanked) looks for
// a block titled exactly like its text before it ranks anything: a block found
// that way is the answer, and without one the search runs as it always did.
//
// The first is the head search of the Hermes plugins since ctx_checkpoint 0.21.4
// and ctx_handover 0.1.7. The second is that of their earlier versions (from
// 0.16.0 and 0.1.2), and theirs still where the tool as Hermes registered it
// does not declare `title`: they send the full title of a chain's head as text
// with types ["checkpoint"]. No full-text index holds a row of that
// type (migration 145), and every head of a category shares the words of its
// title, so the ranked search read the vectors of every head: 320 309 buffers
// at 100 000 heads, 4 197 498 and 3.6 to 4.0 s at 1 000 000, where the
// identity index answers the same question in a handful
// (search_exact_title_cost_integration_test.go). It is also what lets the
// vectors of such a type go one day without a head becoming unfindable.

// namesOnlyNeverRanked reports whether types is a list of types of the
// caller's registry snapshot that query never ranks, the same set
// SearchTypesExclude leaves out. An empty list, a name the snapshot does not
// know and a type it ranks answer false, and so does a missing registry: the
// search then runs as it did.
func namesOnlyNeverRanked(set *blocktype.Set, types []string) bool {
	if set == nil || len(types) == 0 {
		return false
	}
	visible := set.VisibleTypes()
	for _, name := range types {
		if _, known := set.Resolve(name); !known {
			return false
		}
		if _, ranked := slices.BinarySearch(visible, name); ranked {
			return false
		}
	}
	return true
}

// searchTitleFirst is the search by exact title in front of a full-text search
// over never-ranked types. found false says that the search goes on as it did:
// the call is no such search, or the caller sees no block of that title under
// the call's filters. A found answer is complete ("top matches"), so there is
// no next page to report.
func searchTitleFirst(ctx context.Context, pool *pgxpool.Pool, set *blocktype.Set, p searchParams) (rows []BlockPreview, found bool, err error) {
	if p.Query == "" || !namesOnlyNeverRanked(set, p.Types) {
		return nil, false, nil
	}
	p.Title, p.Query, p.After, p.ProbeNext = p.Query, "", nil, false
	sql, args := searchTitleSQL(p)
	rows, err = runSearchTitle(ctx, pool, set, sql, args, p.Compact)
	return rows, len(rows) > 0, err
}

// searchTitlePlan are the planner settings of a statement of searchTitleSQL.
// Sorts off holds each arm to the identity index. jit off: without a category
// the planner prices the skip over the categories far above what it costs, and
// from some 20 read scopes on it compiled a statement of 1 ms for 25 to 270 ms.
const searchTitlePlan = readNoSort + "; SET LOCAL jit = off"

// runSearchTitle runs a statement of searchTitleSQL, in a read-only
// transaction under searchTitlePlan. The settings belong to the statement.
func runSearchTitle(ctx context.Context, pool *pgxpool.Pool, set *blocktype.Set, sql string, args []any, compact bool) ([]BlockPreview, error) {
	var rows []BlockPreview
	if err := readTx(ctx, pool, "store: search by title", searchTitlePlan, func(tx pgx.Tx) (err error) {
		rows, err = runSearchBlocks(ctx, tx, set, sql, args, compact)
		return err
	}); err != nil {
		return nil, err
	}
	return rows, nil
}

// searchTitleSQL composes the statement for the blocks titled exactly p.Title
// that p's caller may read and whose filters keep them: the rows, columns and
// redaction of searchBlocksSQL with a title equality where that statement has
// its full-text condition.
//
// The visibility is searchBlocksSQL's, clause for clause: an active block of a
// read scope, or one named in the caller's resolved grant set. Under a
// sensitivity ceiling $1 holds the admitted read scopes, the level is a filter
// and there is no grant arm. Tags, types, the type exclusion and the cluster
// facet are filters. So is a full-text condition when a call gives both a
// title and a query: every filter given applies.
//
// The statement first reads the blocks of the title, then filters, sorts and
// cuts them, and each step is fenced off from the next (MATERIALIZED,
// OFFSET 0), because the planner has no statistics of the title (migration
// 210) and takes a wrong way as soon as it is offered one:
//
//   - The title is compared by its bytes, as the unique identity of an active
//     block holds it (uq_blocks_identity: scope, category, title). With a
//     category that is one descent for each read scope. Without one the index
//     scan skips from category to category of the scope (the skip scan of
//     PostgreSQL 18), up to two descents for each. One arm per read scope names
//     the scope in the index condition. Without the fence, on a store of few
//     scopes, a generic plan turned the arms into a join and read the title in
//     every scope, other tenants' included, to drop their rows afterwards.
//   - Each arm asks for its rows in the order of that index, and the statement
//     runs with sorts off (runSearchTitle). No other index gives the order, so
//     no other way into the table is left. Left to the cost, one was taken: the
//     scope of an arm is a column of the statement, the planner counts the
//     blocks of an average scope for it, and beside many small scopes it read
//     every block of a large one: 33,806 buffers for 200,000 heads beside 100
//     tenants without a category, and the form with a category did the same where
//     an average scope holds a single block (TestSearchExactTitleBesideManyTenants).
//     Where the category is given the title is a range from itself to itself,
//     because an order by a column held to one value is no order to the planner.
//     A step per category of the scope, each asking for the identity
//     (LiveIdentitySQL), would take that wrong way once for every category.
//   - The filters come after the title. Beside it, a generic plan read the tag
//     index as well, which holds an entry for every head.
//   - The order comes last. With ORDER BY updated_at DESC and a LIMIT over the
//     table the planner walks the listing index from the newest block on and
//     waits for the title to come by (1 016 154 buffers at 1 000 000 blocks).
//   - The granted blocks are read by primary key, at most maxGrantedBlockIDs of
//     them, and only then compared with the title. The arm takes those outside
//     the read scopes (`IS NOT TRUE`, see listPageSQL), so no row comes twice.
//
// The order is the listing's, newest first with the id as tie-break, for every
// form: rows of one title have no rank to tell them apart. An identity is
// unique per (category, title, scope), so more than one row means that several
// categories or scopes hold the title; all of them are answered, up to the
// limit, and the `title` filter without a query pages on with the keyset
// cursor.
func searchTitleSQL(p searchParams) (string, []any) {
	scopes, grants := p.ReadScopes, p.GrantedBlockIDs
	var levels []string
	if p.Sensitivity != nil {
		levels, scopes = p.Sensitivity.ceilingBinds(p.ReadScopes)
		grants = nil
	}
	limit := ClampLimit(p.Limit, SearchDefaultLimit, SearchMaxLimit)
	if p.ProbeNext && p.Query == "" {
		limit++ // the probe row; searchBlocks drops it again
	}

	args := []any{scopes}
	bind := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	title := bind(p.Title)
	inScope := `scope = rs.scope AND title COLLATE "C" = ` + title + ` AND NOT is_archived
		 ORDER BY category COLLATE "C"`
	granted := `title COLLATE "C" = ` + title
	if p.Category != "" {
		category := bind(p.Category)
		inScope = `scope = rs.scope AND category COLLATE "C" = ` + category + ` AND title COLLATE "C" >= ` + title + ` AND title COLLATE "C" <= ` + title + ` AND NOT is_archived
		 ORDER BY title COLLATE "C"`
		granted += ` AND category COLLATE "C" = ` + category
	}

	pageCols, outerCols := searchPageColumns(p.Compact)
	filter := []string{"true"}
	if p.Query != "" {
		pageCols += ", ts_de, ts_en"
		query := bind(p.Query)
		filter = append(filter, `(ts_de @@ plainto_tsquery('german', `+query+`) OR ts_en @@ plainto_tsquery('english', `+query+`))`)
	}
	if len(p.Tags) > 0 {
		filter = append(filter, "tags && "+bind(p.Tags))
	}
	if len(p.TagsAll) > 0 {
		filter = append(filter, "tags @> "+bind(p.TagsAll))
	}
	if len(p.Types) > 0 {
		filter = append(filter, "type_name = ANY("+bind(p.Types)+"::text[])")
	}
	if len(p.TypesExclude) > 0 {
		filter = append(filter, "NOT (type_name = ANY("+bind(p.TypesExclude)+"::text[]))")
	}
	if p.Cluster != nil && *p.Cluster != "" {
		filter = append(filter, "id IN ("+clustersql.TopicMemberSubquery(bind(*p.Cluster), "$1")+")")
	}
	if p.Sensitivity != nil {
		filter = append(filter, sensitivityCeilingSQL(bind(levels)))
	}
	if p.After != nil && p.Query == "" {
		at := bind(p.After.UpdatedAt)
		filter = append(filter, "(updated_at, id) < ("+at+"::timestamptz, "+bind(p.After.ID)+"::uuid)")
	}

	grantArm := ""
	if len(grants) > 0 {
		grantArm = fmt.Sprintf(`
	UNION ALL
	SELECT * FROM (
		SELECT %s FROM context_blocks
		 WHERE id = ANY(%s::uuid[]) AND (scope = ANY($1::text[])) IS NOT TRUE AND NOT is_archived
		OFFSET 0) AS g
	 WHERE %s`, pageCols, bind(grants), granted)
	}
	return fmt.Sprintf(`WITH titled AS MATERIALIZED (
	SELECT arm.* FROM (SELECT DISTINCT s.scope FROM unnest($1::text[]) AS s(scope)) AS rs
	CROSS JOIN LATERAL (
		SELECT %[2]s FROM context_blocks
		 WHERE %[3]s
		OFFSET 0) AS arm%[4]s)
SELECT %[1]s FROM (
	SELECT * FROM titled WHERE %[5]s
	 ORDER BY updated_at DESC, id DESC
	 LIMIT %[6]s) AS context_blocks
ORDER BY updated_at DESC, id DESC`, outerCols, pageCols, inScope, grantArm, strings.Join(filter, " AND "), bind(limit)), args
}
