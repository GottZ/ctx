package pgxdb

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrRollback is the way OUT of a write transaction without a commit and
// without a failure: fn returns it, the bracket lets its deferred rollback
// run, and hands the sentinel back to the caller UNCHANGED — one line of
// errors.Is(err, pgxdb.ErrRollback) at the call site turns it into whatever
// that caller's "nothing to do" looks like.
//
// UNCHANGED is the whole point, and the reason this is not a swallowing
// helper. If the bracket answered a rollback with nil, then nil would mean
// two different things — committed, and deliberately not committed — and the
// code AFTER the bracket cannot tell them apart: post-commit metrics
// (overview/cluster.go), audit rows, notify calls all run on a transaction
// that never landed, and a closure that fills an outer variable reports a
// half-built state as success.
//
// A rollback that means something SPECIFIC keeps its own package-private
// sentinel instead (skipped because another worker holds the advisory lock,
// source type not registered, pick already released — DECISIONS.md K35/K37).
// This one carries only the generic case: leave, roll back, no error.
var ErrRollback = errors.New("pgxdb: rollback requested")

// rollbackGrace bounds the end of a transaction whose own context is already
// done: the deferred rollback, and a COMMIT under WithAwaitedCommit. It is the
// budget for one ROLLBACK or COMMIT on an open connection, not for the work
// that failed.
const rollbackGrace = 5 * time.Second

// Beginner is anything that can open a transaction: *pgxpool.Pool, *pgx.Conn
// and pgx.Tx all satisfy it, and so does a test double.
type Beginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// Stages carries the CALLER'S error texts. An empty field means: return the
// error of that stage UNWRAPPED — the form a whole group of openings uses
// today, forge/apply.go:194 among them, where a failed Begin travels back
// untouched.
//
// Why not a single generated `what`: only a minority of the transaction
// openings in this tree share one wording, so a generated text would silently
// rewrite the rest — including texts that are asserted on
// (dream/writelinks_test.go:362 requires "begin tx") and texts that operators
// grep for. Stages costs one field pair per call site and keeps every wording
// exactly where it is; the helper owns the ORDER, not the words.
type Stages struct {
	// Begin labels a failure of BeginTx, written WITHOUT the trailing
	// ": %w" — the helper appends it.
	Begin string
	// Commit labels a failure of Commit, same form as Begin.
	Commit string
}

// At builds the most common pair: "<what>: begin" and "<what>: commit".
func At(what string) Stages {
	return Stages{Begin: what + ": begin", Commit: what + ": commit"}
}

// wrap labels err with the caller's text for one stage. An empty label — and
// a nil err — return err unchanged, so errors.Is/As across the boundary sees
// exactly what the driver produced.
func wrap(label string, err error) error {
	if err == nil || label == "" {
		return err
	}
	return fmt.Errorf("%s: %w", label, err)
}

// rollbackDetached is the single exit every bracket in this file defers, so
// the two of them cannot drift apart: the ROLLBACK POLICY documented at
// WriteOpts (WithoutCancel plus rollbackGrace) holds for a probe as much as
// for a write. A rollback error is discarded on purpose — the transaction is
// being abandoned, and the reason it is abandoned is already on its way to
// the caller.
func rollbackDetached(ctx context.Context, tx pgx.Tx) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackGrace)
	defer cancel()
	_ = tx.Rollback(rctx)
}

type awaitedCommitKey struct{}

// WithAwaitedCommit marks ctx: when it is cancelled while a bracket's COMMIT is
// on its way, the answer to the COMMIT is waited for, at most rollbackGrace
// longer and never past ctx's own deadline.
// A COMMIT that is cut off on the wire may have landed, and whoever cut it
// cannot tell, so what belongs to the write (its booking, its classification)
// never follows. The request logger marks every request with it, whose client
// can leave at any moment. A ctx that ends before the COMMIT is sent rolls
// back as ever.
func WithAwaitedCommit(ctx context.Context) context.Context {
	return context.WithValue(ctx, awaitedCommitKey{}, true)
}

