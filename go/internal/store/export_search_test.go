package store

import (
	"regexp"
	"strings"
)

// Test hook for the C6 plan gate (design/03 §6.6).
//
// The gate has to EXPLAIN the statement PRODUCTION runs — a retyped copy would
// drift and the gate would then measure the copy, which is the failure mode the
// original gate already had (it asserted the wrong property and the bad plan
// passed it). The builder is pure, so exposing it costs nothing at runtime.
//
// The gate itself lives in package store_test (internal/testdb imports
// internal/store, so a DB-backed test inside package store would be an import
// cycle) — hence the exported alias.

// SearchBlocksParams is the exported alias of the builder input.
type SearchBlocksParams = searchParams

// SearchBlocksSQLForTest exposes the statement builder. Production never calls it.
var SearchBlocksSQLForTest = searchBlocksSQL

// RecentBlocksSQLForTest exposes RecentBlocks' statement builder for the cost
// gate of issue #342. Production never calls it.
var RecentBlocksSQLForTest = recentBlocksSQL

// ListMetaPageForTest is ListMeta with a page size of the test's choosing
// (issue #212), so the paging can be walked on a small store. Production
// always pages at ListMetaMaxRows.
var ListMetaPageForTest = listMeta

// ListMetaSQLForTest exposes ListMeta's statement builder for its cost gate.
var ListMetaSQLForTest = listMetaSQL

// SearchForTest is the search behind SearchBlocks and SearchBlocksPage, for the
// parameters of the statement builder.
var SearchForTest = searchBlocks

// RunSearchBlocksForTest runs a search statement and scans its rows, under
// whatever planner settings the connection has. Production never calls it.
var RunSearchBlocksForTest = runSearchBlocks

// SearchRanksOverIndexesForTest says which searches run under searchRankedPlan.
var SearchRanksOverIndexesForTest = searchRanksOverIndexes

// RankedStatementBeforeForTest turns a statement of such a search into the one
// it was before: the two text conditions, the predicate of the full-text
// indexes beside them, the type filter over the plain list and the type
// exclusion as NOT. bare leaves the predicate out. It returns "" for any other statement.
func RankedStatementBeforeForTest(sql string, bare bool) string {
	if strings.Count(sql, rankedFullTextSQL(2)) != 1 {
		return ""
	}
	before := `(ts_de @@ plainto_tsquery('german', $2) OR ts_en @@ plainto_tsquery('english', $2))`
	if !bare {
		before += " AND " + hardFTSDenyConjunct
	}
	sql = strings.Replace(sql, rankedFullTextSQL(2), before, 1)
	sql = rankedTypesRe.ReplaceAllString(sql, "type_name = ANY($$$1::text[])")
	return rankedExcludeRe.ReplaceAllString(sql, "NOT (type_name = ANY($$$1::text[]))")
}

var rankedTypesRe = regexp.MustCompile(`array_position\(\$(\d+)::text\[\], type_name\) IS NOT NULL AND type_name = ANY\(\$\d+::text\[\]::text::text\[\]\)`)

var rankedExcludeRe = regexp.MustCompile(`\(type_name = ANY\(\$(\d+)::text\[\]\)\) IS NOT TRUE`)
