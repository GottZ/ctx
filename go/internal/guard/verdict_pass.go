package guard

import (
	"sync"
	"time"
)

// The verdict pass (issue #673): when one last started, and the stretch of
// passes this process has skipped since its own last one — in the
// dispatcher's fallback a pass waits for a gap in the interactive demand and
// is skipped when its interval passes without one. Nothing else remembers a
// skip: before #673 a skipped pass was a debug line, and a busy instance
// whose pass judged nothing looked like an idle one. Read by manage
// guard-stats (verdict_last_pass_at, verdict_skipped_passes).
//
// The time is the store's (issue #691, point 4): every ctxd of a store runs
// its own scheduler, and each announces its passes to the others
// (events.channelVerdictStart), so each of them knows the last one, whoever
// ran it. No row keeps it: after a start it is unknown until the next pass
// of any of them, at most an interval later where the verdict is on. The
// skipped passes are this process's own, like DeferredVerdicts.
var verdictPass struct {
	mu      sync.Mutex
	last    time.Time // start of the last pass, zero before the first
	skipped int64     // passes skipped since this process's last start
	since   time.Time // first skip of the stretch
}

// NoteVerdictPassSkipped books a pass skipped at at and returns the length
// of the stretch so far and when it began.
func NoteVerdictPassSkipped(at time.Time) (skipped int64, since time.Time) {
	verdictPass.mu.Lock()
	defer verdictPass.mu.Unlock()
	if verdictPass.skipped == 0 {
		verdictPass.since = at
	}
	verdictPass.skipped++
	return verdictPass.skipped, verdictPass.since
}

// NoteVerdictPass books a pass that starts at at. It ends a stretch of
// skipped passes and returns its length and start (0 and the zero time when
// the previous pass ran).
func NoteVerdictPass(at time.Time) (skipped int64, since time.Time) {
	verdictPass.mu.Lock()
	defer verdictPass.mu.Unlock()
	skipped, since = verdictPass.skipped, verdictPass.since
	verdictPass.last, verdictPass.skipped, verdictPass.since = at, 0, time.Time{}
	return skipped, since
}

// NoteVerdictPassHeard books a pass another ctxd of the store announced; the
// passes this process has skipped stay counted. An announcement is taken in
// the order it arrives, not compared with the time booked last: the two can
// be of two hosts' clocks.
func NoteVerdictPassHeard(at time.Time) {
	verdictPass.mu.Lock()
	defer verdictPass.mu.Unlock()
	verdictPass.last = at
}

// NoteVerdictPassOff ends a stretch of skipped passes without a pass:
// guard.verdict is off (or the registry not wired), so no pass is skipped
// any more and none is due.
func NoteVerdictPassOff() {
	verdictPass.mu.Lock()
	defer verdictPass.mu.Unlock()
	verdictPass.skipped, verdictPass.since = 0, time.Time{}
}

// VerdictPasses returns the start of the last verdict pass this process ran
// or heard of (zero before the first) and the passes it has skipped since its
// own.
func VerdictPasses() (last time.Time, skipped int64) {
	verdictPass.mu.Lock()
	defer verdictPass.mu.Unlock()
	return verdictPass.last, verdictPass.skipped
}
