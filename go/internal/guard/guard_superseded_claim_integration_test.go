//go:build integration

// Migration 201, the archive verdict's claim (guard.claimArchivePair): the
// neighbour an archive names must still be a candidate when the archive is
// written, superseded by no block other than the checked one, and stay so to
// the batch's commit. Every way a block becomes superseded — a declaration,
// a dream guess (also one whose weighted confidence leaves the pointer
// unset), the confirm of a weak guess — is met by a lock the claim takes
// without waiting:
//
//   - TestGuardSupersededBetweenCheckAndClaim: a supersede that commits, or
//     is in flight, between the check and the archive leaves the block
//     pending, and the run waits for nobody;
//   - TestGuardSupersedeAfterTheClaimWaitsForTheRun: a supersede that starts
//     after the claim waits for the run's commit;
//   - TestGuardOwnPinBetweenCheckAndClaim: a pin on a supersedes link between
//     the checked block and the neighbour, in either direction, that commits
//     or is in flight between the check and the archive leaves the block
//     pending, and the next run records the pair clean (issue #648);
//   - TestGuardSupersededDefinitionMatchesTheQuery: the check's predicate
//     excludes, and the claim refuses, exactly the blocks the query side
//     treats as superseded; the claim refuses a pinned pair as well.
//
// Fixtures through the production write paths (sp201Fixture,
// guard_superseded_integration_test.go).
//
//	go test -tags=integration -p 1 ./internal/guard/ -run 'TestGuardSuperseded|TestGuardSupersedeAfter' -count=1 -v
package guard_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// in runs fn with the fixture's writes going to scope.
func (f *sp201Fixture) in(scope string, fn func()) {
	old := f.scope
	f.scope = scope
	defer func() { f.scope = old }()
	fn()
}

// sp201Standing is a guard run over one fixture's pending blocks that stands
// still at a statement of its own (stopTracer) until released.
type sp201Standing struct {
	tr   *stopTracer
	done chan sp201RunResult
}

// sp201RunResult is what RunGuardBatchDeferring answered: the blocks the run
// processed and the verdicts it deferred — a claim that refuses leaves its
// block deferred, one that fails leaves it neither, and only the count tells
// the scheduler to keep the guard pending for its next tick (issue #555).
type sp201RunResult struct {
	n        int
	deferred int64
	err      error
}

func (f *sp201Fixture) standAt(sqlPart, id string, atStart bool, search guard.Search) *sp201Standing {
	f.t.Helper()
	tr := newStopTracer(sqlPart, id, atStart)
	pool := tracedPool(f.t, f.pool, tr)
	// A test that fails while the run stands releases it, so the pool's
	// cleanup does not wait for the standing connection.
	f.t.Cleanup(func() {
		select {
		case <-tr.release:
		default:
			close(tr.release)
		}
	})
	done := make(chan sp201RunResult, 1)
	go func() {
		n, deferred, err := guard.RunGuardBatchDeferring(context.Background(), pool, f.set, 50, search)
		done <- sp201RunResult{n, deferred, err}
	}()
	tr.waitReached(f.t)
	return &sp201Standing{tr: tr, done: done}
}

// release lets the standing run go on; a second call does nothing. Called
// from the test's goroutine and its cleanups only.
func (s *sp201Standing) release() {
	select {
	case <-s.tr.release:
	default:
		close(s.tr.release)
	}
}

// finish releases the run and returns its result; it fails the test when the
// run does not finish within 10 s (it waits for another transaction).
func (s *sp201Standing) finish(t *testing.T) sp201RunResult {
	t.Helper()
	s.release()
	select {
	case r := <-s.done:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("the guard run did not finish within 10 s after its release: it waits for another transaction")
		return sp201RunResult{}
	}
}

// sp201Untouched reads whether the guard left no trace on id: not archived,
// no verdict, no audit row.
func (f *sp201Fixture) untouched(id string) bool {
	f.t.Helper()
	var ok bool
	if err := f.pool.QueryRow(context.Background(),
		`SELECT NOT is_archived AND (metadata->>'guard_checked_at') IS NULL
		        AND NOT EXISTS (SELECT 1 FROM context_write_log w WHERE w.block_id = cb.id)
		   FROM context_blocks cb WHERE id = $1::uuid`, id).Scan(&ok); err != nil {
		f.t.Fatal(err)
	}
	return ok
}

