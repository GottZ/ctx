package guard

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Test-only exports for the external integration tests (issue #381).

// GuardCheckSourceExactForTest is the exact check source the batch runs for a
// small candidate circle.
var GuardCheckSourceExactForTest = guardCheckSourceExact

// GuardCheckSourceExactModelForTest is the exact check source of a batch
// bound to a serving model, $6 the model (issue #651, point 1).
var GuardCheckSourceExactModelForTest = guardCheckSourceExactModel

// CheckBlockOfForTest is checkBlock of a batch bound to a serving model.
var CheckBlockOfForTest = checkBlockOf

// PickPendingOfForTest is the pick of a batch bound to a serving model ("" =
// none), for the cost measurement.
var PickPendingOfForTest = pickPendingOf

// CheckBlockForTest is the batch's check of one block without a serving
// model, through ctx_guard_check (exact false) or the exact statement (exact
// true), issue #396.
func CheckBlockForTest(ctx context.Context, tx pgx.Tx, blockID string, thresholdDuplicate, thresholdReview float64, candidateTypes []string, sameScopeOnly, exact bool) (*GuardResult, error) {
	return checkBlockOf(ctx, tx, blockID, thresholdDuplicate, thresholdReview, candidateTypes, sameScopeOnly, exact, nil)
}

// pickPending is the batch's pick without a serving model, for the tests of
// this package.
func pickPending(ctx context.Context, tx pgx.Tx, checkTypes []string, limit int) ([]pendingBlock, error) {
	return pickPendingOf(ctx, tx, checkTypes, nil, limit)
}

// IndexPlanOnForTest is the plan pin of the check through the HNSW index.
const IndexPlanOnForTest = guardIndexPlanOn

// SearchDefaultForTest is the guard.ef_search and guard.exact_max_candidates
// defaults, for the tests of this package (internal/config may not be
// imported here: depguard config-layering; config pins the defaults in
// TestGuardSearchKeys).
var SearchDefaultForTest = Search{EfSearch: 800, ExactMaxCandidates: 400}

// SearchIndexForTest checks every block through ctx_guard_check (exact limit
// 0): the suites written against the function keep exercising it, the index
// plan pinned around it included; the exact statement is pinned by
// guard_exact_path_integration_test.go.
var SearchIndexForTest = Search{EfSearch: 800, ExactMaxCandidates: 0}

// GuardNotSupersededSQLForTest is the candidate predicate of migration 201
// over a row aliased cb, the checked block's id as $1.
var GuardNotSupersededSQLForTest = guardNotSupersededSQL

// ClaimArchivePairForTest is the archive verdict's claim of a block against
// its matched neighbour (issue #359, migration 201).
var ClaimArchivePairForTest = claimArchivePair

// CheckSecondSourceForTest is the second candidate source behind the index's
// answer (issue #783).
var CheckSecondSourceForTest = checkSecondSource

// GuardKeysMaxForTest is the most probes of a check.
const GuardKeysMaxForTest = guardKeysMax

// SecondSourceOnForTest is what the source's statement runs with.
var SecondSourceOnForTest = secondSourceOn

// SecondSourceSQLForTest is the source's statement and the exact statement
// among named blocks.
func SecondSourceSQLForTest() (source, among string) { return secondSourceSQL, guardCheckAmongSQL }
