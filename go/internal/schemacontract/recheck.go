package schemacontract

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// latestReport is the process-wide report holder (design/03 §4.1/§4.5):
// written by RunCheckSingleFlight (boot's initial check, the periodic
// re-check ticker, — from W03-4 — the ?refresh=1 admin endpoint, and, through
// RunCheckAfterChange, the steps of a re-embed migration), read
// by every consumer (health, /api/contract, the CLI, test.sh's T07
// successor) without re-introspecting. A nil pointer means "no check has
// run yet in this process" — LatestReport's ok=false, never a zero Report
// masquerading as a real (and misleadingly "ok") result.
var latestReport atomic.Pointer[Report]

// StoreReport publishes r as the current process-wide report. Exported so a
// caller with its own Report (a test fixture, a future call site outside
// this package's own RunCheckSingleFlight) can seed/override the holder;
// RunCheckSingleFlight is the only production caller.
func StoreReport(r Report) {
	latestReport.Store(&r)
}

// LatestReport returns the most recently stored Report as it reads now: with its
// age, and unchecked when it is stale. ok=false before the first check has run in
// this process.
func LatestReport() (Report, bool) {
	p := latestReport.Load()
	if p == nil {
		return Report{}, false
	}
	return p.at(time.Now()), true
}

// recheckEvery is the pause between two re-checks and since when it is that; nil
// or a pause of 0 while none are due.
var recheckEvery atomic.Pointer[cadence]

type cadence struct {
	pause time.Duration
	since time.Time
}

// RecheckingEvery says that the next re-check begins this long after the last
// one ended; 0 that none is due. The re-check ticker says it before each pause
// and before each check. Another pause than before counts from now on: a report
// from a time when none was due, or a longer one, is old and not overdue.
func RecheckingEvery(pause time.Duration) {
	if c := recheckEvery.Load(); c == nil || c.pause != pause {
		recheckEvery.Store(&cadence{pause: pause, since: time.Now()})
	}
}

// staleAfter is how many re-checks a report outlives before it counts as
// unchecked. One is always due while it stands, and the next is late when the
// check takes longer than the last did; with three nothing but a check that does
// not end, or none that begins, is left.
const staleAfter = 3

// at is r as it reads at now. A check has no bound of its own: behind an ACCESS
// EXCLUSIVE lock on a table of ctx it waits as long as the lock stands, and the
// report of before it, an ok among them, says nothing about the schema of now.
// So a report that is older than staleAfter re-checks, each a pause and as long
// as a check takes, is unchecked. What it found stays in it.
//
// A check takes what its own took or the one before it, whichever was shorter:
// one that waited for a lock tells how long the lock stood. For the same reason
// the age of r counts from read, the end of its check: one that waited read the
// tables behind the lock once that was gone. CheckedAt, which is for the reader,
// is the begin, by the wall clock, which can be set back.
func (r Report) at(now time.Time) Report {
	since := r.read
	if since.IsZero() {
		since = r.CheckedAt
	}
	age := max(0, now.Sub(since))
	r.AgeSeconds = int64(age / time.Second)
	c := recheckEvery.Load()
	if c == nil || c.pause <= 0 || min(age, now.Sub(c.since))/staleAfter <= c.pause+min(r.took, cmp.Or(r.tookBefore, r.took)) {
		return r
	}
	r.Status = StatusUnchecked
	r.Stale = fmt.Sprintf("this is what the schema was %s ago; a re-check is due every %s", age.Round(time.Second), c.pause)
	flightMu.Lock()
	defer flightMu.Unlock()
	if inFlight != nil {
		r.Stale += fmt.Sprintf(", and the one that began %s ago has not ended: it waits, most likely for a lock on a table of ctx (SELECT * FROM pg_locks WHERE NOT granted;)",
			now.Sub(inFlight.began).Round(time.Second))
	}
	return r
}

// flight is one run of the check cycle. A caller that asks for a check while
// one runs waits for it and answers its report (issue #761): the callers that
// ask for a fresh check (?refresh=1, so ctx contract, test.sh T07 and
// state.sh) must not read the report stored before it, which can be an ok
// from before a refresh whose caller went away while the check in flight
// finds a drift. The boot check has no concurrent caller, and the periodic
// re-check ticker is one goroutine; N concurrent ?refresh=1 callers still
// cost one check.
type flight struct {
	began  time.Time
	done   chan struct{}
	report Report
	err    error
	// stored: the run stored its report. One that stored nothing (its caller
	// went away, or it panicked) is no answer, and a waiter runs a check of
	// its own.
	stored bool
}

// inFlight is the run in progress, nil when none runs; flightMu guards it.
var (
	flightMu sync.Mutex
	inFlight *flight
)

// checkRunCount counts actual Check() executions RunCheckSingleFlight has
// performed — incremented only by the caller that runs the flight, never by
// a waiter. Package-internal; the W03-3 Gate 3 integration test (same
// package) reads it directly to prove a concurrent burst performs exactly
// one introspection, deterministically (flightMu makes a second run beside
// the one in flight structurally impossible, not just improbable).
var checkRunCount atomic.Int64

