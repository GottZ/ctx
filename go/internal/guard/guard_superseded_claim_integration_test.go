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
//   - TestGuardSupersededDefinitionMatchesTheQuery: the check's predicate
//     excludes, and the claim refuses, exactly the blocks the query side
//     treats as superseded.
//
// Fixtures through the production write paths (sp201Fixture,
// guard_superseded_integration_test.go).
//
//	go test -tags=integration -p 1 ./internal/guard/ -run 'TestGuardSuperseded|TestGuardSupersedeAfter' -count=1 -v
package guard_test

import (
	"context"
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

// TestGuardSupersededDefinitionMatchesTheQuery: over targets in every state a
// supersede can leave, the check's candidate predicate (guardNotSupersededSQL,
// the text of ctx_guard_check since migration 201) excludes a target for a
// checked block exactly when the target's pointer names another block, or
// dream.SupersedesMap — the query side's link set — lists a live superseder
// of its scope other than the checked block, and the checked block does not
// supersede it through a pinned link (the pair rule's link, issue #197); the
// archive claim refuses exactly the targets superseded by another block,
// with or without that link — no archive verdict names such a pair.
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
	// another block supersedes it as well, and records the pair clean; the
	// claim, which only an archive verdict reaches, refuses it like every
	// target another block supersedes.
	pinnedFrom := func(tg target, x string) bool {
		var out bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_dream_links
			WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid AND relationship = 'supersedes' AND pinned)`,
			x, tg.id).Scan(&out); err != nil {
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
			pair := pinnedFrom(tg, x)
			t.Logf("%s, checked by %s: superseded=%v, pinned pair=%v", name, f.roles[x], want, pair)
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
			if got := claimed(tg, x); got == want {
				t.Errorf("%s, checked by %s: the claim takes it=%v, superseded=%v", name, f.roles[x], got, want)
			}
		}
	}
}
