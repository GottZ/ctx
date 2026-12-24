package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/clustersql"
)

// The search inside one root session (issue #343).
//
// A search with the `root_session` filter (searchParams.RootSession) answers
// the checkpoint blocks of one conversation: with a query the passages that
// match it, ranked, without one all of them, newest first. It is how an agent
// finds a passage in a saved session, and it reads no stored full-text vector.
// The search over types ["checkpoint"] alone has no index to go by (migration
// 145 leaves the type out of both) and reads the vectors of every saved part
// of the store; here the vectors of a few dozen blocks are computed while the
// statement runs. So the vectors of the type can go one day, and a passage
// stays findable.
//
// The cost is that of the text of the session: some 7 ms for a part of 36 000
// characters, whatever else the store holds.

// rootSessionType is the one block type a root session consists of. The blocks
// of other types that carry a root_session_id (the insights distilled from a
// session) are not part of it.
const rootSessionType = "checkpoint"

// ErrRootSessionTypes refuses a root_session without types ["checkpoint"]. The
// text is for the caller of every search surface.
var ErrRootSessionTypes = errors.New(`root_session searches the checkpoint blocks of one session: send it with types ["checkpoint"]`)

// CheckRootSession is the one rule for the filter's company: rootSession is
// empty (no filter), or types names checkpoint and nothing else.
func CheckRootSession(rootSession string, types []string) error {
	if rootSession == "" {
		return nil
	}
	for _, name := range types {
		if name != rootSessionType {
			return ErrRootSessionTypes
		}
	}
	if len(types) == 0 {
		return ErrRootSessionTypes
	}
	return nil
}

// searchRootSession runs the statement of searchRootSessionSQL; see
// SearchBlocksPage for `more`. It runs in a read-only transaction of its own,
// under the planner settings of the search by title: sorts off holds the first
// step to its index, and the plan of a session's few rows is priced high
// enough by the planner to be compiled (jit), at more than it costs to run.
func searchRootSession(ctx context.Context, pool *pgxpool.Pool, set *blocktype.Set, p searchParams) ([]BlockPreview, bool, error) {
	sql, args := searchRootSessionSQL(p)
	var rows []BlockPreview
	if err := readTx(ctx, pool, "store: search a root session", searchTitlePlan, func(tx pgx.Tx) (err error) {
		rows, err = runSearchBlocks(ctx, tx, set, sql, args, p.Compact)
		return err
	}); err != nil {
		return nil, false, err
	}
	if page := ClampLimit(p.Limit, SearchDefaultLimit, SearchMaxLimit); len(rows) > page {
		return rows[:page], true, nil
	}
	return rows, false, nil
}

