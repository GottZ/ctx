package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
)

// The parallel, batched migration arm (embed-parallel, part B). A cycle runs
// as many workers as the rows that supply the vectors can keep busy
// (migrationArmWorkers); each worker runs rounds: peek the oldest pending
// blocks past the cycle's cursor that no other worker holds, take the units
// for them before any transaction (Q-I3: the first by the blocking door in
// the head group, more by the non-blocking door on the same target, never
// more than the target's slots), pick under FOR NO KEY UPDATE SKIP LOCKED, embed the
// picked blocks in ONE wire call (one text per unit), and store every vector
// in the pick's transaction. A list that fails is sent again text by text
// under the same units (the single path, which classifies and memoizes each
// block as before), so one bad text never costs the others. A cycle no longer
// waits for the ticker between full rounds: the loop starts the next cycle at
// once while the last one was full (runEmbedMigrationLoop).

// migrateFate is what a round did with one block it picked.
type migrateFate int

const (
	// fateReturned: nothing written, the block goes back to the queue at the
	// end of the transaction and a later round picks it again (it did not fit
	// the round's list: another trust class, the token budget).
	fateReturned migrateFate = iota
	fateMigrated
	fateSkipped
	fateFailed
	// fateDeferred: nothing written, and the cycle ends after the rounds in
	// flight — a condition that a later cycle settles (a follow-up target
	// busy under the held tx, Q-I3; a row not checked yet against the
	// migration's space; the migration confirmed or aborted meanwhile; a unit
	// taken away for interactive work).
	fateDeferred
)

// done reports whether the block is finished for this pass (counted, cursor
// may pass it).
func (f migrateFate) done() bool {
	return f == fateMigrated || f == fateSkipped || f == fateFailed
}

// migrateRow is one block a round picked under its transaction.
type migrateRow struct {
	id, title, content, sens, scope string
	pickedAt                        time.Time
	fate                            migrateFate
	logDone                         func()
}

// text is the text the arm embeds for the block.
func (r *migrateRow) text() string { return r.title + "\n\n" + r.content }

// estimate is the oversize gate's token estimate of the block's text (len/4,
// design/04 §4.4): the same number decides the pre-wire skip and a list's
// token budget.
func estimateTokens(textBytes int) int { return textBytes / 4 }

// migrateStop is why a cycle stopped taking rounds before its quota.
type migrateStop int

const (
	stopNone migrateStop = iota
	stopDeferred
	stopHalted
	stopError
)

// pickLedger records a cycle's picks; the cycle's cursor follows from it
// (design §4.3 cursor doctrine for parallel workers, review of part A §3): the
// cursor may pass a block only once every block picked at or before its
// created_at is done. A block that went back to the queue (returned or
// deferred) holds the cursor below itself until a round has done it, so a
// cursor never jumps over a block that a later pass would have to wrap around
// for; ties of created_at are kept (a done block with the same created_at as
// an open one does not move the cursor to it: the pick reads created_at >
// cursor).
type pickLedger struct {
	start  *time.Time           // the cursor the cycle started from
	locked map[string]struct{}  // in a round's transaction now
	open   map[string]time.Time // picked, not done (locked or back in the queue)
	done   []time.Time          // created_at of every block done this cycle
}

func newPickLedger(start *time.Time) *pickLedger {
	return &pickLedger{start: start, locked: map[string]struct{}{}, open: map[string]time.Time{}}
}

// held are the blocks other rounds hold now: a peek leaves them out (the
// in-transaction pick skips their row locks anyway, the lock-free peek does
// not see the locks).
func (l *pickLedger) held() []string {
	out := make([]string, 0, len(l.locked))
	for id := range l.locked {
		out = append(out, id)
	}
	return out
}

func (l *pickLedger) picked(id string, at time.Time) {
	l.locked[id] = struct{}{}
	l.open[id] = at
}

// settle records a block's fate after its round's transaction ended.
func (l *pickLedger) settle(id string, at time.Time, done bool) {
	delete(l.locked, id)
	if done {
		delete(l.open, id)
		l.done = append(l.done, at)
	}
}

// release takes a round's blocks off the locked set without a fate (the
// transaction rolled back): they stay open.
func (l *pickLedger) release(ids []string) {
	for _, id := range ids {
		delete(l.locked, id)
	}
}

// cursor is the newest created_at of a done block older than every open
// block, else the cycle's start cursor.
func (l *pickLedger) cursor() *time.Time {
	var floor time.Time
	hasFloor := false
	for _, at := range l.open {
		if !hasFloor || at.Before(floor) {
			floor, hasFloor = at, true
		}
	}
	best := l.start
	for _, at := range l.done {
		if hasFloor && !at.Before(floor) {
			continue
		}
		if best == nil || at.After(*best) {
			c := at
			best = &c
		}
	}
	return best
}

// drained reports whether no picked block is open.
func (l *pickLedger) drained() bool { return len(l.open) == 0 }

// migrateRun is one cycle's state, shared by its workers.
type migrateRun struct {
	s      *Scheduler
	router *dream.Router
	cfg    *config.Config
	mig    *embedmigration.Migration
	// wire carries the cycle's wire calls: it ends at the first halt, so a
	// list in flight beside a refused answer stops too.
	wire       context.Context
	cancelWire context.CancelFunc

	maxItems int       // the most units one round may take (the largest slots of the head group)
	deadline time.Time // no round starts after it

	mu       sync.Mutex
	ledger   *pickLedger
	quota    int // blocks the cycle may still do
	migrated int64
	failed   int64
	skipped  int64
	stop     migrateStop
	err      error
	sawEmpty bool // a peek found nothing past the cursor that no round held
	// lost: a pick under the transaction found nothing of what was peeked
	// (held by a foreign transaction, gone): no full cycle — the loop waits
	// its interval instead of starting the next cycle at once (review of
	// part B, finding 2).
	lost      bool
	pauseOnce sync.Once

	// gate orders the commits against a halt: a round commits under the
	// read lock after checking halted, a halt takes the write lock — after
	// the first refused answer no round commits, whatever it holds.
	gate   sync.RWMutex
	halted atomic.Bool
}