// sp201HoldBefore is a pgx tracer that holds the first statement matching
// match before it is sent, with every lock its transaction took so far,
// until release is closed (reached is closed when it stands).
type sp201HoldBefore struct {
	match            func(sql string) bool
	reached, release chan struct{}
	once             sync.Once
}

func (h *sp201HoldBefore) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if h.match(d.SQL) {
		h.once.Do(func() {
			close(h.reached)
			<-h.release
		})
	}
	return ctx
}

func (h *sp201HoldBefore) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// sp201ReconcileLock is the first statement of store.ReconcileSupersedesTargets:
// it locks the targets, C among them, FOR NO KEY UPDATE.
func sp201ReconcileLock(sql string) bool {
	return strings.Contains(sql, "WHERE id = ANY($1::uuid[])") && strings.Contains(sql, "ORDER BY id") &&
		strings.Contains(sql, "FOR NO KEY UPDATE")
}

// TestGuardSupersededBetweenCheckAndClaim: the run stands right after its
// check has answered N near_duplicate against C, the neighbour still live and
// unsuperseded in the check's snapshot. Then C becomes superseded — committed
// before the run goes on, or in flight while it goes on: a declaration and a
// confirm held at their COMMIT (C's row, the link row locked), a dream guess
// held after its link insert and before its reconcile locks C, so only the
// scope's guess lock keeps it out. The run must neither archive N against C
// nor wait: N stays pending without a verdict, and the next run checks it
// without C. A guess puts C and its superseder in the other scope of N's
// tenant: the guess lock the archive takes for N's own scope (issue #284)
// does not cover C's.
func TestGuardSupersededBetweenCheckAndClaim(t *testing.T) {
	for i, c := range []struct {
		name     string
		other    bool // C and D in the tenant's second scope
		weak     bool // a weak guess D → C before N's check, confirmed later
		inFlight func(sql string) bool
		before   func(sql string) bool // held before this statement instead of at the COMMIT
		act      func(f *sp201Fixture, pool *pgxpool.Pool, c, d string) error
	}{
		{name: "declaration committed", act: func(f *sp201Fixture, p *pgxpool.Pool, c, _ string) error {
			_, err := f.declare(p, "D", "knowledge", c, nil)
			return err
		}},
		{name: "declaration in flight", inFlight: func(sql string) bool { return strings.Contains(sql, "INSERT INTO context_dream_links") },
			act: func(f *sp201Fixture, p *pgxpool.Pool, c, _ string) error {
				_, err := f.declare(p, "D", "knowledge", c, nil)
				return err
			}},
		{name: "guess committed", other: true, act: func(f *sp201Fixture, p *pgxpool.Pool, c, d string) error {
			return f.guess(p, d, c, 0.9, 0.75)
		}},
		{name: "guess in flight", other: true, before: sp201ReconcileLock,
			act: func(f *sp201Fixture, p *pgxpool.Pool, c, d string) error { return f.guess(p, d, c, 0.9, 0.75) }},
		{name: "confirm committed", weak: true, act: func(f *sp201Fixture, p *pgxpool.Pool, c, d string) error {
			return f.confirm(p, d, c)
		}},
		{name: "confirm in flight", weak: true, inFlight: func(sql string) bool { return strings.Contains(sql, "SET pinned = true") },
			act: func(f *sp201Fixture, p *pgxpool.Pool, c, d string) error { return f.confirm(p, d, c) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newSP201Fixture(t, "sp201-race", int64(2030+i))
			v := epVec(f.rng)
			var cid, did string
			scope := f.scope
			if c.other {
				scope = f.scope + "-b"
			}
			f.in(scope, func() {
				cid = f.write("C", "knowledge", v)
				if c.name != "declaration committed" && c.name != "declaration in flight" {
					did = f.write("D", "knowledge", epVec(f.rng))
				}
				if c.weak {
					f.mustGuess(did, cid, 0.5, 1)
				}
			})
			f.run(guard.SearchDefaultForTest)
			n := f.write("N", "knowledge", v)

			run := f.standAt("ctx_guard_check", n, false, guard.SearchIndexForTest)
			var hold *testdb.CommitHold
			var before *sp201HoldBefore
			actDone := make(chan error, 1)
			f.in(scope, func() {
				pool := f.pool
				switch {
				case c.inFlight != nil:
					pool, hold = testdb.HoldCommitPool(t, f.dsn, c.inFlight)
				case c.before != nil:
					before = &sp201HoldBefore{match: c.before, reached: make(chan struct{}), release: make(chan struct{})}
					pool = tracedPool(t, f.pool, before)
					t.Cleanup(func() {
						select {
						case <-before.release:
						default:
							close(before.release)
						}
					})
				}
				// Cleanups run last-registered first: registered after the
				// writer's pool and hold, this one lets the standing run go on
				// before they release the writer and close its pool — which
				// waits for the writer's connection. A test that fails while
				// the run stands (a writer that waits for it, a hold.Wait that
				// times out) thus ends with both let go instead of hanging.
				t.Cleanup(run.release)
				go func() { actDone <- c.act(f, pool, cid, did) }()
				switch {
				case hold != nil:
					hold.Wait(t)
					return
				case before != nil:
					select {
					case <-before.reached:
					case <-time.After(10 * time.Second):
						t.Fatal("the supersede of C never reached the statement it is held before")
					}
					return
				}
				select {
				case err := <-actDone:
					if err != nil {
						t.Fatalf("supersede of C: %v", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the supersede of C waits for the standing guard run")
				}
			})
			r := run.finish(t)
			if hold != nil || before != nil {
				if hold != nil {
					hold.Release()
				} else {
					close(before.release)
				}
				if err := <-actDone; err != nil {
					t.Fatalf("supersede of C (in flight): %v", err)
				}
			}
			if r.err != nil {
				t.Fatalf("guard run: %v", r.err)
			}
			// A refusing claim defers N; a claim that fails (an error) would
			// leave N untouched too, but count no deferral, and the scheduler
			// would not keep the guard pending for its next tick.
			if r.n != 0 || r.deferred != 1 {
				t.Errorf("the run that met the supersede of C processed %d and deferred %d, want 0 and 1", r.n, r.deferred)
			}
			if !f.untouched(n) {
				t.Errorf("N after the run that met the supersede of C: %+v (processed %d), want pending without a verdict", f.verdict(n), r.n)
			}
			if processed, _ := f.run(guard.SearchDefaultForTest); processed != 1 {
				t.Fatalf("next run processed %d, want N", processed)
			}
			if got := f.verdict(n); got.archived || got.match == "C" || got.decision != "clean" {
				t.Errorf("N after the next run: %s, want clean, not against C", got)
			}
		})
	}
}

// TestGuardSupersedeAfterTheClaimWaitsForTheRun: the run has claimed and
// archived N against C and stands before N's audit insert. A supersede of C
// that starts now — a declaration (it locks C) or the confirm of a weak guess
// (it locks the link row, not C) — waits for the run's commit instead of
// committing under it: the archive takes effect against a live C, and the
// supersede comes after it. No deadlock either way.
func TestGuardSupersedeAfterTheClaimWaitsForTheRun(t *testing.T) {
	for i, c := range []struct {
		name string
		weak bool
		act  func(f *sp201Fixture, c, d string) error
	}{
		{"declaration", false, func(f *sp201Fixture, c, _ string) error {
			_, err := f.declare(f.pool, "D", "knowledge", c, nil)
			return err
		}},
		{"confirm of a weak guess", true, func(f *sp201Fixture, c, d string) error { return f.confirm(f.pool, d, c) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newSP201Fixture(t, "sp201-after", int64(2040+i))
			ctx := context.Background()
			v := epVec(f.rng)
			cid := f.write("C", "knowledge", v)
			var did string
			if c.weak {
				did = f.write("D", "knowledge", epVec(f.rng))
				f.mustGuess(did, cid, 0.5, 1)
			}
			f.run(guard.SearchDefaultForTest)
			n := f.write("N", "knowledge", v)

			actDone := make(chan struct{})
			var actErr error
			started := false
			cfg, err := pgxpool.ParseConfig(f.dsn)
			if err != nil {
				t.Fatal(err)
			}
			cfg.MaxConns = 1
			cfg.ConnConfig.Tracer = &g284Before{before: atAuditInsertOf(n, func(pid uint32) {
				started = true
				go func() {
					defer close(actDone)
					actErr = c.act(f, cid, did)
				}()
				if !waitedOn(t, f.pool, pid, actDone) {
					t.Errorf("the %s of C did not wait for the run that archives N against C", c.name)
				}
			})}
			runPool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(runPool.Close)
			_, runErr := guard.RunGuardBatch(ctx, runPool, f.set, 50, guard.SearchIndexForTest)
			if !started {
				t.Fatal("the run never reached N's audit insert")
			}
			<-actDone
			if runErr != nil || actErr != nil {
				t.Errorf("run = %v, %s = %v (deadlock: %v), want both through", runErr, c.name, actErr, deadlock(actErr))
			}
			if got, want := f.verdict(n), (sp201Want{"near_duplicate", "C", "archived_dup", true}); got != want {
				t.Errorf("N: %s, want %s", got, want)
			}
		})
	}
}

// rewrite stores a new text of the block of role under its title, in the
// fixture's scope, and vec as the vector of that text: the block is pending
// for the guard again with the same id (a content change drops
// guard_checked_at and marks the old vector stale until the new one).
func (f *sp201Fixture) rewrite(id string, vec []float32) {
	f.t.Helper()
	ctx := context.Background()
	role := f.roles[id]
	b, err := store.UpsertBlock(ctx, f.pool, "ep381", sp201Title(role), "second body of "+role, nil, nil,
		f.scope, true, store.SensitivityWrite{}, "knowledge")
	if err != nil {
		f.t.Fatalf("rewrite %s: %v", role, err)
	}
	if b.ID != id {
		f.t.Fatalf("rewrite %s: wrote block %s, want the same block %s", role, b.ID, id)
	}
	if err := store.StoreEmbedding(ctx, f.pool, id, "ep381-model", vec); err != nil {
		f.t.Fatalf("embed %s: %v", role, err)
	}
}

// guardTrace reads what the guard left on id: whether the block is pending
// (live, no guard_checked_at) and how many audit rows of the guard it has —
// the rows with the thresholds in their metadata, not dream's own (a block
// that guessed a supersede, or whose guess was resolved, carries those).
func (f *sp201Fixture) guardTrace(id string) (pending bool, rows int) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(),
		`SELECT NOT is_archived AND (metadata->>'guard_checked_at') IS NULL,
		        (SELECT count(*)::int FROM context_write_log w WHERE w.block_id = cb.id AND w.metadata ? 'threshold_duplicate')
		   FROM context_blocks cb WHERE id = $1::uuid`, id).Scan(&pending, &rows); err != nil {
		f.t.Fatal(err)
	}
	return pending, rows
}