// Outlive returns a context with ctx's values and deadline that ends grace
// after ctx is cancelled: for the step that has to be finished once it has
// begun, whoever asked for it. stop must run when the step is over.
func Outlive(ctx context.Context, grace time.Duration) (out context.Context, stop context.CancelFunc) {
	out, cancel := context.WithCancel(context.WithoutCancel(ctx))
	end := cancel
	if deadline, ok := ctx.Deadline(); ok {
		var expire context.CancelFunc
		out, expire = context.WithDeadline(out, deadline)
		end = func() { expire(); cancel() }
	}
	left := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-out.Done():
		}
	})
	return out, func() { left(); end() }
}

// commit sends tx's COMMIT on ctx, or under WithAwaitedCommit on a context
// that has its deadline and ends rollbackGrace after its cancellation.
func commit(ctx context.Context, tx pgx.Tx) error {
	if ctx.Value(awaitedCommitKey{}) == nil || ctx.Err() != nil {
		return tx.Commit(ctx)
	}
	cctx, stop := Outlive(ctx, rollbackGrace)
	defer stop()
	return tx.Commit(cctx)
}

type openingKey struct{}

// WithOpening returns a context for ONE write: the bracket that runs on it
// (Write, WriteOpts) runs open in its transaction before fn, so what open does
// is committed with the write or not at all. An error of open ends the bracket
// as an error of fn does, unchanged. A write that runs its transaction again
// (a lost race) runs open again, on a transaction whose predecessor was rolled
// back. A read-only bracket does not run it.
//
// It is for what a write spends (a staged write's card): the caller knows it,
// and the bracket is inside the store function it calls. The context must not
// go on to what follows the write, whose brackets would run open once more.
func WithOpening(ctx context.Context, open func(context.Context, pgx.Tx) error) context.Context {
	return context.WithValue(ctx, openingKey{}, open)
}

// WriteTxOptions are the options Write opens its transaction with: READ
// COMMITTED, named (issue #547). The write transactions of this tree rely on
// it — a statement that waited for a row lock sees, in the NEXT statement's
// snapshot, what the holder committed (the tenant prune's stage delete after
// its key delete, the guard's neighbour read after its archive locks, a purge
// level after the level above it, the lock passes that re-read after their
// locks) — and before this they ran at the session's default level, which a
// role or database setting (default_transaction_isolation) could raise: under
// REPEATABLE READ a stage written while the prune's key delete waited stayed
// behind. A transaction that needs another level says so (WriteOpts).
var WriteTxOptions = pgx.TxOptions{IsoLevel: pgx.ReadCommitted}

// Write runs fn inside a read-write transaction at READ COMMITTED
// (WriteTxOptions): BeginTx, deferred rollback, fn, commit.
//
// An error from fn is passed through UNCHANGED (no %w wrapping), so
// errors.Is/As across the boundary stays intact (store.ErrPendingWriteNotFound,
// store.ErrTenantNotFound and their kind). ErrRollback travels on that same
// pass-through, which is what makes it usable as a commit-less exit.
func Write(ctx context.Context, db Beginner, s Stages, fn func(pgx.Tx) error) error {
	return WriteOpts(ctx, db, WriteTxOptions, s, fn)
}

