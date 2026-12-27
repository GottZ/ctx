package callarchive

import (
	"testing"
	"time"
)

// TestASilentRunSaysWhatIsKnown: the call, and its file when it is about one; and that
// nothing is known, without a gap in the sentence (L5 of the review of #928).
func TestASilentRunSaysWhatIsKnown(t *testing.T) {
	since := time.Date(2026, 12, 10, 1, 0, 0, 0, time.FixedZone("", 3600))
	for want, run := range map[string]SilentRun{
		"silent since 2026-12-10T00:00:00Z, in its call to open a.ctxarc":      {Since: since, Doing: "open", File: "a.ctxarc"},
		"silent since 2026-12-10T00:00:00Z, in its call to sync the names":     {Since: since, Doing: "sync the names"},
		"silent since 2026-12-10T00:00:00Z, without a word about what it does": {Since: since},
	} {
		if got := run.String(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