// CheckRunCountForTest exposes checkRunCount to callers outside this
// package. Test-only accessor (design/03 §7 W03-4 Gate 3 brief: "falls
// nötig, einen kleinen testonly-Accessor im Paket ergänzen statt den
// Zähler zu exportieren") — the W03-4 handler-level parallel-refresh gate
// (N concurrent GET /api/contract?refresh=1 ⇒ exactly one Check execution)
// lives in package handler and cannot reach the unexported counter
// otherwise. No production caller.
func CheckRunCountForTest() int64 {
	return checkRunCount.Load()
}

// RunCheckSingleFlight runs one full check cycle (Check + the §4.4 mode
// resolution + the mode_source_db_off drift injection) and publishes the
// result via StoreReport — UNLESS a check is already in flight, in which
// case it waits for that check and returns its report, or the check failed
// because ctx was cancelled, in which case the stored report stays. A caller
// whose ctx ends while it waits returns an unchecked report with ctx's
// error: it got no fresh answer. One whose ctx ends just as the check it
// waits for stores its report can return that report instead: the stored
// one, a fresh answer, as the caller that ran the check returns it whatever
// its ctx says afterwards (#764). It is shared by cmd/ctxd's
// schemaContractBoot (the boot-time first check), the periodic re-check
// ticker, and — from W03-4 — the ?refresh=1 admin endpoint. It NEVER decides
// enforce/warn boot behavior (design/03 §4.5's last bullet: "Re-Check
// enforced nie") — that decision stays exclusively in schemaContractBoot,
// which is the only caller entitled to call os.Exit.
func RunCheckSingleFlight(ctx context.Context, pool *pgxpool.Pool) (Report, error) {
	for {
		flightMu.Lock()
		f := inFlight
		if f == nil {
			f = &flight{began: time.Now(), done: make(chan struct{})}
			inFlight = f
			flightMu.Unlock()
			runFlight(ctx, pool, f)
			return f.report, f.err
		}
		flightMu.Unlock()
		select {
		case <-f.done:
			if f.stored {
				return f.report, f.err
			}
			// Its caller went away and it stored nothing: run (or wait
			// for) a check of this caller's own.
		case <-ctx.Done():
			return Report{Status: StatusUnchecked}, ctx.Err()
		}
	}
}

// RunCheckAfterChange is RunCheckSingleFlight for a caller that has just
// changed what the check expects — the confirm, the rollback and the cleanup
// of a re-embed migration (issue #693): its report is of a check that began
// after the call. A check in flight may have read the catalog before the
// change, so it is waited for and not taken as the answer; a check that
// begins after it is.
func RunCheckAfterChange(ctx context.Context, pool *pgxpool.Pool) (Report, error) {
	flightMu.Lock()
	f := inFlight
	flightMu.Unlock()
	if f != nil {
		select {
		case <-f.done:
		case <-ctx.Done():
			return Report{Status: StatusUnchecked}, ctx.Err()
		}
	}
	return RunCheckSingleFlight(ctx, pool)
}

// runFlight runs the check cycle of f on ctx, stores its report unless the
// check failed on its caller's cancellation, and then ends f for its waiters.
func runFlight(ctx context.Context, pool *pgxpool.Pool, f *flight) {
	defer func() {
		flightMu.Lock()
		inFlight = nil
		flightMu.Unlock()
		close(f.done)
	}()

	checkRunCount.Add(1)
	report, err := Check(ctx, pool)
	report.read = time.Now()
	report.took = report.read.Sub(f.began)
	if before := latestReport.Load(); before != nil {
		report.tookBefore = before.took
	}

	// Mode resolution + the dbOffFinding drift apply on EVERY run (boot,
	// re-check, future refresh) regardless of whether Check itself
	// succeeded — Mode/ModeSource is orthogonal, "what is configured right
	// now" information that stays meaningful even on an unchecked report
	// (design/03 §4.4: an enforce-configured instance whose checker itself
	// cannot run is exactly the case an operator most needs to see).
	mode, source, dbOff := gatherModeResolution(ctx, pool)
	report.Mode = mode
	report.ModeSource = source
	if dbOff {
		report.Drifts = append(report.Drifts, Drift{
			Class:    ClassModeSourceDBOff,
			Severity: SeverityParam,
			Object:   "contract.mode",
			Detail:   "contract.mode=off written to the DB is not honored — resolved as warn (design/03 §4.4)",
		})
		sortDrifts(report.Drifts)
		if report.Status == StatusOK {
			report.Status = StatusDrift
		}
	}

	// A check that failed because its caller cancelled it (a ?refresh=1
	// client that went away, the process shutting down) failed on the
	// caller, not on the database: it says nothing about the schema, and the
	// stored report stays (issue #753: the pause before the second read of a
	// leftover made that window a second long). The error Check returned
	// decides that, not the context's state now: a check that failed on the
	// database and whose caller went away afterwards, during the read of
	// contract.mode above, is a check that could not run (issue #761). A
	// deadline is not a cancellation either: it bounds the check, and a check
	// that does not finish in it is a check that could not run.
	f.report, f.err = report, err
	if errors.Is(err, context.Canceled) && errors.Is(ctx.Err(), context.Canceled) {
		return
	}

	// Every other run stores its report, success or failure — the
	// Fehler-Semantik invariant (design/03 §4.5): "nie den alten ok-Stand
	// stehen lassen". report.Status is already StatusUnchecked on any Check
	// failure (set by Check itself before returning), so overwriting is
	// exactly the fail-closed behavior Gate 4 tests.
	StoreReport(report)
	f.stored = true
}
