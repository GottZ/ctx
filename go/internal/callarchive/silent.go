package callarchive

import (
	"strings"
	"time"
)

// SilentRun is a run over the archive's files whose process has not come back from a call
// of their directory (package cold, life.go). Nothing waits for it, no other run is
// started beside it, and what it was to do is not done: a day it was to take out of the
// table is there, and no file has gone.
type SilentRun struct {
	// Since is when the call began, or when the process last said anything.
	Since time.Time `json:"since"`
	// Doing is the call, and File what it is about; both "" when the process said nothing.
	Doing string `json:"doing"`
	File  string `json:"file"`
	// Bytes are what the run has read and written before.
	Bytes int64 `json:"bytes"`
}

// String says since when, and in which call.
func (s SilentRun) String() string {
	since := "silent since " + s.Since.UTC().Format(time.RFC3339)
	if s.Doing == "" {
		return since + ", without a word about what it does"
	}
	return since + ", in its call to " + strings.TrimSpace(s.Doing+" "+s.File)
}
