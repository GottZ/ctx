package guard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v5"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// testSet is the compiled-in builtin policy set — thresholds and allowlists
// identical to the M072 seeds, so the mocked flows exercise the seed-default
// behaviour (T7).
var testSet = blocktype.NewRegistry().Snapshot()

// --- Fixtures ---.

const (
	blockA = "019d0000-0000-7000-9000-00000000000a"
	blockB = "019d0000-0000-7000-9000-00000000000b"
	blockC = "019d0000-0000-7000-9000-00000000000c"
)

func newMockPool(t *testing.T) pgxmock.PgxPoolIface {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatalf("pgxmock.NewPool: %v", err)
	}
	return mock
}

func anyArgs(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = pgxmock.AnyArg()
	}
	return out
}

// expectPendingFetch matches the pick (pickPending) when it locks no more
// than the batch limit: the savepoint with sorts off, step 1 (FOR NO KEY
// UPDATE SKIP LOCKED per type) yielding the given block IDs, and the release
// that keeps its locks after sorts are on again.
func expectPendingFetch(mock pgxmock.PgxPoolIface, ids ...string) {
	expectPickIndexReady(mock, true)
	mock.ExpectExec(`^` + regexp.QuoteMeta("SAVEPOINT "+guardPickSavepoint+"; "+guardPickNoSort) + `$`).
		WillReturnResult(pgxmock.NewResult("SET", 0))
	rows := mock.NewRows([]string{"tid", "id", "type_name"})
	for i, id := range ids {
		rows.AddRow(fmt.Sprintf("(0,%d)", i+1), id, "knowledge")
	}
	mock.ExpectQuery(`CROSS JOIN LATERAL`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(rows)
	mock.ExpectExec(`^` + regexp.QuoteMeta(guardPickRestoreSort+"; RELEASE SAVEPOINT "+guardPickSavepoint) + `$`).
		WillReturnResult(pgxmock.NewResult("RELEASE", 0))
	if len(ids) > 0 {
		expectPrepareChecks(mock, ids...)
	}
}

// expectBatchBind matches the batch's first statements (issue #651, point
// 1): the round lock (issue #706), the lock on context_blocks, then the read
// of the serving model (expectServingBind), all before the pick.
func expectBatchBind(mock pgxmock.PgxPoolIface) {
	mock.ExpectQuery(`^` + regexp.QuoteMeta(embedmigration.RoundTrySQL) + `$`).
		WillReturnRows(mock.NewRows([]string{"pg_try_advisory_xact_lock_shared"}).AddRow(true))
	mock.ExpectExec(`^` + regexp.QuoteMeta(guardBindLockSQL+` NOWAIT`) + `$`).
		WillReturnResult(pgxmock.NewResult("LOCK TABLE", 0))
	expectServingBind(mock)
}

// expectNoSwapWaits matches the look for a waiting swap before every block of
// a batch but its first (issue #706), answered no.
func expectNoSwapWaits(mock pgxmock.PgxPoolIface) {
	mock.ExpectQuery(`FROM pg_locks\s+WHERE locktype = 'advisory' AND NOT granted`).
		WillReturnRows(mock.NewRows([]string{"exists"}).AddRow(false))
}

// expectServingBind matches the batch's read of the serving model before its
// pick (BindServing, migration 202), answered as a schema without the
// register's serving column: the Set stays unbound, the pick and the checks
// are the statements of before, the mocked flows keep the shipped thresholds.
func expectServingBind(mock pgxmock.PgxPoolIface) {
	mock.ExpectQuery(`FROM pg_attribute\s+WHERE attrelid = to_regclass\('context_embed_models'\) AND attname = 'serving'`).
		WillReturnRows(mock.NewRows([]string{"exists"}).AddRow(false))
}

// testSearch is the guard.* search defaults.
var testSearch = SearchDefaultForTest

// expectPrepareChecks matches prepareChecks after a pick that yielded ids:
// the transaction's hnsw.ef_search, then the candidate circles, each above
// the exact limit so the blocks are checked through ctx_guard_check.
func expectPrepareChecks(mock pgxmock.PgxPoolIface, ids ...string) {
	mock.ExpectExec(`^` + regexp.QuoteMeta(guardSearchSQL) + `$`).
		WithArgs("800").
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	over := int64(testSearch.ExactMaxCandidates + 1)
	rows := mock.NewRows([]string{"id", "scope_n", "tenant_n"})
	for _, id := range ids {
		rows.AddRow(id, over, over)
	}
	mock.ExpectQuery(`FROM picked p$`).
		WithArgs(ids).
		WillReturnRows(rows)
}

// expectPickIndexReady matches the pick's probe of idx_guard_pending_type.
func expectPickIndexReady(mock pgxmock.PgxPoolIface, ready bool) {
	mock.ExpectQuery(`FROM pg_index`).
		WillReturnRows(mock.NewRows([]string{"exists"}).AddRow(ready))
}

// expectGuardCheck mocks the ctx_guard_check call, returning a "clean"
// decision (no matched block, similarity 0.1).
func expectGuardCheck(mock pgxmock.PgxPoolIface, id string) {
	rows := mock.NewRows([]string{"decision", "top_similarity", "matched_id", "matched_title", "matched_scope", "is_cross_scope", "supersedes_pair"}).
		AddRow("clean", 0.1, (*string)(nil), (*string)(nil), (*string)(nil), false, false)
	expectIndexPlanOn(mock)
	mock.ExpectQuery(`FROM ctx_guard_check`).
		WithArgs(id, pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(rows)
	expectIndexPlanOff(mock)
}

// expectIndexPlanOn / expectIndexPlanOff match the switches around a check
// through ctx_guard_check (#381).
func expectIndexPlanOn(mock pgxmock.PgxPoolIface) {
	mock.ExpectExec(`^` + regexp.QuoteMeta(guardIndexPlanOn) + `$`).
		WillReturnResult(pgxmock.NewResult("SET", 0))
}

func expectIndexPlanOff(mock pgxmock.PgxPoolIface) {
	mock.ExpectExec(`^` + regexp.QuoteMeta(guardIndexPlanOff) + `$`).
		WillReturnResult(pgxmock.NewResult("SET", 0))
}

// expectSecondSource matches the second candidate source behind a check
// through the index (issue #783), which names no other block here: its
// settings, its statement with the budget and a tenth of it, their end.
func expectSecondSource(mock pgxmock.PgxPoolIface, id string, budget int) {
	mock.ExpectExec(`^` + regexp.QuoteMeta(secondSourceOn(budget)) + `$`).
		WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectQuery(`^`+regexp.QuoteMeta(regexp.MustCompile(`\s+`).ReplaceAllString(secondSourceSQL, " "))+`$`).
		WithArgs(id, pgxmock.AnyArg(), pgxmock.AnyArg(), budget, max(1, budget/guardKeysMax)).
		WillReturnRows(mock.NewRows([]string{"id"}))
	mock.ExpectExec(`^` + regexp.QuoteMeta(secondSourceOff) + `$`).
		WillReturnResult(pgxmock.NewResult("SET", 0))
}

// expectGuardCheckFail makes ctx_guard_check return an error for the given id.
func expectGuardCheckFail(mock pgxmock.PgxPoolIface, id string, sqlErr error) {
	expectIndexPlanOn(mock)
	mock.ExpectQuery(`FROM ctx_guard_check`).
		WithArgs(id, pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnError(sqlErr)
}

// expectApplyDecisionClean matches the UPDATE for clean/needs_review decisions
// (the else-branch in applyDecision: 7 args, the stamp comes from the database).
func expectApplyDecisionClean(mock pgxmock.PgxPoolIface) *pgxmock.ExpectedExec {
	return mock.ExpectExec(`UPDATE context_blocks SET\s+guard_status`).
		WithArgs(anyArgs(7)...).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
}

// expectAuditFetch matches the SELECT title/category/scope before writeAuditLog.
func expectAuditFetch(mock pgxmock.PgxPoolIface, id string) {
	rows := mock.NewRows([]string{"title", "category", "scope"}).
		AddRow("title", "decisions", "private")
	mock.ExpectQuery(`SELECT title, category, scope FROM context_blocks`).
		WithArgs(id).
		WillReturnRows(rows)
}

// expectAuditInsert matches the audit-log INSERT.
func expectAuditInsert(mock pgxmock.PgxPoolIface) *pgxmock.ExpectedExec {
	return mock.ExpectExec(`INSERT INTO context_write_log`).
		WithArgs(anyArgs(10)...).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
}

// expectGuardStateUpdate matches the run's one write of the state row: the
// last_guard_at stamp on the pool, AFTER the batch transaction committed
// (issue #341 — the run holds the row for no block work, so it is expected
// after ExpectCommit; inside the transaction it would fail the order).
func expectGuardStateUpdate(mock pgxmock.PgxPoolIface) {
	mock.ExpectExec(`^` + regexp.QuoteMeta(lastGuardAtSQL) + `$`).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
}

// expectSavepoint / expectRelease / expectRollback match the per-block
// savepoint statements.
func expectSavepoint(mock pgxmock.PgxPoolIface, id string) {
	sp := savepointName(id)
	mock.ExpectExec(`SAVEPOINT ` + sp + `$`).
		WillReturnResult(pgxmock.NewResult("SAVEPOINT", 0))
}

func expectRelease(mock pgxmock.PgxPoolIface, id string) {
	sp := savepointName(id)
	mock.ExpectExec(`RELEASE SAVEPOINT ` + sp).
		WillReturnResult(pgxmock.NewResult("RELEASE", 0))
}

func expectRollback(mock pgxmock.PgxPoolIface, id string) {
	sp := savepointName(id)
	mock.ExpectExec(`ROLLBACK TO SAVEPOINT ` + sp).
		WillReturnResult(pgxmock.NewResult("ROLLBACK", 0))
}

// expectFullBlockSuccess sets up the call sequence for one successfully
// processed block (savepoint → checkBlock → second source → applyDecision →
// auditFetch → auditInsert → release).
func expectFullBlockSuccess(mock pgxmock.PgxPoolIface, id string) {
	expectBlockSuccess(mock, id, testSearch.ExactMaxCandidates)
}

// expectBlockSuccess is expectFullBlockSuccess with the second source's
// budget; 0 has no second source.
func expectBlockSuccess(mock pgxmock.PgxPoolIface, id string, budget int) {
	expectSavepoint(mock, id)
	expectGuardCheck(mock, id)
	if budget > 0 {
		expectSecondSource(mock, id, budget)
	}
	expectApplyDecisionClean(mock)
	expectAuditFetch(mock, id)
	expectAuditInsert(mock)
	expectRelease(mock, id)
}

// expectBlockCheckFail sets up the sequence for a block that fails at
// checkBlock: savepoint → failing check → rollback.
func expectBlockCheckFail(mock pgxmock.PgxPoolIface, id string, sqlErr error) {
	expectSavepoint(mock, id)
	expectGuardCheckFail(mock, id, sqlErr)
	expectRollback(mock, id)
}

// --- Tests ---.

func TestSavepointName_StripsHyphens(t *testing.T) {
	got := savepointName("019d0000-0000-7000-9000-00000000000a")
	want := "block_019d0000_0000_7000_9000_00000000000a"
	if got != want {
		t.Errorf("savepointName = %q, want %q", got, want)
	}
	if strings.Contains(got, "-") {
		t.Errorf("savepointName must not contain hyphens: %q", got)
	}
	if got[0] < 'a' || got[0] > 'z' {
		t.Errorf("savepointName must start with a letter: %q", got)
	}
	if len(got) > 63 {
		t.Errorf("savepointName must be ≤63 bytes (NAMEDATALEN): len=%d", len(got))
	}
}

// TestRunGuardBatch_NoPending verifies that the batch commits cleanly when no
// blocks need processing.
func TestRunGuardBatch_NoPending(t *testing.T) {
	mock := newMockPool(t)
	defer mock.Close()

	mock.ExpectBeginTx(pgxdb.WriteTxOptions)
	expectBatchBind(mock)
	// Empty result set.
	expectPendingFetch(mock)
	mock.ExpectCommit()
	// The stamp of an empty run, after its commit.
	expectGuardStateUpdate(mock)

	processed, err := RunGuardBatch(context.Background(), mock, testSet, 10, testSearch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if processed != 0 {
		t.Errorf("processed = %d, want 0", processed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expectations: %v", err)
	}
}

// TestRunGuardBatch_HappyPath_ThreeBlocks verifies that three blocks each get
// their own savepoint+release pair and are all counted as processed.
func TestRunGuardBatch_HappyPath_ThreeBlocks(t *testing.T) {
	mock := newMockPool(t)
	defer mock.Close()

	mock.ExpectBeginTx(pgxdb.WriteTxOptions)
	expectBatchBind(mock)
	expectPendingFetch(mock, blockA, blockB, blockC)
	expectFullBlockSuccess(mock, blockA)
	expectNoSwapWaits(mock)
	expectFullBlockSuccess(mock, blockB)
	expectNoSwapWaits(mock)
	expectFullBlockSuccess(mock, blockC)
	mock.ExpectCommit()
	expectGuardStateUpdate(mock)

	processed, err := RunGuardBatch(context.Background(), mock, testSet, 10, testSearch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if processed != 3 {
		t.Errorf("processed = %d, want 3", processed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expectations: %v", err)
	}
}

// TestRunGuardBatch_MiddleBlockFails_OthersProceed is the core regression
// test for W47-02: a SQL error on the middle block must not poison the tx,
// and the third block must still be processed.
func TestRunGuardBatch_MiddleBlockFails_OthersProceed(t *testing.T) {
	mock := newMockPool(t)
	defer mock.Close()

	mock.ExpectBeginTx(pgxdb.WriteTxOptions)
	expectBatchBind(mock)
	expectPendingFetch(mock, blockA, blockB, blockC)

	// Block A: succeeds.
	expectFullBlockSuccess(mock, blockA)

	// Block B: checkBlock fails → savepoint rollback. Without W47-02 this
	// would leave the tx in aborted state and block C would never run.
	expectNoSwapWaits(mock)
	expectBlockCheckFail(mock, blockB, errors.New("simulated 25P02 trigger"))

	// Block C: succeeds, proving the tx is still usable after B's rollback.
	expectNoSwapWaits(mock)
	expectFullBlockSuccess(mock, blockC)

	mock.ExpectCommit()
	expectGuardStateUpdate(mock)

	processed, err := RunGuardBatch(context.Background(), mock, testSet, 10, testSearch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Only A and C count as processed; B was rolled back.
	if processed != 2 {
		t.Errorf("processed = %d, want 2 (A+C, B rolled back)", processed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expectations: %v", err)
	}
}

// TestRunGuardBatch_ApplyDecisionFails_RollsBack verifies that an error in
// applyDecision triggers ROLLBACK TO SAVEPOINT and the block is not counted.
func TestRunGuardBatch_ApplyDecisionFails_RollsBack(t *testing.T) {
	mock := newMockPool(t)
	defer mock.Close()

	mock.ExpectBeginTx(pgxdb.WriteTxOptions)
	expectBatchBind(mock)
	expectPendingFetch(mock, blockA, blockB)

	// Block A: savepoint OK, check OK, applyDecision fails → rollback.
	expectSavepoint(mock, blockA)
	expectGuardCheck(mock, blockA)
	expectSecondSource(mock, blockA, testSearch.ExactMaxCandidates)
	mock.ExpectExec(`UPDATE context_blocks SET\s+guard_status`).
		WithArgs(anyArgs(7)...).
		WillReturnError(errors.New("constraint violation"))
	expectRollback(mock, blockA)

	// Block B: succeeds.
	expectNoSwapWaits(mock)
	expectFullBlockSuccess(mock, blockB)

	mock.ExpectCommit()
	expectGuardStateUpdate(mock)

	processed, err := RunGuardBatch(context.Background(), mock, testSet, 10, testSearch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if processed != 1 {
		t.Errorf("processed = %d, want 1 (only B)", processed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expectations: %v", err)
	}
}

// TestRunGuardBatch_AuditLogFails_RollsBack verifies that an audit-log
// failure also triggers savepoint rollback (atomic-per-block semantics).
// The block is NOT counted as processed.
func TestRunGuardBatch_AuditLogFails_RollsBack(t *testing.T) {
	mock := newMockPool(t)
	defer mock.Close()

	mock.ExpectBeginTx(pgxdb.WriteTxOptions)
	expectBatchBind(mock)
	expectPendingFetch(mock, blockA, blockB)

	// Block A: everything up to audit-insert succeeds, then INSERT fails.
	expectSavepoint(mock, blockA)
	expectGuardCheck(mock, blockA)
	expectSecondSource(mock, blockA, testSearch.ExactMaxCandidates)
	expectApplyDecisionClean(mock)
	expectAuditFetch(mock, blockA)
	mock.ExpectExec(`INSERT INTO context_write_log`).
		WithArgs(anyArgs(10)...).
		WillReturnError(errors.New("audit log table full"))
	expectRollback(mock, blockA)

	// Block B: succeeds — proves tx is still usable.
	expectNoSwapWaits(mock)
	expectFullBlockSuccess(mock, blockB)

	mock.ExpectCommit()
	expectGuardStateUpdate(mock)

	processed, err := RunGuardBatch(context.Background(), mock, testSet, 10, testSearch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if processed != 1 {
		t.Errorf("processed = %d, want 1 (audit-failed A not counted, B counted)", processed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expectations: %v", err)
	}
}

// TestRunGuardBatch_SavepointCreateFails_SkipsBlock verifies that an error
// at SAVEPOINT-creation time skips the block without trying to roll back.
func TestRunGuardBatch_SavepointCreateFails_SkipsBlock(t *testing.T) {
	mock := newMockPool(t)
	defer mock.Close()

	mock.ExpectBeginTx(pgxdb.WriteTxOptions)
	expectBatchBind(mock)
	expectPendingFetch(mock, blockA, blockB)

	// Block A: SAVEPOINT itself fails. No rollback (no savepoint to roll
	// back to), block is skipped, loop continues.
	mock.ExpectExec(`SAVEPOINT `+savepointName(blockA)).
		WillReturnError(errors.New("savepoint syntax error"))

	// Block B: succeeds.
	expectNoSwapWaits(mock)
	expectFullBlockSuccess(mock, blockB)

	mock.ExpectCommit()
	expectGuardStateUpdate(mock)

	processed, err := RunGuardBatch(context.Background(), mock, testSet, 10, testSearch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if processed != 1 {
		t.Errorf("processed = %d, want 1", processed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expectations: %v", err)
	}
}

// TestRunGuardBatch_BeginTxFails surfaces the pool-begin error.
func TestRunGuardBatch_BeginTxFails(t *testing.T) {
	mock := newMockPool(t)
	defer mock.Close()

	mock.ExpectBeginTx(pgxdb.WriteTxOptions).WillReturnError(errors.New("pool exhausted"))

	processed, err := RunGuardBatch(context.Background(), mock, testSet, 10, testSearch)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if processed != 0 {
		t.Errorf("processed = %d, want 0", processed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expectations: %v", err)
	}
}

// TestRunGuardBatch_BatchCompleteLogOnlyWithWork pins WHERE the batch line is
// written: after the transaction closed successfully, and ONLY for a batch
// that actually picked blocks. The empty batch closes its transaction too (it
// clears the dirty state) but stays silent — the scheduler calls this per
// tick, so an unconditional line would turn an idle guard into one log record
// per tick at 1M+ blocks. Since the Tx rollout the closing sits inside the
// pgxdb helper and the line sits behind it, which is exactly the place a
// later edit can get wrong; this test goes red for both mistakes (silent when
// work happened, loud when none did).
func TestRunGuardBatch_BatchCompleteLogOnlyWithWork(t *testing.T) {
	capture := func(t *testing.T, setup func(pgxmock.PgxPoolIface), wantProcessed int) string {
		t.Helper()
		mock := newMockPool(t)
		defer mock.Close()
		setup(mock)

		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(prev)

		processed, err := RunGuardBatch(context.Background(), mock, testSet, 10, testSearch)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if processed != wantProcessed {
			t.Errorf("processed = %d, want %d", processed, wantProcessed)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("expectations: %v", err)
		}
		return buf.String()
	}

	const batchLine = "guard: batch complete"

	empty := capture(t, func(mock pgxmock.PgxPoolIface) {
		mock.ExpectBeginTx(pgxdb.WriteTxOptions)
		expectBatchBind(mock)
		expectPendingFetch(mock)
		mock.ExpectCommit()
		expectGuardStateUpdate(mock)
	}, 0)
	if strings.Contains(empty, batchLine) {
		t.Errorf("empty batch logged the batch line, want silence: %s", empty)
	}

	worked := capture(t, func(mock pgxmock.PgxPoolIface) {
		mock.ExpectBeginTx(pgxdb.WriteTxOptions)
		expectBatchBind(mock)
		expectPendingFetch(mock, blockA)
		expectFullBlockSuccess(mock, blockA)
		mock.ExpectCommit()
		expectGuardStateUpdate(mock)
	}, 1)
	if !strings.Contains(worked, batchLine) {
		t.Errorf("processed batch did not log the batch line: %s", worked)
	}
}

// Note: the context-cancellation path inside RunGuardBatch is unchanged
// from the pre-W47-02 code and cannot be tested deterministically with
// pgxmock because pgxmock methods race against ctx.Done() — BeginTx and
// Query randomly fire-or-skip depending on goroutine scheduling. A
// real-DB integration test (W47-03) is the appropriate place to cover it.

// TestRunGuardBatch_PickBacklogRelocksTheKeptBlocks pins the pick's second
// step (issue #360): when step 1 locks more blocks than the batch limit
// (several checked types wait), the pick keeps the first limit, gives every
// lock of step 1 back (ROLLBACK TO SAVEPOINT) and locks the kept blocks
// again by row version and id; a kept block the second step reports as no
// longer waiting is not processed.
func TestRunGuardBatch_PickBacklogRelocksTheKeptBlocks(t *testing.T) {
	mock := newMockPool(t)
	defer mock.Close()

	mock.ExpectBeginTx(pgxdb.WriteTxOptions)
	expectBatchBind(mock)
	expectPickIndexReady(mock, true)
	mock.ExpectExec(`^` + regexp.QuoteMeta("SAVEPOINT "+guardPickSavepoint+"; "+guardPickNoSort) + `$`).
		WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectQuery(`CROSS JOIN LATERAL`).
		WithArgs(pgxmock.AnyArg(), 2).
		WillReturnRows(mock.NewRows([]string{"tid", "id", "type_name"}).
			AddRow("(0,1)", blockA, "knowledge").
			AddRow("(0,2)", blockB, "reference").
			AddRow("(0,3)", blockC, "knowledge"))
	mock.ExpectExec(`^ROLLBACK TO SAVEPOINT ` + guardPickSavepoint + `; RELEASE SAVEPOINT ` + guardPickSavepoint + `$`).
		WillReturnResult(pgxmock.NewResult("RELEASE", 0))
	mock.ExpectQuery(`WHERE ctid = ANY\(\$1::tid\[\]\)\s+AND id = ANY\(\$3::uuid\[\]\)`).
		WithArgs([]string{"(0,1)", "(0,2)"}, pgxmock.AnyArg(), []string{blockA, blockB}).
		WillReturnRows(mock.NewRows([]string{"id", "type_name", "waiting"}).
			AddRow(blockA, "knowledge", true).
			AddRow(blockB, "reference", false))
	expectPrepareChecks(mock, blockA)
	expectFullBlockSuccess(mock, blockA)
	mock.ExpectCommit()
	expectGuardStateUpdate(mock)

	processed, err := RunGuardBatch(context.Background(), mock, testSet, 2, testSearch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if processed != 1 {
		t.Errorf("processed = %d, want 1 (the kept block that still waits)", processed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expectations: %v", err)
	}
}

// TestRunGuardBatch_PickWithoutTheTypeIndex: while idx_guard_pending_type does
// not stand as migration 182 builds it, the pick is the one statement of the
// releases before 182 — no savepoint, no step 2 (issue #360).
func TestRunGuardBatch_PickWithoutTheTypeIndex(t *testing.T) {
	mock := newMockPool(t)
	defer mock.Close()

	mock.ExpectBeginTx(pgxdb.WriteTxOptions)
	expectBatchBind(mock)
	expectPickIndexReady(mock, false)
	mock.ExpectQuery(`ORDER BY created_at ASC\s+LIMIT \$2\s+FOR NO KEY UPDATE SKIP LOCKED$`).
		WithArgs(pgxmock.AnyArg(), 10).
		WillReturnRows(mock.NewRows([]string{"id", "type_name"}).AddRow(blockA, "knowledge"))
	expectPrepareChecks(mock, blockA)
	expectFullBlockSuccess(mock, blockA)
	mock.ExpectCommit()
	expectGuardStateUpdate(mock)

	processed, err := RunGuardBatch(context.Background(), mock, testSet, 10, testSearch)
	if err != nil || processed != 1 {
		t.Fatalf("processed = %d, err = %v; want 1, nil", processed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expectations: %v", err)
	}
}