// lastVerdict is verdict for a block the guard may have checked before: its
// latest audit row of the guard, and the block's guard_status and archive
// flag.
func (f *sp201Fixture) lastVerdict(id string) sp201Want {
	f.t.Helper()
	var (
		v sp201Want
		m string
	)
	if err := f.pool.QueryRow(context.Background(),
		`SELECT coalesce(wl.decision, ''), coalesce(wl.matched_block_id::text, ''), coalesce(cb.guard_status, ''), cb.is_archived
		   FROM context_blocks cb
		   LEFT JOIN LATERAL (SELECT w.decision, w.matched_block_id FROM context_write_log w
		                       WHERE w.block_id = cb.id AND w.metadata ? 'threshold_duplicate'
		                       ORDER BY w.created_at DESC, w.id DESC LIMIT 1) wl ON true
		  WHERE cb.id = $1::uuid`, id).Scan(&v.decision, &m, &v.status, &v.archived); err != nil {
		f.t.Fatalf("verdict of %s: %v", id, err)
	}
	v.match = f.roles[m]
	return v
}

// link reads the supersedes link src → target: whether it exists and is
// pinned.
func (f *sp201Fixture) link(src, target string) (exists, pinned bool) {
	f.t.Helper()
	err := f.pool.QueryRow(context.Background(), `SELECT pinned FROM context_dream_links
		WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid AND relationship = 'supersedes'`,
		src, target).Scan(&pinned)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return true, pinned
}