// WriteOpts is Write with explicit pgx.TxOptions, for the sites that need an
// isolation level of their own (overview/csr.go RepeatableRead+ReadOnly).
//
// ROLLBACK POLICY: the deferred rollback runs on context.WithoutCancel(ctx),
// bounded by rollbackGrace. A rollback on an already-cancelled context makes
// pgx CLOSE the connection instead of rolling it back — at 1M-10M blocks and
// aborted requests that is connection churn instead of a return to the pool.
// store/overview_rootmap.go:359 (cappedCountTx) already detaches the rollback
// this way; what it does NOT carry is the grace bound, and that is the part
// this helper adds: WithoutCancel alone would let a rollback wait without a
// limit of its own.
//
// This buys the return-to-the-pool outcome only for a cancel that lands
// BETWEEN statements, while fn is not blocked on the wire. A cancel that
// lands MID-STATEMENT is a different case: pgx's context watcher for that
// in-flight call (DeadlineContextWatcherHandler, store.NewPool's default —
// pgconn/config.go:373-375, HandleCancel at pgconn.go:2955-2957) reacts to
// ctx.Done() of the ORIGINAL context, not the detached one, and sets a
// near-immediate socket deadline — the connection is already broken by the
// time this function's deferred rollback runs. The Rollback call itself
// still returns without an error the caller sees (its error is discarded on
// purpose, rollbackDetached above), but it lands on a connection pgx has
// marked dead, and the pool discards rather than reuses it — measured
// against PG18 on both the pre- and post-T04-4k form of the migration
// runner: conn_closed=true, pool_total_conns=0 either way (T04-4k-Prüfung
// F1). So: a cancel between statements is the case this bracket turns into a
// real ROLLBACK on a live connection; a cancel mid-statement was always
// going to cost the connection, with or without this bracket.
func WriteOpts(ctx context.Context, db Beginner, opts pgx.TxOptions, s Stages, fn func(pgx.Tx) error) error {
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return wrap(s.Begin, err)
	}
	defer rollbackDetached(ctx, tx)
	if open, ok := ctx.Value(openingKey{}).(func(context.Context, pgx.Tx) error); ok && opts.AccessMode != pgx.ReadOnly {
		if err := open(ctx, tx); err != nil {
			return err
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	return wrapCommit(s.Commit, commit(ctx, tx))
}

// commitError is the failed COMMIT of a bracket whose Stages name the commit.
// Its text is the one wrap always produced ("<label>: <driver error>") and
// Unwrap hands errors.Is/As the driver error exactly as the %w form did; the
// type only lets FailedAtCommit tell a failed COMMIT from a failure of fn.
type commitError struct {
	label string
	err   error
}

func (e *commitError) Error() string { return e.label + ": " + e.err.Error() }
func (e *commitError) Unwrap() error { return e.err }

// wrapCommit is wrap for the commit stage: same text, and an empty label
// still returns the driver error unchanged (its identity is the Stages
// promise), so only a labeled commit failure is recognisable.
func wrapCommit(label string, err error) error {
	if err == nil || label == "" {
		return err
	}
	return &commitError{label: label, err: err}
}

// FailedAtCommit reports whether err is the failed COMMIT of a Write,
// WriteOpts or Read bracket whose Stages.Commit is set. A caller needs it to
// say what a failed write left behind (issue #417): a failure inside fn
// rolled the transaction back, a COMMIT cut off on the wire may have landed.
// An unlabeled bracket's commit failure is the bare driver error and answers
// false — false means "not known to be the commit", so only ask about
// labeled brackets.
func FailedAtCommit(err error) bool {
	var ce *commitError
	return errors.As(err, &ce)
}

// Read is WriteOpts with pgx.TxOptions{AccessMode: pgx.ReadOnly}. The
// SELECT-only perimeter it opens is enforced by the database itself, which
// answers a write inside such a transaction with SQLSTATE 25006.
func Read(ctx context.Context, db Beginner, s Stages, fn func(pgx.Tx) error) error {
	return WriteOpts(ctx, db, pgx.TxOptions{AccessMode: pgx.ReadOnly}, s, fn)
}

// Probe runs fn inside a transaction that is NEVER committed: BeginTx, fn,
// then the same detached rollback the write bracket defers. The error of fn
// travels back unchanged; the rollback's own error is discarded, exactly as
// the hand-written form did.
//
// This is the shape of a SONDE — a transaction whose RESULT is the rollback.
// schemacontract.probeOneGUC (check.go, three statements: load the pgvector
// library, set a GUC transaction-local, ask pg_settings about it) needs one
// pinned backend and must not leak transaction-local state; it has five exits
// and not one commit. handler/status_db.go queryEfSearchEffective is the same
// probe for hnsw.ef_search.
//
// WHY Read DOES NOT COVER THIS: a probe's ordinary outcome is a FAILED
// statement — an unrecognized GUC is the finding, not an accident — and a
// commit on a transaction that a statement error has already aborted is
// itself an error: pgx.ErrTxCommitRollback, "commit unexpectedly resulted in
// rollback", measured against PG18 with AccessMode ReadOnly as well
// (T04-4g P1/P1-ReadOnly). A committing bracket would turn every finding into
// a failure of the whole check.
//
// begin labels a failed BeginTx the way Stages.Begin does, empty meaning the
// error travels unwrapped. There is no Commit label, because there is no
// commit — a Stages here would carry a dead field.
func Probe(ctx context.Context, db Beginner, begin string, fn func(pgx.Tx) error) error {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return wrap(begin, err)
	}
	defer rollbackDetached(ctx, tx)
	return fn(tx)
}