// stopWith records the first reason the cycle stops taking rounds.
func (r *migrateRun) stopWith(why migrateStop, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stop == stopNone {
		r.stop = why
	}
	if err != nil && r.err == nil {
		r.err = err
	}
}

// raiseHalt is the moment of the first refused answer: no round commits
// after it (a round in its commit finishes first — the gate's write lock
// waits for it), and the wire calls in flight end.
func (r *migrateRun) raiseHalt() {
	r.gate.Lock()
	r.halted.Store(true)
	r.gate.Unlock()
	r.cancelWire()
}

// halt is the first refused answer after its round rolled back: raiseHalt,
// the cycle stops, and the migration pauses with msg (once).
func (r *migrateRun) halt(ctx context.Context, msg string) {
	r.raiseHalt()
	r.stopWith(stopHalted, nil)
	r.pauseOnce.Do(func() { r.s.pauseMigrationModelGuard(ctx, r.mig, msg) })
}

// claim reserves up to n blocks of the quota for a round, and the peek
// position: the ledger's cursor and the blocks other rounds hold. ok is false
// when the cycle takes no more rounds.
func (r *migrateRun) claim(n int) (got int, cursor *time.Time, held []string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stop != stopNone || r.quota <= 0 || !time.Now().Before(r.deadline) || r.wire.Err() != nil {
		return 0, nil, nil, false
	}
	got = min(n, r.quota)
	r.quota -= got
	return got, r.ledger.cursor(), r.ledger.held(), true
}

// armWorkerCap is the instance's bound on the batched embed rounds in a
// transaction: a round holds one connection over its wire call (Welle-49: the
// pick's transaction holds the row locks over the embed), and a quarter of
// the pool leaves the rest to requests and the other loops. It bounds the
// workers of each arm and, through armTxSlots, the rounds of all of them
// together — the migration arm's, the backfill arm's and the dream loop's
// backfill (review of part B, finding 4: a quarter per arm let two arms hold
// half the pool). ctxd's pool has 20 connections (store.NewPool), so 5.
func (s *Scheduler) armWorkerCap() int {
	if s.pool == nil {
		return 1
	}
	return max(1, int(s.pool.Config().MaxConns)/4)
}

// armTxSlots is the instance's account of the batched embed rounds in a
// transaction (armWorkerCap of them at once). A round takes its slot after
// its units and before its transaction, and gives it back when the
// transaction has ended: a slot holder never waits for an admission (under
// its transaction every further acquire is non-blocking, Q-I3), so a round
// that waits for a slot waits only for other rounds' transactions to end —
// holding its units meanwhile (taken first, so that a round waiting for an
// admission on one target holds no slot that a round for another target
// could use).
type armTxSlots struct {
	once sync.Once
	sem  chan struct{}
}