// TestGuardOwnPinBetweenCheckAndClaim (issue #648): a pinned supersedes link
// between the checked block N and its match C, in either direction, makes the
// pair one the pair rule records clean (issue #197, checkBlock). A person's
// confirm of a guess on that pair that commits after N's check answered
// near_duplicate against C, before the claim, or stands at its COMMIT while
// the run goes on, must not let the run archive N against C: N stays pending
// without a verdict, the run waits for nobody, and the next run records the
// pair clean. The guess N → C is dream's own (N newer than C); dream guesses
// C → N only for a C newer than N, so N is written first and checked, and
// rewritten with C's vector once C has been checked — pending again, with the
// audit row of its first check. An unpinned guess on the pair keeps what it
// did: the run archives N against C.
func TestGuardOwnPinBetweenCheckAndClaim(t *testing.T) {
	for i, c := range []struct {
		name     string
		reverse  bool // the link is C → N instead of N → C
		confirm  bool // the guess is confirmed between the check and the claim
		inFlight bool // the confirm stands at its COMMIT while the run goes on
	}{
		{name: "N to C confirmed", confirm: true},
		{name: "N to C confirm in flight", confirm: true, inFlight: true},
		{name: "C to N confirmed", reverse: true, confirm: true},
		{name: "C to N confirm in flight", reverse: true, confirm: true, inFlight: true},
		{name: "N to C unpinned"},
		{name: "C to N unpinned", reverse: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newSP201Fixture(t, "p648-pin", int64(2060+i))
			v := epVec(f.rng)
			var cid, n string
			if c.reverse {
				n = f.write("N", "knowledge", epVec(f.rng))
				f.run(guard.SearchDefaultForTest)
				cid = f.write("C", "knowledge", v)
				f.run(guard.SearchDefaultForTest)
				f.mustGuess(cid, n, 0.5, 1)
				f.rewrite(n, v)
			} else {
				cid = f.write("C", "knowledge", v)
				f.run(guard.SearchDefaultForTest)
				n = f.write("N", "knowledge", v)
				f.mustGuess(n, cid, 0.5, 1)
			}
			src, target := n, cid
			if c.reverse {
				src, target = cid, n
			}
			if exists, pinned := f.link(src, target); !exists || pinned {
				t.Fatalf("fixture: the guess %s → %s exists=%v pinned=%v, want an unpinned guess",
					f.roles[src], f.roles[target], exists, pinned)
			}
			pending, before := f.guardTrace(n)
			if !pending {
				t.Fatalf("fixture: N is not pending before the run: %s", f.lastVerdict(n))
			}

			if !c.confirm {
				if processed, _ := f.run(guard.SearchIndexForTest); processed != 1 {
					t.Fatalf("the run processed %d, want N", processed)
				}
				if got, want := f.lastVerdict(n), (sp201Want{"near_duplicate", "C", "archived_dup", true}); got != want {
					t.Errorf("N beside an unpinned guess %s → %s: %s, want %s", f.roles[src], f.roles[target], got, want)
				}
				return
			}

			run := f.standAt("ctx_guard_check", n, false, guard.SearchIndexForTest)
			pool := f.pool
			var hold *testdb.CommitHold
			if c.inFlight {
				pool, hold = testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "SET pinned = true") })
			}
			// Registered after the writer's pool and hold: runs before their
			// cleanups, so a test that fails while the run stands lets it go
			// before the writer's pool waits for its connection.
			t.Cleanup(run.release)
			actDone := make(chan error, 1)
			go func() { actDone <- f.confirm(pool, src, target) }()
			if hold != nil {
				hold.Wait(t)
			} else {
				select {
				case err := <-actDone:
					if err != nil {
						t.Fatalf("confirm %s → %s: %v", f.roles[src], f.roles[target], err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the confirm waits for the standing guard run")
				}
			}
			r := run.finish(t)
			if hold != nil {
				hold.Release()
				if err := <-actDone; err != nil {
					t.Fatalf("confirm %s → %s (in flight): %v", f.roles[src], f.roles[target], err)
				}
			}
			if r.err != nil {
				t.Fatalf("guard run: %v", r.err)
			}
			if r.n != 0 || r.deferred != 1 {
				t.Errorf("the run that met the pin of %s → %s processed %d and deferred %d, want 0 and 1",
					f.roles[src], f.roles[target], r.n, r.deferred)
			}
			if pending, rows := f.guardTrace(n); !pending || rows != before {
				t.Errorf("N after the run that met the pin of %s → %s: %s, pending %v, %d new audit rows of the guard (processed %d), want pending without a new verdict",
					f.roles[src], f.roles[target], f.lastVerdict(n), pending, rows-before, r.n)
			}
			if exists, pinned := f.link(src, target); !exists || !pinned {
				t.Fatalf("the link %s → %s after the confirm: exists=%v pinned=%v, want pinned", f.roles[src], f.roles[target], exists, pinned)
			}
			if processed, _ := f.run(guard.SearchDefaultForTest); processed != 1 {
				t.Fatalf("next run processed %d, want N", processed)
			}
			if got, want := f.lastVerdict(n), (sp201Want{"clean", "C", "clean", false}); got != want {
				t.Errorf("N after the next run: %s, want %s (the pinned pair)", got, want)
			}
		})
	}
}

