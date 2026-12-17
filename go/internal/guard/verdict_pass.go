package guard

import (
	"sync"
	"time"
)

// The verdict pass of this process (issue #673): when its scheduler last
// started a pass, and the stretch of passes skipped since — in the
// dispatcher's fallback a pass waits for a gap in the interactive demand and
// is skipped when its interval passes without one. Nothing else remembers a
// skip: before #673 a skipped pass was a debug line, and a busy instance
// whose pass judged nothing looked like an idle one. Read by manage
// guard-stats (verdict_last_pass_at, verdict_skipped_passes); per process,
// like DeferredVerdicts — on several instances each answers for its own
// scheduler.
var verdictPass struct {
	mu      sync.Mutex
	last    time.Time // start of the last pass, zero before the first
	skipped int64     // passes skipped since the last start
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

// NoteVerdictPassOff ends a stretch of skipped passes without a pass:
// guard.verdict is off (or the registry not wired), so no pass is skipped
// any more and none is due.
func NoteVerdictPassOff() {
	verdictPass.mu.Lock()
	defer verdictPass.mu.Unlock()
	verdictPass.skipped, verdictPass.since = 0, time.Time{}
}

// VerdictPasses returns the start of the last verdict pass of this process
// (zero before the first) and the passes skipped since.
func VerdictPasses() (last time.Time, skipped int64) {
	verdictPass.mu.Lock()
	defer verdictPass.mu.Unlock()
	return verdictPass.last, verdictPass.skipped
}
