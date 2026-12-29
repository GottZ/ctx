package oai

import "time"

// Test bridges of the chat route (W02-07).

// AttemptRequestID exposes attemptRequestID (G11 grammar pin).
var AttemptRequestID = attemptRequestID

// SanitizeUpstreamText exposes sanitizeUpstreamText (Fremd-Review 1 F-5).
var SanitizeUpstreamText = sanitizeUpstreamText

// SetWatchEvery shortens the watcher period for one test and returns the
// restore func (G15: abort within a tick plus one second).
func SetWatchEvery(d time.Duration) (restore func()) {
	prev := watchEvery
	watchEvery = d
	return func() { watchEvery = prev }
}

// WatchTick is the production period (O2 (a) pin).
const WatchTick = watchTick

// EchoNameMax bounds an echoed client key name (FOLGE-P H-9).
const EchoNameMax = echoNameMax

// BaseParse runs the base parse (the parse of 4839a958, the oracle of
// parse_oracle_test.go) on body under the default limits: the route's CPU
// pin weighs a request against it (FOLGE-P, Delta-Review 3 R3-0).
func BaseParse(body []byte) { _ = baseParse(body, diffLimits[0]) }

// ReservationHeld reports what r holds right now (FOLGE-P: the heap gates
// compare the parse's memory with the request's reservation).
func ReservationHeld(r *Reservation) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held
}

// BodyLogTextMax bounds the log row's text of a message array (hardening 6).
const BodyLogTextMax = bodyLogTextMax

// ScanBooking and JSONDepth expose what coverScan books for the scan of a
// body and the depth it books it for (hardening 7: the scan's nesting state).
var (
	ScanBooking = scanBooking
	JSONDepth   = jsonDepth
)

// ScanDepthStateBytes is the scan's booking per nesting level (hardening 7).
const ScanDepthStateBytes = scanDepthStateBytes

// FillRecordingAccount takes n bytes of the recording account (issue #571)
// for a test and returns their release.
func FillRecordingAccount(n int64) (release func()) {
	recAccount.mu.Lock()
	recAccount.held += n
	recAccount.mu.Unlock()
	return func() { recAccount.release(n) }
}

// FillUnreadAccount takes n bytes of the account of the bodies read for their
// row alone, as other consumers' bodies would.
func FillUnreadAccount(n int64) (release func()) {
	unreadAccount.take(n)
	return func() { unreadAccount.release(n) }
}

// UnreadAccountLimit and UnreadTurnsLimit are unreadAccountLimit and
// unreadTurnsLimit.
var (
	UnreadAccountLimit = unreadAccountLimit
	UnreadTurnsLimit   = unreadTurnsLimit
)

// FillUnreadTurns takes n bytes of what consumer's bodies read for their row
// alone may be together, as other ones of it would; the consumer has sent a
// request before.
func FillUnreadTurns(consumer string, n int64) (release func()) {
	recStats.mu.Lock()
	turns := recStats.by[consumer].unread.turns
	recStats.mu.Unlock()
	turns.take(n)
	return func() { turns.release(n) }
}

// UnreadTurns is what consumer's bodies read for their row alone have booked
// against each other.
func UnreadTurns(consumer string) int64 {
	recStats.mu.Lock()
	defer recStats.mu.Unlock()
	return recStats.by[consumer].unread.turns.now()
}

// SetRecordStatementLimit shortens the bound of one recording statement for a
// test.
func SetRecordStatementLimit(d time.Duration) (restore func()) {
	prev := recordStatementLimit
	recordStatementLimit = d
	return func() { recordStatementLimit = prev }
}

// RecordingAccountLimit is recordAccountLimit.
var RecordingAccountLimit = recordAccountLimit

// RecordCopyFactor is recordCopyFactor.
const RecordCopyFactor = recordCopyFactor