// TestGuardSupersededDefinitionMatchesTheQuery: over targets in every state a
// supersede can leave, the check's candidate predicate (guardNotSupersededSQL,
// the text of ctx_guard_check since migration 201) excludes a target for a
// checked block exactly when the target's pointer names another block, or
// dream.SupersedesMap — the query side's link set — lists a live superseder
// of its scope other than the checked block, and the checked block does not
// supersede it through a pinned link (the pair rule's link, issue #197); the
// archive claim refuses exactly the targets superseded by another block,
// with or without that link, and the targets joined to the checked block by
// a pinned supersedes link in either direction (issue #648) — no archive
// verdict names such a pair.
func TestGuardSupersededDefinitionMatchesTheQuery(t *testing.T) {
	f := newSP201Fixture(t, "sp201-def", 2050)
	ctx := context.Background()
	type target struct {
		id, own string // own: a block that supersedes the target, checked as well
		want    bool   // superseded for an unrelated checked block
	}
	var targets []target
	add := func(name string, want bool, own func(c string) string) {
		c := f.write("T "+name, "knowledge", epVec(f.rng))
		targets = append(targets, target{id: c, own: own(c), want: want})
	}
	none := func(string) string { return "" }
	add("unsuperseded", false, none)
	add("declared", true, func(c string) string { return f.mustDeclare("D declared", "knowledge", c, epVec(f.rng)) })
	add("guess raw 0.9 weighted 0.9", true, func(c string) string {
		d := f.write("D strong", "knowledge", epVec(f.rng))
		f.mustGuess(d, c, 0.9, 1)
		return d
	})
	add("guess raw 0.9 weighted 0.675", true, func(c string) string {
		d := f.write("D link only", "knowledge", epVec(f.rng))
		f.mustGuess(d, c, 0.9, 0.75)
		return d
	})
	add("guess raw 0.5", false, func(c string) string {
		d := f.write("D weak", "knowledge", epVec(f.rng))
		f.mustGuess(d, c, 0.5, 1)
		return d
	})
	// The query side's gate at its edge: raw_confidence is REAL, and
	// "raw_confidence >= 0.7" compares in double precision, where the stored
	// 0.7 is 0.699999988 — it hides nothing, 0.71 does. Both sides must read
	// the edge alike, whichever way it falls.
	for _, raw := range []float64{0.69, 0.7, 0.71} {
		add(fmt.Sprintf("guess raw %.2f", raw), raw > 0.705, func(c string) string {
			d := f.write(fmt.Sprintf("D raw %.2f", raw), "knowledge", epVec(f.rng))
			f.mustGuess(d, c, raw, 0.75)
			return d
		})
	}
	add("guess raw 0.5 confirmed", true, func(c string) string {
		d := f.write("D weak confirmed", "knowledge", epVec(f.rng))
		f.mustGuess(d, c, 0.5, 1)
		if err := f.confirm(f.pool, d, c); err != nil {
			t.Fatal(err)
		}
		return d
	})
	add("declared, superseder archived", false, func(c string) string {
		d := f.mustDeclare("D archived", "knowledge", c, epVec(f.rng))
		if _, err := store.DeleteBlock(ctx, f.pool, d, []string{f.scope}); err != nil {
			t.Fatal(err)
		}
		return ""
	})
	add("guess raw 0.9 weighted 0.675, superseder archived", false, func(c string) string {
		d := f.write("D link only archived", "knowledge", epVec(f.rng))
		f.mustGuess(d, c, 0.9, 0.75)
		if _, err := store.DeleteBlock(ctx, f.pool, d, []string{f.scope}); err != nil {
			t.Fatal(err)
		}
		return ""
	})
	// The pointer moved to a superseder below the query's gate: declared by
	// D1, guessed weakly by D2, D1 archived — the reconcile keeps the target
	// a snapshot of D2.
	add("pointer on a weak superseder", true, func(c string) string {
		d1 := f.mustDeclare("D1 moved", "knowledge", c, epVec(f.rng))
		d2 := f.write("D2 weak pointer", "knowledge", epVec(f.rng))
		f.mustGuess(d2, c, 0.5, 1)
		if _, err := store.DeleteBlock(ctx, f.pool, d1, []string{f.scope}); err != nil {
			t.Fatal(err)
		}
		if p, _ := f.pointer(c); p != d2 {
			t.Fatalf("fixture: pointer %q, want the weak superseder %s", p, d2)
		}
		return d2
	})
	// Superseded twice: by its own block (checked as well) and by another.
	// The declaration moves the pointer to its writer; a guess confirmed
	// later leaves it on the first superseder; an unpinned guess at weighted
	// 0.9 takes it where the other guess stays below the snapshot gate.
	add("declared, guessed raw 0.9 weighted 0.675 by another", true, func(c string) string {
		d := f.write("D other link only", "knowledge", epVec(f.rng))
		f.mustGuess(d, c, 0.9, 0.75)
		n := f.mustDeclare("N declared too", "knowledge", c, epVec(f.rng))
		if p, _ := f.pointer(c); p != n {
			t.Fatalf("fixture: pointer %q, want the declaring block %s", p, n)
		}
		return n
	})
	add("own guess confirmed, pointer on another", true, func(c string) string {
		d := f.write("D other pointer", "knowledge", epVec(f.rng))
		f.mustGuess(d, c, 0.9, 1)
		n := f.write("N confirmed too", "knowledge", epVec(f.rng))
		f.mustGuess(n, c, 0.9, 1)
		if err := f.confirm(f.pool, n, c); err != nil {
			t.Fatal(err)
		}
		if p, _ := f.pointer(c); p != d {
			t.Fatalf("fixture: pointer %q, want the first superseder %s", p, d)
		}
		return n
	})
	add("own unpinned guess on the pointer, guessed by another", true, func(c string) string {
		d := f.write("D other link only 2", "knowledge", epVec(f.rng))
		f.mustGuess(d, c, 0.9, 0.75)
		n := f.write("N guessed too", "knowledge", epVec(f.rng))
		f.mustGuess(n, c, 0.9, 1)
		if p, _ := f.pointer(c); p != n {
			t.Fatalf("fixture: pointer %q, want the guessing block %s", p, n)
		}
		return n
	})
	// The pair rule's link the other way round (issue #648): the target
	// declares that it supersedes its checked block. Nothing supersedes the
	// target, so the check keeps it, and the claim refuses the pinned pair.
	add("declaring its checked block superseded", false, func(c string) string {
		x := f.write("X superseded by its target", "knowledge", epVec(f.rng))
		f.mustDeclare("T declaring its checked block superseded", "knowledge", x, nil)
		if exists, pinned := f.link(c, x); !exists || !pinned {
			t.Fatalf("fixture: the declaration T → X exists=%v pinned=%v, want a pinned link from the target", exists, pinned)
		}
		return x
	})
	checked := f.write("X unrelated", "knowledge", epVec(f.rng))

	ids := make([]string, len(targets))
	for i, tg := range targets {
		ids[i] = tg.id
	}
	links, _, err := dream.SupersedesMap(ctx, f.pool, ids)
	if err != nil {
		t.Fatal(err)
	}
	// What the query side treats as superseded for checked block x: the
	// pointer on another block, or a listed superseder other than x that is
	// live and in the target's scope.
	querySide := func(tg target, x string) bool {
		if p, _ := f.pointer(tg.id); p != "" && p != x {
			return true
		}
		for _, s := range links[tg.id] {
			if s == x {
				continue
			}
			var live bool
			if err := f.pool.QueryRow(ctx, `SELECT NOT s.is_archived AND s.scope = t.scope
				FROM context_blocks s, context_blocks t WHERE s.id = $1::uuid AND t.id = $2::uuid`, s, tg.id).Scan(&live); err != nil {
				t.Fatal(err)
			}
			if live {
				return true
			}
		}
		return false
	}
	// The pair rule's link (issue #197): x supersedes the target through a
	// pinned link. The check keeps such a target x's candidate even where
	// another block supersedes it as well, and records the pair clean. The
	// claim, which only an archive verdict reaches, refuses every target
	// another block supersedes, and every pair the rule records clean: a
	// pinned supersedes link between x and the target in either direction
	// (issue #648; the check records such a pair clean, so the claim meets
	// one only when the pin commits after the check).
	pinned := func(src, dst string) bool {
		var out bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_dream_links
			WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid AND relationship = 'supersedes' AND pinned)`,
			src, dst).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// The one definition of "counts as replaced" (store.SupersededSQL, which
	// the LLM verdict reads since #645): for a checked block that supersedes
	// nothing, the check excludes exactly what it counts as replaced.
	replaced := func(tg target) bool {
		var out bool
		if err := f.pool.QueryRow(ctx, `SELECT `+store.SupersededSQL("cb")+` FROM context_blocks cb WHERE cb.id = $1::uuid`,
			tg.id).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	excluded := func(tg target, x string) bool {
		var out bool
		if err := f.pool.QueryRow(ctx, `SELECT NOT (`+guard.GuardNotSupersededSQLForTest+`)
			FROM context_blocks cb WHERE cb.id = $2::uuid`, x, tg.id).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	claimed := func(tg target, x string) bool {
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		ok, _, err := guard.ClaimArchivePairForTest(ctx, tx, x, tg.id)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for _, tg := range targets {
		name := f.roles[tg.id]
		for _, x := range []string{checked, tg.own} {
			if x == "" {
				continue
			}
			want := querySide(tg, x)
			pair, back := pinned(x, tg.id), pinned(tg.id, x)
			t.Logf("%s, checked by %s: superseded=%v, pinned pair=%v, pinned back=%v", name, f.roles[x], want, pair, back)
			if x == checked && want != tg.want {
				t.Errorf("%s: the query side reads it superseded=%v, the fixture means %v", name, want, tg.want)
			}
			if x == checked {
				if got, shared := excluded(tg, x), replaced(tg); got != shared {
					t.Errorf("%s, checked by %s: the check excludes it=%v, store.SupersededSQL counts it replaced=%v", name, f.roles[x], got, shared)
				}
			}
			if got := excluded(tg, x); got != (want && !pair) {
				t.Errorf("%s, checked by %s: the check excludes it=%v, the query side reads it superseded=%v, pinned pair=%v",
					name, f.roles[x], got, want, pair)
			}
			if got := claimed(tg, x); got != (!want && !pair && !back) {
				t.Errorf("%s, checked by %s: the claim takes it=%v, superseded=%v, pinned pair=%v, pinned back=%v",
					name, f.roles[x], got, want, pair, back)
			}
		}
	}
}