// searchRootSessionSQL composes the statement for the checkpoint blocks of the
// root session p.RootSession that p's caller may read and whose filters keep
// them: the rows, columns, redaction, rank and order of searchBlocksSQL's
// statement, cut down to the session.
//
// Which blocks are of a session. A block names its session in
// metadata.root_session_id: the head and the manifests of the checkpoint
// chain, and the parts ctx_checkpoint wrote before 0.15.0. Since 0.15.0 a part
// is stored once for its text, whichever conversations hold it, and names none
// of them (#344); the manifests list the parts in metadata.source_block_ids.
// So the session is the blocks that name it and the blocks a manifest among
// those lists.
//
// The visibility is searchBlocksSQL's, clause for clause, on every block
// answered: an active block of a read scope, or one named in the caller's
// resolved grant set; under a sensitivity ceiling a block of an admitted read
// scope at an admitted level, and no grants. A list opens nothing: a listed
// block passes the same clauses as every other. And only a manifest the caller
// may read counts, so the answer never tells what a manifest of another tenant
// lists. The ceiling is on the blocks answered, not on the manifest: a session
// whose manifest lies above it still answers its parts below it, which the
// search without root_session answers as well.
//
// The statement goes step by step, each fenced off from the next (MATERIALIZED,
// OFFSET 0), because the planner misjudges every one of them:
//
//   - own reads idx_blocks_checkpoint_root and nothing else. It asks for its
//     rows in the order of that index, and the statement runs with sorts off,
//     so no other way into the table is left. Left to the cost, the planner
//     takes the share a session has of the index for its share of the table:
//     where a store of a million blocks holds a handful of sessions it expects
//     a good part of the million rows, and scans the table
//     (TestSearchRootSessionInAStoreOfFewSessions). The session is a range from
//     itself to itself, because an order by a column held to one value is no
//     order to the planner.
//   - named reads the session's blocks by primary key. The ids arrive as one
//     array, not as a join, whose size the planner would have to guess from
//     the lists. An entry that is no uuid names no block.
//   - The visibility and the filters come after it. Beside the ids a generic
//     plan reads the tag index or the scope index as well.
//   - The vectors are computed last, once for each row still there, from the
//     text and with the configurations of context_blocks_fulltext() (migration
//     178), so they are the ones the row's columns hold.
//
// With a query the order is the ranked search's (rank, a tie by id descending)
// and the cursor is ignored; without one it is the listing's, and the keyset
// cursor pages on. A `title` is one more filter here.
func searchRootSessionSQL(p searchParams) (string, []any) {
	limit := ClampLimit(p.Limit, SearchDefaultLimit, SearchMaxLimit)
	if p.ProbeNext && p.Query == "" {
		limit++ // the probe row; searchRootSession drops it again
	}
	scopes, grants := p.ReadScopes, p.GrantedBlockIDs
	var levels []string
	if p.Sensitivity != nil {
		levels, scopes = p.Sensitivity.ceilingBinds(p.ReadScopes)
		grants = nil
	}
	args := []any{scopes}
	bind := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	root := bind(p.RootSession)
	visible := func(scopes string) string { return "scope = ANY(" + scopes + "::text[])" }
	if len(grants) > 0 {
		granted := bind(grants)
		visible = func(scopes string) string {
			return "(scope = ANY(" + scopes + "::text[]) OR id = ANY(" + granted + "::uuid[]))"
		}
	}
	readable := visible("$1")
	filter := []string{visible("$1")}
	if p.Sensitivity != nil {
		readable = visible(bind(p.ReadScopes)) // the manifests are read, not answered
		filter = append(filter, sensitivityCeilingSQL(bind(levels)))
	}
	if p.Category != "" {
		filter = append(filter, "category = "+bind(p.Category))
	}
	if p.Title != "" {
		filter = append(filter, `title COLLATE "C" = `+bind(p.Title))
	}
	if len(p.Tags) > 0 {
		filter = append(filter, "tags && "+bind(p.Tags))
	}
	if len(p.TagsAll) > 0 {
		filter = append(filter, "tags @> "+bind(p.TagsAll))
	}
	if len(p.TypesExclude) > 0 {
		filter = append(filter, "NOT (type_name = ANY("+bind(p.TypesExclude)+"::text[]))")
	}
	if p.Cluster != nil && *p.Cluster != "" {
		filter = append(filter, "id IN ("+clustersql.TopicMemberSubquery(bind(*p.Cluster), "$1")+")")
	}
	if p.After != nil && p.Query == "" {
		at := bind(p.After.UpdatedAt)
		filter = append(filter, "(updated_at, id) < ("+at+"::timestamptz, "+bind(p.After.ID)+"::uuid)")
	}

	pageCols, outerCols := searchPageColumns(p.Compact)
	page, order := `SELECT * FROM named WHERE `+strings.Join(filter, " AND "), "updated_at DESC, id DESC"
	if p.Query != "" {
		query := bind(p.Query)
		page = fmt.Sprintf(`SELECT %[3]s, GREATEST(ts_rank_cd(ts_de, plainto_tsquery('german', %[1]s)), ts_rank_cd(ts_en, plainto_tsquery('english', %[1]s))) AS search_rank FROM (
		SELECT *, to_tsvector('german', body) AS ts_de, to_tsvector('english', body) AS ts_en FROM (
			SELECT *, coalesce(title::text, '') || ' ' || content AS body FROM (
				%[2]s
				OFFSET 0) AS kept
			OFFSET 0) AS texts
		OFFSET 0) AS vectors
	 WHERE ts_de @@ plainto_tsquery('german', %[1]s) OR ts_en @@ plainto_tsquery('english', %[1]s)`, query, page, pageCols)
		order = "search_rank DESC, id DESC"
	}
	return fmt.Sprintf(`WITH own AS MATERIALIZED (
	SELECT id, CASE WHEN jsonb_typeof(metadata->'source_block_ids') = 'array' THEN metadata->'source_block_ids' END AS listed
	  FROM context_blocks
	 WHERE metadata->>'root_session_id' >= %[3]s AND metadata->>'root_session_id' <= %[3]s
	   AND type_name = '%[4]s' AND NOT is_archived AND %[5]s
	 ORDER BY metadata->>'root_session_id', created_at DESC
), named AS MATERIALIZED (
	SELECT %[2]s FROM context_blocks
	 WHERE id = ANY(ARRAY(
			SELECT id FROM own
			UNION ALL
			SELECT CASE WHEN pg_input_is_valid(e.part, 'uuid') THEN e.part::uuid END
			  FROM own CROSS JOIN LATERAL jsonb_array_elements_text(own.listed) AS e(part)))
	   AND type_name = '%[4]s' AND NOT is_archived
)
SELECT %[1]s FROM (
	%[6]s
	 ORDER BY %[7]s
	 LIMIT %[8]s) AS context_blocks
ORDER BY %[7]s`, outerCols, pageCols, root, rootSessionType, readable, page, order, bind(limit)), args
}