// take waits for a slot until ctx ends; release gives it back (once).
func (a *armTxSlots) take(ctx context.Context, capacity func() int) (release func(), err error) {
	a.once.Do(func() { a.sem = make(chan struct{}, capacity()) })
	select {
	case a.sem <- struct{}{}:
		var done sync.Once
		return func() { done.Do(func() { <-a.sem }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// takeArmTx takes the instance's slot for one round's transaction.
func (s *Scheduler) takeArmTx(ctx context.Context) (release func(), err error) {
	return s.armTx.take(ctx, s.armWorkerCap)
}

// armWorkers derives an arm's parallelism from the rows that serve it
// (groupWorkers), bounded by armWorkerCap; when the bound takes workers away,
// the arm says so once (armCapNote).
func (s *Scheduler) armWorkers(arm string, chain []backends.Backend, key string, adm dispatch.Admitter) (workers, maxItems int) {
	wanted, maxItems := groupWorkers(chain, key, adm)
	capped := min(wanted, s.armWorkerCap())
	s.armCapNote(arm, wanted, capped)
	return capped, maxItems
}

// armCapNote logs, once per arm and per change, that the database pool holds
// an arm below the parallelism its rows would keep busy — at the arm's
// first cycle or turn, and again when the rows or the bound change.
func (s *Scheduler) armCapNote(arm string, wanted, workers int) {
	key := [2]int{wanted, workers}
	if wanted <= workers {
		s.armCapLogged.Delete(arm)
		return
	}
	if prev, ok := s.armCapLogged.Swap(arm, key); ok && prev.([2]int) == key {
		return
	}
	var maxConns int32
	if s.pool != nil {
		maxConns = s.pool.Config().MaxConns
	}
	slog.Info("scheduler: embed arm parallelism bounded by the database pool — fewer workers than its embed targets would keep busy",
		"arm", arm, "workers", workers, "wanted", wanted, "pool_max_conns", maxConns,
		"rounds_in_transaction_max", s.armWorkerCap())
}

// groupWorkers derives an arm's parallelism from the rows that serve it: the
// distinct targets of the chain head's group (the rows the dispatcher shares
// the load among, backends.Balanced). A target that counts slot units gets
// two workers — one whose list fills the process's share of its units, one
// that takes them over as they free, so the target does not idle while a
// worker is in its database phase; a pass-through target one, since ctx does
// not know its capacity (as before). maxItems is the most units one round may
// take: the largest share among them (unitBudget: all slots but one, at
// least one), 1 without slots.
func groupWorkers(chain []backends.Backend, key string, adm dispatch.Admitter) (workers, maxItems int) {
	usable := func(b *backends.Backend) bool { return b.ModelFor(key).Model != "" }
	sr, _ := adm.(dispatch.SlotReporter)
	maxItems = 1
	for i := range chain {
		if !usable(&chain[i]) {
			continue
		}
		members, _ := backends.Balanced(chain, i, key, usable, "")
		seen := map[string]bool{}
		for _, j := range members {
			o, err := dispatch.NormalizeOrigin(chain[j].Host)
			if err != nil || seen[o] {
				continue
			}
			seen[o] = true
			slots := 0
			if sr != nil {
				slots = sr.SlotsOf(o)
			}
			if slots > 0 {
				workers += 2
				maxItems = max(maxItems, budgetCap(slots))
			} else {
				workers++
			}
		}
		break
	}
	return max(workers, 1), maxItems
}

// runMigrationRounds runs the cycle's workers until each stops (quota spent,
// deadline passed, nothing left to pick, or a stop of the cycle) and returns
// the cycle's account.
func (s *Scheduler) runMigrationRounds(ctx context.Context, router *dream.Router, cfg *config.Config, mig *embedmigration.Migration, quota int) migrateBatchState {
	chain, _, cerr := router.EmbedChain(router.FloorSens(backends.SensPublic, store.GlobalScope))
	workers, maxItems := 1, 1
	if cerr == nil {
		workers, maxItems = s.armWorkers("migration", chain, embedmigration.ModelMapKeyEmbedNext, router.EmbedAdmit().Admitter)
	}
	workers = min(workers, quota)
	wire, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &migrateRun{
		s: s, router: router, cfg: cfg, mig: mig, wire: wire, cancelWire: cancel,
		maxItems: maxItems, deadline: time.Now().Add(embedMigrateInterval),
		ledger: newPickLedger(mig.CursorCreatedAt), quota: quota,
	}
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() { s.migrateWorker(ctx, run) })
	}
	wg.Wait()

	b := migrateBatchState{migrated: run.migrated, failed: run.failed, skipped: run.skipped, err: run.err}
	b.cursor = run.ledger.cursor()
	b.dirty = !sameCursor(b.cursor, mig.CursorCreatedAt)
	if run.sawEmpty && run.ledger.drained() && run.stop == stopNone {
		// Queue end: nothing past the cursor is pending, and no block this
		// cycle picked went back to the queue — the next pass starts from
		// the top (§4.3 wrap-around).
		b.sawQueueEnd = true
		if b.cursor != nil {
			b.cursor, b.dirty = nil, true
		}
	}
	b.full = run.stop == stopNone && !run.sawEmpty && !run.lost && run.err == nil
	return b
}

func sameCursor(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// migrateWorker runs rounds until the cycle takes no more.
func (s *Scheduler) migrateWorker(ctx context.Context, run *migrateRun) {
	defer guardPanic("embed migration worker")
	for ctx.Err() == nil {
		// Interactive work first, also in the middle of a cycle: no round
		// starts while interactive demand stands. Under Enforcing the
		// dispatcher's herald holds every background admission back, so the
		// round's first unit waits at its target; without it (kill switch,
		// partial policy — the P-Fallback of the dream and backfill arms) the
		// worker waits here until the demand clears, then goes on with the
		// cycle (before part B the cycle ended and the arm slept a tick).
		if !s.yieldToInteractive(ctx, run.deadline) {
			return
		}
		if !s.migrateRound(ctx, run) {
			return
		}
	}
}

// migrateYieldPoll is how often a worker that yields to interactive demand
// looks again (a var: tests shorten it).
var migrateYieldPoll = 100 * time.Millisecond

// yieldToInteractive waits while interactive demand stands and the dispatcher
// does not enforce (the P-Fallback); false when ctx ended or the deadline
// passed meanwhile.
func (s *Scheduler) yieldToInteractive(ctx context.Context, deadline time.Time) bool {
	for !s.enforcing() && s.interactiveDemand() > 0 {
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return false
		}
		if !sleepUnlessDone(ctx, migrateYieldPoll) {
			return false
		}
	}
	return true
}

// migratePeeked is one block of a round's peek.
type migratePeeked struct {
	id, sens, scope string
	createdAt       time.Time
	textBytes       int
}

// planRound is the part of a peek one round takes: the first block and the
// blocks after it of the same floor-adjusted sensitivity (one chain serves
// them all — a list goes only to a target every block of it may reach),
// within budget estimated tokens (the first always), at most maxItems.
func planRound(router *dream.Router, peeked []migratePeeked, budget, maxItems int) (int, backends.Sensitivity) {
	required := router.FloorSens(backends.Sensitivity(peeked[0].sens), peeked[0].scope)
	n, tokens := 0, 0
	for _, p := range peeked {
		if n >= maxItems || router.FloorSens(backends.Sensitivity(p.sens), p.scope) != required {
			break
		}
		est := estimateTokens(p.textBytes)
		if n > 0 && budget > 0 && tokens+est > budget {
			break
		}
		n++
		tokens += est
	}
	return max(n, 1), required
}

// migrateRound is one round of a worker; false ends the worker.
func (s *Scheduler) migrateRound(ctx context.Context, run *migrateRun) bool {
	want, cursor, held, ok := run.claim(run.maxItems)
	if !ok {
		return false
	}
	used := 0
	defer func() {
		run.mu.Lock()
		run.quota += want - used
		run.mu.Unlock()
	}()

	peeked, err := s.migratePeek(ctx, run.mig.ID, cursor, held, want)
	if err != nil {
		run.stopWith(stopError, err)
		return false
	}
	if len(peeked) == 0 {
		run.mu.Lock()
		run.sawEmpty = true
		run.mu.Unlock()
		return false
	}
	n, required := planRound(run.router, peeked, run.cfg.EmbedMigration.MaxTokens, want)

	// Units BEFORE the transaction (MW9/Q-I3): the peeked blocks' chain, the
	// blocking door for the first unit, the non-blocking one for more. A
	// chain error here is NOT the skip path yet — the pick re-resolves for
	// the picked blocks and writes the memo inside the held tx; without a
	// chain there is no wire call, so proceeding unit-less is safe.
	guarded := embedcache.Admission{}
	var units *batchUnits
	release := func() {}
	if chain, _, cerr := run.router.EmbedChain(required); cerr == nil {
		// Under the cycle's wire context (review of part B, finding 5): a
		// halt ends the units' run contexts — a single in flight on a unit
		// ends with the lists — and a wait for a unit.
		guarded, units, release, err = acquireBackfillUnits(run.wire, run.router.EmbedAdmit(), chain, embedmigration.ModelMapKeyEmbedNext, n, &s.bgUnits)
		if err != nil {
			if run.wire.Err() != nil {
				return false // the cycle halted or ends: no admission error
			}
			run.stopWith(stopError, fmt.Errorf("embed-migrate: admission: %w", err))
			return false
		}
	}
	defer release()
	// The instance's slot for the round's transaction (armTxSlots), after
	// the units: every arm's rounds together hold at most a quarter of the
	// pool over their wire calls.
	releaseTx, err := s.takeArmTx(run.wire)
	if err != nil {
		return false // the cycle halted or ends
	}
	defer releaseTx()

	rows, err := s.migrateRoundTx(ctx, run, cursor, max(1, units.count()), guarded, units)
	if err == nil {
		for i := range rows {
			if rows[i].fate.done() {
				used++
			}
		}
	}
	more := s.settleRound(ctx, run, rows, err)
	if more && err == nil && used == 0 && guarded.Admitter == nil {
		// Its blocks went back for want of units (migrateRows): the peeked
		// block is still held elsewhere — a moment before the next peek,
		// not a loop of peeks and picks for as long as the lock holds.
		more = sleepUnlessDone(run.wire, migrateYieldPoll)
	}
	return more
}

// settleRound books a round's blocks after its transaction: fates into the
// ledger and the counters, the deferral or the error into the cycle.
func (s *Scheduler) settleRound(ctx context.Context, run *migrateRun, rows []migrateRow, err error) bool {
	run.mu.Lock()
	if err != nil {
		ids := make([]string, len(rows))
		for i := range rows {
			ids[i] = rows[i].id
		}
		run.ledger.release(ids)
		run.mu.Unlock()
		if errors.Is(err, errMigrationServedModelMismatch) {
			run.halt(ctx, err.Error())
			return false
		}
		if errors.Is(err, errPickReleased) {
			// Nothing picked (another worker or a foreign lock holds what was
			// peeked): this worker is done, the others go on, and the cycle
			// is not full.
			run.mu.Lock()
			run.lost = true
			run.mu.Unlock()
			return false
		}
		run.stopWith(stopError, err)
		return false
	}
	deferred := false
	for i := range rows {
		r := &rows[i]
		run.ledger.settle(r.id, r.pickedAt, r.fate.done())
		switch r.fate {
		case fateMigrated:
			run.migrated++
		case fateSkipped:
			run.skipped++
		case fateFailed:
			run.failed++
		case fateDeferred:
			deferred = true
		}
	}
	run.mu.Unlock()
	for i := range rows {
		if rows[i].logDone != nil {
			rows[i].logDone()
		}
	}
	if deferred {
		run.stopWith(stopDeferred, nil)
		return false
	}
	return true
}

// migratePeek reads up to limit pending blocks past cursor that no round of
// this cycle holds (lock-free, oldest first).
func (s *Scheduler) migratePeek(ctx context.Context, migID string, cursor *time.Time, held []string, limit int) ([]migratePeeked, error) {
	args := []any{migID}
	if cursor != nil {
		args = append(args, *cursor)
	}
	args = append(args, held, limit)
	rows, err := s.pool.Query(ctx, migratePeekSQL(cursor != nil), args...)
	if err != nil {
		return nil, fmt.Errorf("embed-migrate: peek: %w", err)
	}
	defer rows.Close()
	var out []migratePeeked
	for rows.Next() {
		var p migratePeeked
		if err := rows.Scan(&p.id, &p.sens, &p.scope, &p.createdAt, &p.textBytes); err != nil {
			return nil, fmt.Errorf("embed-migrate: peek: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embed-migrate: peek: %w", err)
	}
	return out, nil
}

// migrateRoundTx is a round's transaction: pick up to limit blocks, settle the
// ones the pre-wire gates take, embed the others — as one list on the units'
// row when there are several, else one by one on the chain — and store.
// Returns the picked rows with their fates; an error rolls everything back
// (errMigrationServedModelMismatch, errPickReleased for an empty pick or a
// confirmed migration, a database error).
func (s *Scheduler) migrateRoundTx(ctx context.Context, run *migrateRun, cursor *time.Time, limit int, guarded embedcache.Admission, units *batchUnits) ([]migrateRow, error) {
	var rows []migrateRow
	var tail txTail
	gateHeld := false
	err := pgxdb.Write(ctx, s.pool, pgxdb.Stages{Begin: "embed-migrate: begin tx"}, func(tx pgx.Tx) error {
		// A swap holds the arms' rounds back (issue #666, point 1): no pick
		// while one waits for them or runs.
		may, err := armRoundMayPick(ctx, tx)
		if err != nil {
			return err
		}
		if !may {
			return errPickReleased
		}
		rows, err = s.migratePick(ctx, tx, run, cursor, limit)
		if err != nil {
			return err
		}
		// The migration must not be confirmed yet (issue #370): a confirm that
		// committed after this cycle read the row has swapped the columns, and
		// the pick above then read the swapped table — a write now would land
		// in the fresh embedding_next pair, which the rollback requires empty.
		// Read after the pick: a confirm in flight holds ACCESS EXCLUSIVE on
		// context_blocks until its commit, so the pick waited for it and this
		// read sees its status; a confirm that starts after the pick waits for
		// this transaction and swaps the column written here. (A confirm of
		// this release holds the rounds back before its swap, armRoundMayPick
		// above; the read stays for a swap by an instance of an older one.)
		unswapped, err := migrationUnswapped(ctx, tx, run.mig.ID)
		if err != nil {
			return err
		}
		deferAll := func() error {
			for i := range rows {
				rows[i].fate = fateDeferred
			}
			return errPickReleased
		}
		if !unswapped {
			return deferAll()
		}
		if err := s.migrateRows(ctx, tx, run, rows, guarded, units); err != nil {
			if errors.Is(err, errMigrationServedModelMismatch) {
				// Halt at the finding, before this round's rollback (review
				// of part B, finding 6): from here on no round commits.
				run.raiseHalt()
			}
			return err
		}
		if !slices.ContainsFunc(rows, func(r migrateRow) bool { return r.fate.done() }) {
			return errPickReleased // nothing to commit: every block goes back
		}
		if migrateBeforeCommitHook != nil {
			migrateBeforeCommitHook(rows)
		}
		open, err := migrationOpenAtCommit(ctx, tx, run.mig.ID)
		if err != nil {
			return err
		}
		if !open {
			return deferAll()
		}
		// Commit under the gate (migrateRun.gate): after a halt nothing of
		// this round is stored.
		run.gate.RLock()
		gateHeld = true
		if run.halted.Load() {
			return errPickReleased
		}
		return tail.end("embed-migrate: commit", nil)
	})
	if gateHeld {
		run.gate.RUnlock()
	}
	if err == nil {
		tail.done()
	}
	if errors.Is(err, errPickReleased) {
		if len(rows) == 0 {
			return nil, errPickReleased
		}
		// Rolled back: nothing of the round was stored. A block the round
		// had settled as done goes back as well.
		for i := range rows {
			if rows[i].fate.done() || rows[i].fate == fateReturned {
				if run.wire.Err() != nil || run.halted.Load() {
					rows[i].fate = fateDeferred
				} else {
					rows[i].fate = fateReturned
				}
			}
			rows[i].logDone = nil
		}
		return rows, nil
	}
	if err != nil {
		return rows, tail.wrap(err)
	}
	return rows, nil
}

// migrationOpenAtCommit is the last statement of a round that stores: the
// migration has not ended, and it cannot end before this transaction has. A
// round holds its transaction over a wire call, long enough for an abort, a
// purge and the create of the next migration; what it stored would then stand
// beside the next one's vectors, held to a reference of another migration
// (issue #650). An abort after this waits for the commit, so the purge or the
// create that follows it sees the vectors. The lock conflicts with the update
// of the row alone and is held for the commit, not over a wire call: a pause
// or a cycle's counters wait for no more than that.
func migrationOpenAtCommit(ctx context.Context, tx pgx.Tx, id string) (bool, error) {
	var open bool
	err := tx.QueryRow(ctx, `SELECT true FROM context_embed_migrations WHERE id = $1::uuid AND status NOT IN ($2, $3, $4) FOR SHARE`,
		id, string(embedmigration.StatusDone), string(embedmigration.StatusRolledBack), string(embedmigration.StatusAborted)).Scan(&open)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("embed-migrate: migration still open: %w", err)
	}
	return open, nil
}

// migratePick picks up to limit pending blocks past cursor under the
// transaction (FOR NO KEY UPDATE SKIP LOCKED) and books them in the ledger.
func (s *Scheduler) migratePick(ctx context.Context, tx pgx.Tx, run *migrateRun, cursor *time.Time, limit int) ([]migrateRow, error) {
	args := []any{run.mig.ID}
	if cursor != nil {
		args = append(args, *cursor)
	}
	args = append(args, limit)
	q, err := tx.Query(ctx, migratePickSQL(cursor != nil), args...)
	if err != nil {
		return nil, fmt.Errorf("embed-migrate: pick: %w", err)
	}
	var rows []migrateRow
	for q.Next() {
		var r migrateRow
		if err := q.Scan(&r.id, &r.title, &r.content, &r.sens, &r.scope, &r.pickedAt); err != nil {
			q.Close()
			return nil, fmt.Errorf("embed-migrate: pick: %w", err)
		}
		rows = append(rows, r)
	}
	q.Close()
	if err := q.Err(); err != nil {
		return nil, fmt.Errorf("embed-migrate: pick: %w", err)
	}
	if len(rows) == 0 {
		// The peeked blocks vanished under us (another worker, a concurrent
		// InvalidateEmbeddingTx / archive / lock).
		return nil, errPickReleased
	}
	run.mu.Lock()
	for i := range rows {
		run.ledger.picked(rows[i].id, rows[i].pickedAt)
	}
	run.mu.Unlock()
	return rows, nil
}

// migrateRows decides every picked block of a round under its transaction:
// the pre-wire gates first (no chain for the block's sensitivity, the
// oversize estimate — memos, no unit), then the wire for the rest: one list
// on the units' row for the blocks that share the first one's chain and fit
// the token budget, the single path for a list of one; a block that does not
// fit the list goes back to the queue.
func (s *Scheduler) migrateRows(ctx context.Context, tx pgx.Tx, run *migrateRun, rows []migrateRow, guarded embedcache.Admission, units *batchUnits) error {
	cfg, mig, router := run.cfg, run.mig, run.router
	var list []int
	var listReq backends.Sensitivity
	var listChain []backends.Backend
	listTokens := 0
	outage := false
	for i := range rows {
		r := &rows[i]
		// Chain re-resolve for THE picked block with its floor-adjusted
		// sensitivity (identical to backfill — the gate table binds the
		// chain to the block, never the peek). An empty chain is the
		// sensitivity_ineligible skip (§4.4/§5 Bruchpfad 3): memo with
		// infinity, NEVER escalation across the trust border — but only
		// when the pool has an embed chain at all. The per-cycle Model-Guard
		// pauses the migration when even the SensPublic chain is empty, and
		// a reload can still take every embed row away after it (an eject
		// profile, the rows switched off; review bot on #657): then no block
		// has a chain, none is at fault, and a memo with infinity would drop
		// it from the migration for good. The trust ceilings of one pool
		// snapshot tell the two apart; the block is deferred (the cycle ends,
		// the next one's guard pauses while the outage lasts), and a chain
		// that fails although the ceilings admit the block (a reload between
		// the two reads) sends it back to the queue — no memo either way.
		required := router.FloorSens(backends.Sensitivity(r.sens), r.scope)
		ceiling := router.EmbedCeiling()
		if ceiling < 0 {
			r.fate = fateDeferred
			outage = true
			continue
		}
		chain, _, chainErr := router.EmbedChain(required)
		if chainErr != nil && required.Rank() <= ceiling {
			r.fate = fateReturned
			continue
		}
		if chainErr != nil {
			msg := store.NormalizeEmbedError(store.EmbedFailureSensitivityIneligible,
				fmt.Sprintf("no eligible embed backend for sensitivity %q", required))
			if ferr := store.RecordEmbedFailureForMigration(ctx, tx, r.id, mig.ID,
				store.EmbedFailureSensitivityIneligible, msg,
				cfg.EmbedMigration.BackoffBase, cfg.EmbedMigration.BackoffCap); ferr != nil {
				return fmt.Errorf("embed-migrate: sensitivity memo: %w", ferr)
			}
			r.fate = fateSkipped
			id := r.id
			r.logDone = func() {
				slog.Warn("scheduler: embed migration skip — no eligible backend for block sensitivity, memoized",
					"block_id", id, "sensitivity", string(required))
			}
			continue
		}
		// Oversize-Gate VOR dem Wire-Call (§4.4): conservative len/4
		// estimate, skip WITHOUT spending a wire call, memo with infinity.
		// MaxTokens<=0 disables (explicit opt-out).
		est := estimateTokens(len(r.text()))
		if maxTokens := cfg.EmbedMigration.MaxTokens; maxTokens > 0 && est > maxTokens {
			msg := store.NormalizeEmbedError(store.EmbedFailureOversize, store.OversizeEstimateMessage(est, maxTokens))
			if ferr := store.RecordEmbedFailureForMigration(ctx, tx, r.id, mig.ID,
				store.EmbedFailureOversize, msg,
				cfg.EmbedMigration.BackoffBase, cfg.EmbedMigration.BackoffCap); ferr != nil {
				return fmt.Errorf("embed-migrate: oversize memo: %w", ferr)
			}
			r.fate = fateSkipped
			id := r.id
			r.logDone = func() {
				slog.Warn("scheduler: embed migration oversize pre-check — skipped, memoized",
					"block_id", id, "estimated_tokens", est, "max_tokens", maxTokens)
			}
			continue
		}
		switch {
		case len(list) == 0:
			list, listReq, listChain, listTokens = []int{i}, required, chain, est
		case required == listReq && (cfg.EmbedMigration.MaxTokens <= 0 || listTokens+est <= cfg.EmbedMigration.MaxTokens):
			list = append(list, i)
			listTokens += est
		default:
			r.fate = fateReturned // another chain or past the budget: a later round
		}
	}
	if outage {
		slog.Warn("scheduler: embed migration round deferred — the pool snapshot has no embed backend (a reload after the cycle's guard); nothing memoized",
			"migration_id", mig.ID, "blocks", len(rows))
	}
	if len(list) == 0 {
		units.trim(0)
		return nil
	}
	if guarded.Admitter == nil {
		// The round took no units: the block it peeked has no chain, and its
		// pick took others (another round or a foreign transaction holds the
		// peeked block). Without an admitter the wire call fails (I-D1) and
		// would memoize a healthy block (review of #657, round 2, finding
		// 2): the blocks go back to the queue, and a later round serves them
		// with units.
		for _, i := range list {
			rows[i].fate = fateReturned
		}
		return nil
	}
	member := unitsMember(listChain, embedmigration.ModelMapKeyEmbedNext, units)
	if len(list) > 1 && member < 0 {
		// The units stand on a target outside this chain's head group (the
		// picked blocks are not the peeked ones): the first block goes the
		// single way (the guard tries its targets without waiting), the
		// others go back to the queue.
		for _, i := range list[1:] {
			rows[i].fate = fateReturned
		}
		list = list[:1]
	}
	units.trim(len(list))
	if len(list) == 1 {
		return s.migrateSingle(ctx, tx, run, &rows[list[0]], listReq, listChain, guarded)
	}
	return s.migrateList(ctx, tx, run, rows, list, listReq, listChain, member, guarded, units)
}

// unitsMember is the chain index of the row the units stand on, when that
// row is a member of the chain head's group for key (backends.Balanced: the
// rows the dispatcher shares the load among); -1 otherwise.
func unitsMember(chain []backends.Backend, key string, units *batchUnits) int {
	if units == nil {
		return -1
	}
	usable := func(b *backends.Backend) bool { return b.ModelFor(key).Model != "" }
	for i := range chain {
		if !usable(&chain[i]) {
			continue
		}
		members, _ := backends.Balanced(chain, i, key, usable, "")
		for _, j := range members {
			if o, err := dispatch.NormalizeOrigin(chain[j].Host); err == nil && o == units.origin {
				return j
			}
		}
		return -1
	}
	return -1
}

// migrateList embeds the blocks rows[list] in ONE wire call on chain[member]
// under the round's units (one per block) and stores every vector — or, when
// the list fails, sends them again one by one under the same units (the
// single path: each block classified and memoized on its own, so a text the
// endpoint refuses does not cost the others). A refused answer pauses the
// migration and nothing is stored; an abort of a unit (preempt, reap) or of
// the cycle defers the blocks.
func (s *Scheduler) migrateList(ctx context.Context, tx pgx.Tx, run *migrateRun, rows []migrateRow, list []int,
	required backends.Sensitivity, chain []backends.Backend, member int, guarded embedcache.Admission, units *batchUnits) error {
	mig, router, key := run.mig, run.router, embedmigration.ModelMapKeyEmbedNext
	texts := make([]string, len(list))
	ids := make([]string, len(list))
	scopes := make([]string, len(list))
	for k, i := range list {
		texts[k], ids[k], scopes[k] = rows[i].text(), rows[i].id, rows[i].scope
	}
	served := &chain[member]
	listCtx, callID := callarchive.WithSite(run.wire, "embed-migrate", documentEmbedSite(required, texts, ids, scopes))
	vecs, att, err := embedcache.EmbedBatchOn(listCtx, served, key, texts, embed.PrefixDocument,
		embedcache.ReportFunc(router.Report), units.leases, units.runCtxs)
	logServed := served
	if err != nil {
		logServed = nil
	}
	// "" → NULL: background, no request-bound caller (T35b). One row for the
	// one wire call, every block id attached.
	llm.LogEmbedWire(s.pool, "embed-migrate", key, required, logServed, []embedcache.WireAttempt{att}, ids, err, "", guarded.Class, callID)
	if errors.Is(err, embed.ErrRegisterDimensions) {
		// The endpoint answered with another model under to_model's name
		// (H1a): the guard's pause, with the answer's length.
		return fmt.Errorf("%w: model guard: %w", errMigrationServedModelMismatch, err)
	}
	if err != nil {
		if att.Class == "preempted" || att.Class == "reaped" || att.Class == backends.ClassBusy.String() || run.wire.Err() != nil || ctx.Err() != nil {
			// A unit was taken away (interactive work), a ctx peer answered
			// busy (a capacity answer, F-W10 — no failure of the blocks), or
			// the cycle ends: the blocks wait for a later cycle, nothing is
			// memoized.
			slog.Info("scheduler: embed migration list aborted — its blocks wait for a later cycle", "blocks", len(ids), "class", att.Class, "error", err)
			for _, i := range list {
				rows[i].fate = fateDeferred
			}
			return nil
		}
		// The list failed as a whole (llama.cpp: 400 for one text past its
		// slot, 500 for a crash): every block once more on its own, under
		// the units the list held.
		for _, i := range list {
			if err := s.migrateSingle(ctx, tx, run, &rows[i], required, chain, guarded); err != nil {
				return err
			}
			if rows[i].fate == fateDeferred || rows[i].fate == fateFailed {
				// Deferred, or the endpoint that failed the whole list failed
				// this block alone as well (a wire-class failure, not an
				// oversize one): it is down — the other blocks wait for a
				// later cycle instead of each earning a failure memo (review
				// of part B, finding 8).
				for _, j := range list {
					if rows[j].fate == fateReturned {
						rows[j].fate = fateDeferred
					}
				}
				return nil
			}
		}
		return nil
	}
	servedModel := served.ModelFor(key).Model
	if err := migrationServedNets(served, servedModel, mig); err != nil {
		return err
	}
	for k, i := range list {
		fate, err := s.storeMigratedRound(ctx, tx, run, rows[i].id, served, servedModel, vecs[k])
		if err != nil {
			return err
		}
		rows[i].fate = fate
		if fate == fateMigrated {
			id := rows[i].id
			rows[i].logDone = func() {
				slog.Info("scheduler: embedding migrated", "block_id", id, "model", servedModel, "list", len(list))
			}
		} else {
			for _, j := range list[k+1:] {
				rows[j].fate = fateDeferred
			}
			return nil
		}
	}
	return nil
}

// storeMigratedRound stores one vector through storeMigrated (the row checks'
// gate): migrated, or deferred when the serving configuration may not store
// yet.
func (s *Scheduler) storeMigratedRound(ctx context.Context, tx pgx.Tx, run *migrateRun, blockID string, b *backends.Backend, model string, vec []float32) (migrateFate, error) {
	err := s.storeMigrated(ctx, tx, run.mig, blockID, b, model, vec)
	if errors.Is(err, errPickReleased) {
		return fateDeferred, nil
	}
	if err != nil {
		return fateReturned, err
	}
	return fateMigrated, nil
}

// migrationServedNets is the per-block net behind the per-cycle guard: the
// row that ACTUALLY answered resolved to_model under embed_next, and has the
// register row of the snapshot (migration 200). Either refusal pauses the
// migration and nothing is stored (§4.2, fail-closed).
func migrationServedNets(served *backends.Backend, servedModel string, mig *embedmigration.Migration) error {
	if servedModel != mig.ToModel {
		// A FAILOVER link that resolves a foreign model under embed_next
		// (the cycle guard only pins the chain head).
		return fmt.Errorf("%w: model guard: resolved %q, expected %q (serving backend %s)",
			errMigrationServedModelMismatch, servedModel, mig.ToModel, served.Name)
	}
	if _, ok := served.EmbedProfile(servedModel); !ok {
		// The chain of this block came from a snapshot without to_model's
		// row, so the document went out under the built-in prefix.
		return fmt.Errorf("%w: %s", errMigrationServedModelMismatch,
			migrationRegisterGuardMessage(servedModel, served.Name))
	}
	return nil
}

// migrateSingle is the single path for one picked block under the round's
// transaction (the arm before part B, per block): EmbedChain over the
// block's chain with the round's guard — the held units first, the
// non-blocking door for everything else — the per-block nets, and the store
// or the memo.
func (s *Scheduler) migrateSingle(ctx context.Context, tx pgx.Tx, run *migrateRun, r *migrateRow,
	required backends.Sensitivity, chain []backends.Backend, guarded embedcache.Admission) error {
	cfg, mig, router := run.cfg, run.mig, run.router
	// pool=nil: document embeddings never enter the query cache (§4.3).
	// Role parameter is the model_map KEY embed_next — the chain itself was
	// resolved over RoleEmbed above (§4.2 Rollensemantik).
	text := r.text()
	callCtx, callID := callarchive.WithSite(run.wire, "embed-migrate", documentEmbedSite(required, []string{text}, []string{r.id}, []string{r.scope}))
	vec, served, attempts, wired, err := embedcache.EmbedChain(
		callCtx, nil, chain, embedmigration.ModelMapKeyEmbedNext, text, embed.PrefixDocument,
		embedcache.ReportFunc(router.Report), guarded)
	if wired {
		// "" → NULL: background, no request-bound caller (T35b).
		llm.LogEmbedWire(s.pool, "embed-migrate", embedmigration.ModelMapKeyEmbedNext, required, served, attempts,
			[]string{r.id}, err, "", guarded.Class, callID)
	} else if err != nil {
		llm.RecordRejection(s.pool, "embed-migrate", err, guarded.Class)
	}
	if errors.Is(err, embed.ErrRegisterDimensions) {
		// The endpoint answered with another model under to_model's name
		// (H1a): no memo per block — every block would meet the same
		// endpoint — but the guard's pause, with the answer's length.
		return fmt.Errorf("%w: model guard: %w", errMigrationServedModelMismatch, err)
	}
	if refused := modelMismatchAttempt(attempts); refused != "" {
		// The same refusal on an earlier link: the chain went on past it
		// (model_mismatch is a failover class, review finding M2) and a
		// later row answered or failed otherwise. The arm does not take
		// that way round — the vector of a fallback row would hide a broken
		// arming until the confirm — it pauses as above and stores nothing.
		return fmt.Errorf("%w: model guard: backend %s answered %q with a length its register row rules out (attempt class %s) — "+
			"the endpoint serves another model under this name; nothing of this block was stored",
			errMigrationServedModelMismatch, refused, mig.ToModel, backends.ClassModelMismatch)
	}
	if err != nil {
		if run.wire.Err() != nil && ctx.Err() == nil {
			r.fate = fateDeferred // the cycle halted beside this call
			return nil
		}
		if taken := unitTaken(attempts); taken != "" {
			// The dispatcher took the unit (issue #661): the block waits for
			// a later cycle as the blocks of a list whose unit was taken do
			// (migrateList) — no memo, no failed count.
			slog.Info("scheduler: embed migration single aborted — the block waits for a later cycle", "block_id", r.id, "class", taken, "error", err)
			r.fate = fateDeferred
			return nil
		}
		fate, werr := s.migrateWireFailure(ctx, tx, cfg, mig, r.id, err)
		r.fate = fate
		if fate == fateSkipped || fate == fateFailed {
			id, wireErr := r.id, err
			class := "oversize"
			if fate == fateFailed {
				class = "wire"
			}
			r.logDone = func() {
				slog.Warn("scheduler: embed migration embed failed — memoized", "block_id", id, "class", class, "error", wireErr)
			}
		}
		return werr
	}
	servedModel := served.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
	if err := migrationServedNets(served, servedModel, mig); err != nil {
		return err
	}
	// StoreEmbeddingNext within the pick tx (pgxdb.Execer), from a
	// configuration checked against the migration's space only
	// (embed_migrate_rows.go; a configuration that may not store yet: the
	// block waits). The serving pair (embedding/embed_model) is untouched —
	// the live space stays byte-identical until the cutover (§4.5 option c).
	fate, err := s.storeMigratedRound(ctx, tx, run, r.id, served, servedModel, vec)
	if err != nil {
		return err
	}
	r.fate = fate
	if fate == fateMigrated {
		id := r.id
		r.logDone = func() { slog.Info("scheduler: embedding migrated", "block_id", id, "model", servedModel) }
	}
	return nil
}

// unitTaken names the dispatcher's abort that ended a single's embed walk:
// "preempted" (its unit went to interactive work) or "reaped" (the unit
// outlived lease_max_age); "" when the walk ended otherwise. EmbedChain makes
// such an attempt the walk's last (the §4.4c abort rule). It is no failure of
// the block, whether the unit was taken in flight or while it waited idle for
// a retry after a failed list: the round's guard hands its units out without
// reading their state (txGuardAdmitter), and an idle unit of a later retry is
// the youngest background lease of its target, the first one a preempt takes
// (issue #661). Both arms defer the block on it.
func unitTaken(attempts []embedcache.WireAttempt) string {
	if len(attempts) == 0 {
		return ""
	}
	switch c := attempts[len(attempts)-1].Class; c {
	case llmlog.AbortPreempted, llmlog.AbortReaped:
		return c
	}
	return ""
}

// migrateBeforeCommitHook, when set (tests), runs in a round's transaction
// after its vectors are written and before the commit gate.
var migrateBeforeCommitHook func(rows []migrateRow)
