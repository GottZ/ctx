package schemacontract

import (
	"cmp"
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/sharedbuild"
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
	if began := checkBegan.Load(); began != nil {
		r.Stale += fmt.Sprintf(", and the one that began %s ago has not ended: it waits, most likely for a lock on a table of ctx (SELECT * FROM pg_locks WHERE NOT granted;)",
			now.Sub(*began).Round(time.Second))
	}
	return r
}

// checks runs the check cycle once for all who ask while it runs (issue #761):
// the callers that ask for a fresh check (?refresh=1, so ctx contract, test.sh
// T07 and state.sh) must not read the report stored before it, which can be an
// ok from before the change that the running check finds as a drift. The run is
// nobody's own (sharedbuild): a caller that leaves, or whose answer has run out
// of time, ends its wait and not the check, which goes on for the others, and
// for sharedbuild.Linger when there are none.
var checks sharedbuild.Group[Report]

// checkBegan is when the check that runs began; nil while none runs.
var checkBegan atomic.Pointer[time.Time]

// checkRunCount counts actual Check() executions RunCheckSingleFlight has
// performed — incremented by the run, never by a caller that waits for it.
// Package-internal; the W03-3 Gate 3 integration test (same
// package) reads it directly to prove a concurrent burst performs exactly
// one introspection.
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

// RunCheckSingleFlight returns the report of one full check cycle (Check + the
// §4.4 mode resolution + the mode_source_db_off drift injection), which
// publishes it via StoreReport: of the one that runs, or of one it starts when
// none does (checks). A caller whose ctx ends first returns an unchecked report
// with ctx's error: it got no fresh answer. It is shared by cmd/ctxd's
// schemaContractBoot (the boot-time first check), the periodic re-check
// ticker, and — from W03-4 — the ?refresh=1 admin endpoint. It NEVER decides
// enforce/warn boot behavior (design/03 §4.5's last bullet: "Re-Check
// enforced nie") — that decision stays exclusively in schemaContractBoot,
// which is the only caller entitled to call os.Exit.
func RunCheckSingleFlight(ctx context.Context, pool *pgxpool.Pool) (Report, error) {
	report, err := checks.Do(ctx, "", func(ctx context.Context) (Report, error) { return runCheck(ctx, pool) })
	if report.Status == "" { // no report: ctx ended
		report.Status = StatusUnchecked
		report.Mode, report.ModeSource, _ = gatherModeResolution(ctx, pool) // a boot in mode enforce that is stopped acts on it
	}
	return report, err
}

// RunCheckAfterChange is RunCheckSingleFlight for a caller that has just
// changed what the check expects — the confirm, the rollback and the cleanup
// of a re-embed migration (issue #693): its report is of a check that began
// after the call. One that runs already may have read the catalog before the
// change, so it is waited for and not taken as the answer.
func RunCheckAfterChange(ctx context.Context, pool *pgxpool.Pool) (Report, error) {
	asked := time.Now()
	for {
		report, err := RunCheckSingleFlight(ctx, pool)
		// read is the end of its check; the begin decides.
		if ctx.Err() != nil || !report.read.Add(-report.took).Before(asked) {
			return report, err
		}
	}
}

// runCheck runs the check cycle on ctx, which is the run's own (checks), and
// stores its report, unless ctx has ended.
func runCheck(ctx context.Context, pool *pgxpool.Pool) (Report, error) {
	began := time.Now()
	checkBegan.Store(&began)
	defer checkBegan.CompareAndSwap(&began, nil) // an abandoned run can still end behind the next one's begin

	checkRunCount.Add(1)
	report, err := Check(ctx, pool)
	report.read = time.Now()
	report.took = report.read.Sub(began)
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

	// A run that was ended, since nobody waits for it any more, says nothing
	// about the schema: the stored report stays (issue #753). Its error may be
	// none, when it was ended in the read of contract.mode above, whose
	// failure reads as a mode that is not set.
	if ctx.Err() != nil {
		return report, err
	}

	// Every other run stores its report, success or failure — the
	// Fehler-Semantik invariant (design/03 §4.5): "nie den alten ok-Stand
	// stehen lassen". report.Status is already StatusUnchecked on any Check
	// failure (set by Check itself before returning), so overwriting is
	// exactly the fail-closed behavior Gate 4 tests.
	StoreReport(report)
	return report, err
}
