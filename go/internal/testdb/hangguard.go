//go:build integration

package testdb

import (
	"context"
	"testing"
	"time"
)

// hangBound is how long HangGuard lets a test stand still: far beyond what
// its steps take on a loaded host and beyond every bounded wait of this
// package (CommitHoldBound), so it speaks only when a step never comes back.
const hangBound = 2 * time.Minute

// HangGuard is the context for the database calls of a test in which one
// call waits for another. When one of them never comes back, all of them end
// with the context, and the test reports the step they stood at; without it
// the package's timeout ends the run with a goroutine dump and takes the
// tests behind it along (issue #369). The context also ends with the test,
// before its cleanups: a call still under way after a failed step gives its
// connection back, and closing the pool does not wait for it.
//
// A test of several rounds asks for one per round.
func HangGuard(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), hangBound)
	t.Cleanup(cancel)
	return ctx
}
