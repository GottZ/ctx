package oai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/llmlog"
)

// Recording (issue #571, migration 197): a model consumer with the switch
// record_bodies on has every request it sends through this gateway held
// durably — nothing it sent is served without it, and nothing it sent is
// lost on the way to the log.
//
//   - The stage (RecordingStage, right behind the model-key door) opens a
//     recording for every request of such a consumer: an id, the door's
//     identity, the declared length, and the status the client gets
//     (recordingWriter). Every other consumer passes it untouched — no
//     wrapper, no allocation, no database call.
//   - The route hands it the body as soon as it is read (whole, or the part a
//     failed read got) and, before its walk — before the first backend
//     attempt and before any queue wait —, commits it (open: an INSERT of the
//     row in state open). A request whose row cannot be committed — the
//     database refuses, does not answer within recordWriteTimeout, or the
//     recording account has no room within the wait the gateway grants a
//     request anyway — is not served: 503 recording_unavailable,
//     x-should-retry: true, nothing goes to a backend. Every attempt of the
//     walk checks the commit again (ready).
//   - A non-streamed answer (chat, rerank; embeddings without the vectors)
//     is committed with the outcome before its first byte is written; a
//     failure there answers the request 503 recording_unavailable instead.
//     Every answer that is not a 2xx — a refusal, an error, a backend's
//     rejection whose text the gateway relays — is held from the client by
//     the stage's writer until the request's outcome is committed with its
//     bytes (release); one whose row cannot take it once the row was opened
//     (the request reached its walk) is 503 recording_unavailable in its
//     place, and that 503 supersedes the row. A request that
//     stops being served while its answer is committed (a revoked key, the
//     model API switched off — heldStillServes) gets that refusal, never the
//     answer, and its outcome supersedes the committed answer in the row;
//     so does the 503 of an answer whose commit failed (it may have gone
//     through), and the one of a panic after the commit. A stream keeps
//     every line it relays (captured before the relay takes it) and the
//     error frame that ends it, and commits them when it ends; what a stream
//     already sent cannot be taken back, so a stream whose end cannot be
//     committed leaves its row open — the request held, the answer not — and
//     is counted (stream_answers_unrecorded).
//   - When the request has ended — the stage, after the route returned or
//     panicked — its outcome is committed: the open row is ended, or a
//     request the gateway refused before it opened one gets its row there,
//     with what was read of the body — a body no stage read (a declared
//     length over the cap, an unknown path, a full in-flight budget) is read
//     then, up to the cap (keepUnread). A request for which no row could be
//     written at all is counted (unrecordable); it was refused, never served.
//     A body that is still arriving when the daemon stops is cut off one
//     statement's bound later (cutRead): its row has what came.
//
// The writes are synchronous and never queued; at most
// maxRecordingStatements of them run at once (a slot), so a hanging
// database binds that many connections of the process pool, never all of
// them. What they copy — pgx encodes a parameter into its own buffer and that
// into the connection's write buffer — and what a stream or a rerank answer
// keeps is held against ONE process-wide account (recordingAccount), not
// against the request's in-flight reservation: the switch changes no booking
// of the request, so a recorded request meets the same refusals as any other
// plus the one of its own. A write waits for a slot and for room in the
// account (backpressure, waiting_statements in GET /api/status), an outcome
// as long as a hold; it never drops what it was given. The final
// statement of a captured answer takes its copies even past the account's
// bound (at most maxRecordingStatements at once): it already holds its
// capture, and waiting for room the other captures hold could wait on itself.
// So does the row of a body read for it alone.

// recordingMessage is its text.
const recordingMessage = "The request could not be recorded; retry shortly."

// recordWriteTimeout bounds one recording statement (open, finish, insert):
// the database's share of the request frame. A named constant like llmlog's
// insertTimeout: it bounds the gateway's own bookkeeping, it is no policy of
// anybody's.
const recordWriteTimeout = 5 * time.Second

// recordStatementLimit is the bound in use; tests shorten it
// (export_test.go).
var recordStatementLimit = recordWriteTimeout

// recordAccountFloor is the recording account's size at the default caps:
// with gateway.inflight_budget's default of 512 MiB inside the container's
// 1536 MiB (docs/operations.md "Recording a consumer"). Larger caps raise it
// (recordAccountLimit) so that the largest request always fits.
const recordAccountFloor = 128 << 20

// maxRecordingStatements bounds the recording statements that run at once,
// process-wide — fixed in the code like llmlog's maxConcurrentInserts: it
// bounds the process's own use of its pool, it is no policy of anybody's.
const maxRecordingStatements = 4

// recordSlots are the statement slots.
var recordSlots = make(chan struct{}, maxRecordingStatements)

// recordWaiting counts the statements that wait for room in the account or
// for a slot (RecordingSnapshot.WaitingStatements): the recording's backlog.
var recordWaiting atomic.Int64

// recordCopyFactor is what one recording statement allocates per byte it
// carries: pgx encodes the parameter into its argument buffer, the Bind
// message copies it into the connection's write buffer, which grows by
// append once more on the next field (llmlog's TestRecordingStatementCost
// measured 2.0–2.3 × for bodies of 64 KiB to 8 MiB). Garbage after the
// statement, held against the account until it returns.
const recordCopyFactor = 3

// recordAccountLimit is the account's size under s: the floor, or what the
// row of a refused request at the caps holds while it is written — its body
// and the statement's copies —, whichever is larger.
func recordAccountLimit(s Settings) int64 {
	return max(int64(recordAccountFloor), (1+recordCopyFactor)*int64(max(s.MaxRequestBytes, s.MaxResponseBytes)))
}

// errRecordingUnavailable is the cause of a run whose recording failed (a
// stream's capture without room): verdict answers it.
var errRecordingUnavailable = errors.New("oai: the request could not be recorded")

// errHeldPastDeadline is heldStillServes' cause for an answer whose commit
// ended after the request's deadline: refuseHeld answers it 503
// recording_unavailable — the hold took the request past its time.
var errHeldPastDeadline = errors.New("oai: the answer's commit ended past the request's deadline")

// recordingAccount is a process-wide account of recorded bytes held
// (statement copies, captured answers). acquire waits for room; release
// wakes every waiter.
type recordingAccount struct {
	mu   sync.Mutex
	held int64
	wake chan struct{}
}

var recAccount = &recordingAccount{wake: make(chan struct{})}

// unreadAccount is what the bodies that are read for their row alone hold
// (keepUnread). Its own, because how long such a body takes is up to its
// client: what one that stalls keeps must not be the room the holds of other
// requests wait for. Nobody waits for another consumer's body there either
// (takeUnread).
var unreadAccount = &recordingAccount{wake: make(chan struct{})}

// unreadAccountLimit is unreadAccount's size under s: the smallest in which a
// consumer that holds all it may, half, leaves the next one its share, half of
// the rest, for a whole body at the cap.
func unreadAccountLimit(s Settings) int64 { return 4 * s.MaxRequestBytes }

// takeUnread books the room of a body of up to size bytes that is read for its
// row alone, before its first byte, and reports how much of it may be read: a
// body that has begun is cut by its client and its time only, never by what
// another request takes meanwhile.
//
//   - Its room is in unreadAccount as long as the consumer's bodies leave as
//     much free there as they hold: however many clients stall, the next
//     consumer finds room.
//   - Beyond that share it is in the in-flight budget, where every body a route
//     reads stands (SpillsInto), when that has room.
//   - A consumer whose bodies would pass half of unreadAccount, or find room in
//     neither, waits for its own ones, until waitsUntil (0: in vain).
//   - One that has none does not wait: a consumer's body never waits for
//     another's. It gets the share it can have, and is cut there. That takes
//     two other consumers with all they may hold and a full in-flight budget:
//     beside one, half of the rest is a whole body at the cap.
func (rr *requestRecording) takeUnread(size int64, s Settings) (room int64) {
	recordWaiting.Add(1)
	defer recordWaiting.Add(-1)
	ctx, cancel := rr.waitContext(context.Background(), time.Until(rr.waitsUntil))
	defer cancel()
	for {
		room, wake := rr.tryUnread(size, s)
		if wake != nil {
			select {
			case <-wake:
				continue
			case <-ctx.Done():
			}
		}
		if room == 0 {
			slog.Warn("gateway: no room to read the body of a refused request for its recording — the row holds its declared size",
				"consumer_id", rr.req.ConsumerID, "recording_id", rr.req.ID, "error", ctx.Err())
		}
		return room
	}
}

// tryUnread is one round of takeUnread; wake is set when the body has to wait
// for others of its consumer.
func (rr *requestRecording) tryUnread(size int64, s Settings) (room int64, wake <-chan struct{}) {
	unreadAccount.mu.Lock()
	defer unreadAccount.mu.Unlock()
	limit, own := unreadAccountLimit(s), rr.stats.unread
	free := limit - unreadAccount.held
	within := own == 0 || own+size <= limit/2
	switch {
	case within && own+size <= free-size:
		room = size
	case within && rr.spill(size, s):
		rr.unread, rr.stats.unread = size, own+size
		return size, nil
	case own > 0:
		return 0, unreadAccount.wake
	default:
		room = max(free/2, 0)
	}
	unreadAccount.held += room
	rr.unread, rr.stats.unread = room, own+room
	return room, nil
}

// spill books n bytes in the in-flight budget.
func (rr *requestRecording) spill(n int64, s Settings) bool {
	if rr.stage.budget == nil {
		return false
	}
	res := rr.stage.budget.NewReservation(s.InflightBudget)
	if !res.Grow(n) {
		return false
	}
	rr.spilled = res
	return true
}

// shrinkUnread gives back what the body holds of its room beyond n bytes, for
// the bodies of its consumer that wait.
func (rr *requestRecording) shrinkUnread(n int64) {
	back := rr.unread - n
	if back <= 0 {
		return
	}
	unreadAccount.mu.Lock()
	rr.stats.unread -= back
	if rr.spilled == nil {
		unreadAccount.held -= back
	}
	close(unreadAccount.wake)
	unreadAccount.wake = make(chan struct{})
	unreadAccount.mu.Unlock()
	if rr.spilled != nil {
		rr.spilled.ShrinkTo(n)
	}
	rr.unread = n
}

func (a *recordingAccount) now() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held
}

// RecordingHeld is the bytes the recording holds now: its account and the one
// of the bodies read for their row alone.
func RecordingHeld() int64 { return recAccount.now() + unreadAccount.now() }

// tryAcquire takes n bytes at once or not at all.
func (a *recordingAccount) tryAcquire(n, limit int64) bool {
	if n <= 0 {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.held+n > limit {
		return false
	}
	a.held += n
	return true
}

// acquire takes n bytes, waiting for room until ctx ends; n beyond the
// whole account never fits.
func (a *recordingAccount) acquire(ctx context.Context, n, limit int64) error {
	if n > limit {
		return errors.New("oai: a recording larger than the recording account")
	}
	for {
		a.mu.Lock()
		if n <= 0 || a.held+n <= limit {
			a.held += max(n, 0)
			a.mu.Unlock()
			return nil
		}
		wake := a.wake
		a.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// take adds n bytes whatever the bound (a captured answer's final copies).
func (a *recordingAccount) take(n int64) {
	if n <= 0 {
		return
	}
	a.mu.Lock()
	a.held += n
	a.mu.Unlock()
}

// release gives n bytes back and wakes the waiters.
func (a *recordingAccount) release(n int64) {
	if n <= 0 {
		return
	}
	a.mu.Lock()
	a.held -= n
	close(a.wake)
	a.wake = make(chan struct{})
	a.mu.Unlock()
}

// RecordingStore is where the requests of recording consumers are held
// (llmlog.Recordings over the process pool, cmd/ctxd). Each call returns nil
// only once its statement is committed.
type RecordingStore interface {
	Open(ctx context.Context, q llmlog.RecordedRequest) error
	Finish(ctx context.Context, id string, o llmlog.RecordedOutcome) error
	Insert(ctx context.Context, q llmlog.RecordedRequest, o llmlog.RecordedOutcome) error
}

// RecordingStage is the stage right behind the model-key door that opens a
// recording for every request of a recording consumer (the package comment
// above). One per process, shared by /v1 and /v2 like the door.
type RecordingStage struct {
	store    RecordingStore
	consumer func(context.Context) *auth.ConsumerAuth
	settings func() Settings
	maxWait  func() time.Duration
	// lifecycle ends when the daemon stops (StopsWith); nil: never.
	lifecycle context.Context
	budget    *Budget // SpillsInto; nil: none
}

// SpillsInto names the in-flight budget, before the stage serves: a body that
// is read for its row alone and has no room in unreadAccount takes it there
// (takeUnread).
func (s *RecordingStage) SpillsInto(b *Budget) { s.budget = b }

// StopsWith binds the stage's waits to the daemon's lifecycle, before it
// serves: once lifecycle has ended, a statement waits for its turn no longer
// than one may run (recordStatementLimit), and so long a body that is still
// arriving has to end (cutRead), so that every row and outcome is written, or
// counted and logged as not written, while the shutdown runs — not cut off
// with the process after the longer wait of a hold or of a client.
func (s *RecordingStage) StopsWith(lifecycle context.Context) { s.lifecycle = lifecycle }

// afterStop runs f recordStatementLimit after the end of lifecycle, or after
// now when it has ended. stop takes that back while lifecycle runs.
func afterStop(lifecycle context.Context, f func()) (stop func() bool) {
	limit := recordStatementLimit // read here: a test restores it without waiting for the goroutine
	return context.AfterFunc(lifecycle, func() { time.AfterFunc(limit, f) })
}

// NewRecordingStage builds the stage over store, the door's consumer
// (handler.ConsumerAuthFromContext), the gateway settings and the
// dispatcher's external wait budget (the longest a request waits for room
// in the recording account). A nil store refuses every request of a
// recording consumer (recording_unavailable) — fail-closed.
func NewRecordingStage(store RecordingStore, consumer func(context.Context) *auth.ConsumerAuth,
	settings func() Settings, maxWait func() time.Duration) *RecordingStage {
	return &RecordingStage{store: store, consumer: consumer, settings: settings, maxWait: maxWait}
}

// Handler is the stage.
func (s *RecordingStage) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ca := s.consumer(r.Context())
		if ca == nil || !ca.RecordBodies {
			next.ServeHTTP(w, r)
			return
		}
		rr := s.begin(ca, r)
		rr.w, rr.entry = w, w.Header().Clone() // entry: what a replaced answer starts from (release)
		if s.lifecycle != nil && r.ContentLength != 0 {
			stop := afterStop(s.lifecycle, rr.cutRead)
			defer stop()
		}
		defer func() {
			p := recover()
			rr.endStage(p, w, r)
			if p != nil {
				panic(p)
			}
		}()
		next.ServeHTTP(recordingWriter{ResponseWriter: w, rr: rr}, r.WithContext(withRecording(r.Context(), rr)))
	})
}

// begin opens the request's recording and counts its admission.
func (s *RecordingStage) begin(ca *auth.ConsumerAuth, r *http.Request) *requestRecording {
	id, err := uuid.NewV7()
	if err != nil {
		id = uuid.New()
	}
	rr := &requestRecording{stage: s, acct: recAccount, access: AccessRecordFrom(r.Context()), client: r.Context(), req: llmlog.RecordedRequest{
		ID: id.String(), ConsumerID: ca.ConsumerID, ModelKeyID: ca.ModelKeyID, Path: r.URL.Path,
		ClientRequestID: clientRequestID(r), Declared: r.ContentLength,
	}}
	if r.ContentLength < 0 {
		rr.req.Declared = -1
	}
	rr.stats = recStats.admit(ca.ConsumerID)
	return rr
}

// requestRecording is one request's recording. Its fields are the request
// goroutine's (the route and the stage run on it); status alone is written
// by the response writer, which a stream's grace timer can call too.
type requestRecording struct {
	stage  *RecordingStage
	acct   *recordingAccount
	access *AccessRecord // the access log's record: the refusal's code
	// client is the request's own context at the stage, which the door's
	// registry ends with auth.ErrCredentialRevoked (release).
	client context.Context
	req    llmlog.RecordedRequest
	stats  *recordingConsumerStats

	w http.ResponseWriter // the stage's

	statusMu sync.Mutex
	status   int
	writeBy  time.Time // the connection's write deadline, as the route set it last (keepWritable)
	// The answer held from the client (hold, keep, release; under
	// statusMu): a non-2xx answer the route wrote — its status heldCode and
	// its bytes heldBody — is kept until its outcome is committed. passed:
	// something went to the client unheld. entry: the response headers at
	// the stage, which a replaced answer starts from.
	holding, passed bool
	heldCode        int
	heldBody        []byte
	entry           http.Header
	// readDone: nothing reads the body any more; cut: its read was ended
	// (cutRead; both under statusMu).
	readDone, cut bool

	// row: a row of the request is committed (open, or inserted at the
	// end); opened: it was opened before the walk; ended: its outcome is
	// committed (or known to be there); settled: the row holds the outcome
	// the client gets (end); inserted: the row of a request refused before
	// its walk was attempted (once: endInRoute or the stage).
	row, opened, ended, settled, inserted bool
	// bodyRead: a route read the body, or what it got of it (setBody).
	bodyRead bool
	// unfinished: the outcome of an opened row could not be committed.
	unfinished bool
	// panicked: a panic ended the request (endStage): what it holds is the
	// recovery's answer, and release does not run.
	panicked bool
	// withheld: an answer was committed — or may have been: its commit
	// failed — and the client does not get it (withhold); the request's
	// outcome supersedes it.
	withheld bool

	// capture is a stream's relayed lines or a rerank answer; held is what
	// it takes of the account; streamed: a stream relayed at least one line.
	capture  []byte
	held     int64
	streamed bool

	// inflight is the in-flight reservation a refused request's row still
	// waits under (endInRoute); nil once the account holds the body.
	inflight *Reservation
	// unread is what a body read for its row alone holds (takeUnread): of
	// spilled when that is set, else of unreadAccount; waitsUntil is when its
	// wait for room, its arrival and the row's wait for a slot together end.
	unread     int64
	spilled    *Reservation
	waitsUntil time.Time
}

type recordingKey struct{}

func withRecording(ctx context.Context, rr *requestRecording) context.Context {
	return context.WithValue(ctx, recordingKey{}, rr)
}

// recordingFrom is the request's recording; nil for a consumer that does not
// record.
func recordingFrom(ctx context.Context) *requestRecording {
	rr, _ := ctx.Value(recordingKey{}).(*requestRecording)
	return rr
}

// routeRecording is the recording a route works with: the stage's, or — for
// a recording consumer whose request reached the route without the stage (a
// wiring defect) — false: the route refuses it, it does not serve it
// unrecorded.
func routeRecording(r *http.Request, ca *auth.ConsumerAuth, op string) (*requestRecording, bool) {
	rr := recordingFrom(r.Context())
	if rr == nil {
		if ca != nil && ca.RecordBodies {
			slog.Error("gateway: a recording consumer's request reached the route without the recording stage (wiring defect) — refused",
				"path", r.URL.Path)
			return nil, false
		}
		return nil, true
	}
	rr.req.Op = op
	return rr, true
}

// setBody hands the recording what the route read of the body (whole when
// complete). Nil-safe: a request that does not record does nothing.
func (rr *requestRecording) setBody(body []byte, complete bool) {
	if rr == nil {
		return
	}
	rr.req.Body, rr.req.Complete, rr.bodyRead = body, complete, true
	rr.endRead()
}

// endRead notes that nothing reads the request's body any more.
func (rr *requestRecording) endRead() {
	rr.statusMu.Lock()
	rr.readDone = true
	rr.statusMu.Unlock()
}

// cutRead ends the read of the request's body where it is: the read fails and
// the row has what came. Nothing once nothing reads the body: the deadline is
// the connection's, where net/http then reads on to see the client leave, and
// a read that fails there ends the context of the requests after this one too
// (keepUnread closes the connection for a body that ended at that moment).
func (rr *requestRecording) cutRead() {
	rr.statusMu.Lock()
	defer rr.statusMu.Unlock()
	if !rr.readDone {
		rr.cut = true
		_ = http.NewResponseController(rr.w).SetReadDeadline(time.Now())
	}
}

// parsed notes the model name and the stream flag the route's parse read.
func (rr *requestRecording) parsed(model string, stream bool) {
	if rr == nil {
		return
	}
	rr.req.Model, rr.req.Stream = model, &stream
}

// ready reports whether the request may reach a backend: it does not record,
// or its row is open.
func (rr *requestRecording) ready() bool { return rr == nil || rr.opened }

// open commits the request's row before the walk; false when it cannot —
// the caller refuses the request (refuseRecording) and serves nothing. The
// wait for room and a slot is the dispatcher's external wait budget, the
// statement recordWriteTimeout.
func (rr *requestRecording) open(ctx context.Context) bool {
	if rr == nil || rr.opened {
		return true
	}
	if rr.stage.store == nil {
		slog.Error("gateway: a recording consumer's request without a recording store (wiring defect) — refused")
		return false
	}
	err := rr.statement(ctx, rr.holdWait(), recordCopyFactor*int64(len(rr.req.Body)), false,
		func(sctx context.Context) error { return rr.stage.store.Open(sctx, rr.req) })
	if err != nil {
		slog.Warn("gateway: a request could not be recorded — refused", "consumer_id", rr.req.ConsumerID, "bytes", len(rr.req.Body), "error", err)
		return false
	}
	rr.row, rr.opened = true, true
	return true
}

// holdWait is how long a recording statement waits for room in the account
// and for a slot: the wait the gateway grants a request anyway (the
// dispatcher's external wait budget), at least one statement's own bound. A
// hold and an outcome wait alike — a backlog of a database that still takes
// rows slows the answers of the consumer that records, and an outcome is
// given up no earlier than a hold.
func (rr *requestRecording) holdWait() time.Duration {
	if !rr.waitsUntil.IsZero() { // keepUnread has waited for the same row
		return max(time.Until(rr.waitsUntil), recordStatementLimit)
	}
	return max(rr.stage.maxWait(), recordStatementLimit)
}

// statement runs one recording statement: n bytes of the account first
// (waiting for room until wait ends), then a slot (waiting until wait ends),
// then fn under recordWriteTimeout. In this order nobody waits while holding
// a slot — a slot holder only waits for the database. force (the final copies
// of a captured answer or of a body read for its row alone, whose bytes are
// held already) takes its n bytes past the bound, and only once it
// holds a slot: taking does not wait, and the forced copies at any moment
// are those of at most maxRecordingStatements statements.
func (rr *requestRecording) statement(ctx context.Context, wait time.Duration, n int64, force bool, fn func(context.Context) error) error {
	defer rr.keepWritable()
	if err := rr.admitStatement(ctx, wait, n, force); err != nil {
		return err
	}
	if !force {
		defer rr.acct.release(n)
	}
	defer func() { <-recordSlots }()
	if force {
		rr.acct.take(n)
		defer rr.acct.release(n)
	}
	sctx, scancel := context.WithTimeout(ctx, recordStatementLimit)
	defer scancel()
	return fn(sctx)
}

// admitStatement is statement's wait: n bytes of the account (unless force),
// then a slot. On nil the caller holds both; on an error neither. While it
// runs the statement counts as waiting (RecordingSnapshot). Once the account
// holds a refused request's body, the request's in-flight reservation is let
// go (inflight): from there the body is booked where the recording's own
// memory is, and the wait for the slot and the database is no longer
// anybody else's (issue #574).
func (rr *requestRecording) admitStatement(ctx context.Context, wait time.Duration, n int64, force bool) error {
	recordWaiting.Add(1)
	defer recordWaiting.Add(-1)
	wctx, cancel := rr.waitContext(ctx, wait)
	defer cancel()
	if !force {
		if err := rr.acct.acquire(wctx, n, recordAccountLimit(rr.stage.settings())); err != nil {
			return fmt.Errorf("oai: no room to record: %w", err)
		}
		if rr.inflight != nil {
			rr.inflight.ShrinkTo(0)
			rr.inflight = nil
		}
	}
	select {
	case recordSlots <- struct{}{}:
		return nil
	case <-wctx.Done():
		if !force {
			rr.acct.release(n)
		}
		return fmt.Errorf("oai: no recording slot: %w", wctx.Err())
	}
}

// waitContext bounds a wait for room or a slot: wait, and from the end of the
// daemon's lifecycle on recordStatementLimit (StopsWith).
func (rr *requestRecording) waitContext(ctx context.Context, wait time.Duration) (context.Context, context.CancelFunc) {
	wctx, cancel := context.WithTimeout(ctx, wait)
	if rr.stage.lifecycle == nil {
		return wctx, cancel
	}
	stop := afterStop(rr.stage.lifecycle, cancel)
	return wctx, func() { stop(); cancel() }
}

// keepWritable gives the answer the time every answer has to reach the socket
// (writeMargin) after a statement: the wait for it can end past the write
// deadline the route set, and the client would get a broken connection where
// the row names an answer. It never shortens the deadline the route set.
func (rr *requestRecording) keepWritable() {
	by := time.Now().Add(writeMargin)
	rr.statusMu.Lock()
	set := rr.writeBy
	rr.statusMu.Unlock()
	if set.Before(by) {
		setWriteDeadline(rr.w, by)
	}
}

// answer commits the outcome of a non-streamed answer — status 200 and body
// as the client will get it (nil: an answer not kept, the embedding
// vectors) — before it is written; false when it cannot: the caller answers
// refuseRecording instead. The answer is ready: the request's own deadline
// does not cut its commit short (only the hold's wait and the statement's
// own bound do).
func (rr *requestRecording) answer(ctx context.Context, body []byte) bool {
	if rr == nil {
		return true
	}
	if !rr.opened || rr.ended {
		return false // the walk ran on an open row (ready); anything else is a defect
	}
	if err := rr.finish(context.WithoutCancel(ctx), llmlog.RecordedOutcome{Status: http.StatusOK, Response: body}); err != nil {
		// The commit may have gone through all the same (its acknowledgement
		// lost): the refusal's outcome supersedes whatever the row holds.
		rr.withheld = true
		slog.Warn("gateway: an answer could not be recorded — refused", "consumer_id", rr.req.ConsumerID, "error", err)
		return false
	}
	return true
}

// withhold marks a committed answer the client does not get — the request
// stopped being served between the answer's commit and its write
// (Deps.heldStillServes): the outcome the client gets supersedes it in the
// row (end), and a captured answer is no longer what the client gets.
// Nil-safe.
func (rr *requestRecording) withhold() {
	if rr == nil {
		return
	}
	rr.withheld = true
	rr.dropCapture()
}

// heldStillServes is the check between a held answer's commit and its write
// (D8 for the time the commit took; stillServes ran before it): the model
// API switched off, the alias gone (in memory; the grant is read again only
// when the alias registry moved since the entry, as a watcher tick does),
// the shutdown, the key revoked or its consumer deactivated — read on the
// request's own context client, which the door's registry ends with
// auth.ErrCredentialRevoked: the run's context ctx may have passed its
// deadline during the commit, and a context that ended keeps its first
// cause —, and last the request's deadline itself: the commit is not cut by
// it (answer), but an answer whose commit ended past it is refused
// (errHeldPastDeadline), never sent. A cause: the answer does not go out —
// the route answers it (refuseHeld) and withholds the answer.
func (d Deps) heldStillServes(ctx, client context.Context, t watchTarget) error {
	if _, err := d.recheck(ctx, t, t.gen, false); err != nil {
		return err
	}
	if d.Lifecycle != nil && d.Lifecycle.Err() != nil {
		return errShutdown
	}
	if cause := context.Cause(client); errors.Is(cause, auth.ErrCredentialRevoked) {
		return cause
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errHeldPastDeadline
	}
	return nil
}

// refuseHeld answers a request whose held answer heldStillServes stopped
// with the refusal the route's verdict gives that cause — written here, not
// through the verdict, which reads the run's context: past its deadline that
// context's cause is the deadline whatever ended the request since. It
// returns the refusal's code.
func refuseHeld(cause error, rec *AccessRecord, w http.ResponseWriter, r *http.Request) string {
	switch {
	case errors.Is(cause, errGatewayOff):
		rec.Reason = CodeNotFound
		NotFound(w, r)
		return CodeNotFound
	case errors.Is(cause, errModelGone):
		refuseModelNotFound(w, r)
		return CodeModelNotFound
	case errors.Is(cause, errShutdown):
		rec.Reason = CodeInternalError
		WriteCode(w, CodeInternalError, shutdownMessage, true)
		return CodeInternalError
	case errors.Is(cause, errHeldPastDeadline):
		refuseRecording(rec, w)
		return CodeRecordingUnavailable
	}
	rec.Reason = CodeInvalidAPIKey // auth.ErrCredentialRevoked
	WriteInvalidAPIKey(w)
	return CodeInvalidAPIKey
}

// finish commits o on the open row. The statement's copies of o.Response
// wait for room for an answer of the request's own (a chat answer); for a
// captured one (a stream's lines, a rerank answer) they are taken past the
// bound — the capture is held already.
func (rr *requestRecording) finish(ctx context.Context, o llmlog.RecordedOutcome) error {
	captured := len(o.Response) > 0 && len(rr.capture) > 0 && &o.Response[0] == &rr.capture[0]
	err := rr.statement(ctx, rr.holdWait(), recordCopyFactor*int64(len(o.Response)), captured,
		func(sctx context.Context) error { return rr.stage.store.Finish(sctx, rr.req.ID, o) })
	if err != nil {
		return err
	}
	rr.ended = true
	return nil
}

// capture appends one piece of the answer — a stream's line before the
// relay takes it, a part of a rerank answer — against the account (no
// wait: the answer is being produced); false when there is no room: the
// caller ends the request (errRecordingUnavailable) instead of sending a
// piece it did not keep. Nil-safe.
func (rr *requestRecording) addCapture(p []byte) bool {
	if rr == nil || len(p) == 0 {
		return true
	}
	if need := len(rr.capture) + len(p); need > cap(rr.capture) {
		grown := max(2*cap(rr.capture), need)
		booked := int64(grown) // the buffer; its final statement's copies come at finish
		if !rr.acct.tryAcquire(booked, recordAccountLimit(rr.stage.settings())) {
			return false
		}
		next := make([]byte, len(rr.capture), grown)
		copy(next, rr.capture)
		rr.acct.release(rr.held) // the old buffer: garbage from here on
		rr.capture, rr.held = next, booked
	}
	rr.capture = append(rr.capture, p...)
	return true
}

// keepErrorFrame appends the error frame that ends a committed stream to its
// capture: it is what the client got last, and it can carry a backend's text
// (gateway.relay_upstream_4xx_messages, on a stream its grace committed;
// issue #574). It is taken past the account's bound — one envelope per
// stream, whose message the gateway cuts (relayTextMax) — because a stream
// that ends for want of room says so in this very frame. undo takes the
// frame back when it did not go out.
func (rr *requestRecording) keepErrorFrame(line []byte) (undo func()) {
	streamed := rr.streamed
	if need := len(rr.capture) + len(line); need > cap(rr.capture) {
		next := make([]byte, len(rr.capture), need)
		copy(next, rr.capture)
		rr.acct.take(int64(need))
		rr.acct.release(rr.held) // the old buffer: garbage from here on
		rr.capture, rr.held = next, int64(need)
	}
	rr.capture = append(rr.capture, line...)
	rr.streamed = true
	return func() {
		rr.dropCaptureTail(len(line))
		rr.streamed = streamed
	}
}

// captureWriter writes into the request's capture (a rerank answer, kept
// whole before it goes out); a write it has no room for fails.
type captureWriter struct{ rr *requestRecording }

func (w captureWriter) Write(p []byte) (int, error) {
	if !w.rr.addCapture(p) {
		return 0, errRecordingUnavailable
	}
	return len(p), nil
}

// dropCaptureTail takes back the last n captured bytes (a line the relay
// refused after the capture took it).
func (rr *requestRecording) dropCaptureTail(n int) {
	if rr == nil || n <= 0 || n > len(rr.capture) {
		return
	}
	rr.capture = rr.capture[:len(rr.capture)-n]
}

// id is the request's recording id ("" without a recording).
func (rr *requestRecording) id() string {
	if rr == nil {
		return ""
	}
	return rr.req.ID
}

// mark puts the recording on the request's llmlog row: metadata.gw.recorded
// and recording_id — and the row carries no bodies (llmlog.GatewayEntry):
// the recording is their one place. Nil-safe.
func (rr *requestRecording) mark(row *llmlog.GatewayRow) {
	if rr == nil {
		return
	}
	row.Recorded, row.RecordingID = true, rr.req.ID
}

// logsBodies reports whether the request's llmlog row wants its bodies under
// gateway.body_logging policy (failed: the request's outcome is an error).
// Never for a request that records: its row carries none (mark), so the
// route builds and books no text for it. Nil: a consumer that does not
// record.
func (rr *requestRecording) logsBodies(policy string, failed bool) bool {
	return rr == nil && (policy == llmlog.BodyLoggingFull || policy == llmlog.BodyLoggingErrors && failed)
}

// noteStreamed marks that a stream relayed a line.
func (rr *requestRecording) noteStreamed() {
	if rr != nil {
		rr.streamed = true
	}
}

// writeStatus is what recordingWriter saw first (0: nothing written).
func (rr *requestRecording) writeStatus() int {
	rr.statusMu.Lock()
	defer rr.statusMu.Unlock()
	return rr.status
}

func (rr *requestRecording) noteStatus(code int) {
	rr.statusMu.Lock()
	if rr.status == 0 {
		rr.status = code
	}
	rr.statusMu.Unlock()
}

// end commits the request's outcome once it has ended (endInRoute,
// endStage): the open row ends with the status the client got, code and a
// stream's or a rerank answer's captured bytes; a request refused before its
// walk gets its row with what was read of the body — the body and the
// statement's copies held against the account, waiting for room while the
// request's in-flight reservation still books the body (endInRoute); a body
// read for the row alone stands in unreadAccount, and only the copies are
// taken, past the bound. A failure is counted, never retried later.
func (rr *requestRecording) end(code string) {
	if rr.ended && !rr.withheld {
		rr.settled = true
		rr.dropCapture()
		return
	}
	defer rr.dropCapture()
	ctx := context.Background()
	o := llmlog.RecordedOutcome{Status: rr.writeStatus(), Code: code, Supersedes: rr.withheld}
	if held := rr.heldAnswer(); held != nil {
		o.Response = held // what the client gets: the held answer, not a capture
	} else if len(rr.capture) > 0 {
		o.Response = rr.capture
	}
	if rr.opened {
		rr.req.Body = nil // in the row since the open
		if err := rr.finish(ctx, o); err != nil {
			rr.unfinished = true
			if rr.panicked || !rr.holdingAnswer() {
				rr.logUnfinished(err)
			} // a held answer: release answers 503 in its place and supersedes the row (endStage)
			return
		}
		rr.settled = true
		return
	}
	if rr.inserted {
		return // attempted in the route (endInRoute): its body is not held past the reservation
	}
	rr.inserted = true
	if rr.stage.store == nil {
		slog.Error("gateway: a recording consumer's request without a recording store (wiring defect) — not recorded",
			"consumer_id", rr.req.ConsumerID)
		return
	}
	n, unread := recordCopyFactor*int64(len(rr.req.Body)+len(o.Response)), rr.unread > 0
	if !unread {
		n += int64(len(rr.req.Body))
	}
	if err := rr.statement(ctx, rr.holdWait(), n, unread,
		func(sctx context.Context) error { return rr.stage.store.Insert(sctx, rr.req, o) }); err != nil {
		slog.Error("gateway: a refused request of a recording consumer could not be recorded", "consumer_id", rr.req.ConsumerID, "error", err)
		return
	}
	rr.row, rr.ended, rr.settled = true, true, true
}

// logUnfinished is the ERROR of a request whose outcome could not be
// recorded: its row stays open — or, answer_withheld, it may keep an answer
// the client did not get (its commit went through before the request
// stopped being served, or its acknowledgement was lost).
func (rr *requestRecording) logUnfinished(err error) {
	slog.Error("gateway: the outcome of a recorded request could not be recorded — its row stays open",
		"consumer_id", rr.req.ConsumerID, "recording_id", rr.req.ID, "stream_answer_lost", rr.streamed,
		"answer_withheld", rr.withheld, "error", err)
}

// supersedeReplaced writes the outcome o of a held answer that release
// replaced — with 503 recording_unavailable when its row's commit failed
// (it may have gone through all the same), with the 401 of a key revoked
// after the commit —: o supersedes whatever the row holds. A failure counts
// the request as unfinished: its row does not hold what the client got.
func (rr *requestRecording) supersedeReplaced(o llmlog.RecordedOutcome) {
	rr.withheld = true
	o.Supersedes = true
	if err := rr.finish(context.Background(), o); err != nil {
		rr.unfinished = true
		rr.logUnfinished(err)
		return
	}
	rr.unfinished, rr.settled = false, true
}

// endInRoute writes the row of a request the route refused before its walk
// while the request's in-flight reservation still books the body the route
// read: the budget stage (InflightBudget) runs inside the recording stage
// and releases the reservation when the route returns, so a row written at
// the stage would hold the body booked nowhere while it waits for room in
// the recording account. Written here, that wait holds the body's own bytes
// of the reservation — the rest (the request's copies, the scan's share, the
// answer's reserve) goes back first, as it does when an unrecorded request
// is refused — and once the account has room for the body nothing of it
// (admitStatement): a refused request takes from the budget it shares with
// every other consumer only what the recording cannot hold yet (issue
// #574). The body is let go after the attempt, written or not (a row that
// could not be written counts as unrecordable, as at the stage). A request
// that was opened, and every request a panic ends, ends at the stage. w is
// the route's writer: the 503 recording_unavailable goes out before the
// attempt, as at the stage; r is the route's request (the reservation).
// Nil-safe.
func (rr *requestRecording) endInRoute(w http.ResponseWriter, r *http.Request) {
	if rr == nil || rr.opened || rr.ended || rr.inserted || !rr.bodyRead {
		return // a body the route did not read is read at the stage (keepUnread)
	}
	if cap(rr.req.Body) > len(rr.req.Body) {
		// A declared body cut short stands in a buffer of its declared size:
		// what waits is what was read.
		rr.req.Body = bytes.Clone(rr.req.Body)
	}
	if rr.inflight = ReservationFrom(r.Context()); rr.inflight != nil {
		rr.inflight.ShrinkTo(int64(len(rr.req.Body)))
	}
	code := ""
	if rr.access != nil {
		code = rr.access.Reason
	}
	if code == CodeRecordingUnavailable {
		_ = http.NewResponseController(w).Flush()
	}
	rr.end(code)
	rr.req.Body, rr.inflight = nil, nil
}

// keepUnread reads the body of a request that was refused before anything
// read it — a declared length over gateway.max_request_bytes, an unknown
// path, a wrong method, a refusal of the ingress, a full in-flight budget —
// for its row: up to gateway.max_request_bytes, as much as a route reads of
// a chunked body, request_complete when that is all of it (issue #574). It
// has holdWait to arrive, its wait for the consumer's other bodies included
// (takeUnread); one that stalls is cut off there, or when the daemon stops,
// and leaves what came; one that never got its turn leaves its declared size.
// letGo gives back what the body holds, once its row is written or given up.
func (rr *requestRecording) keepUnread(r *http.Request) (letGo func()) {
	letGo = func() {}
	if st := rr.writeStatus(); st >= http.StatusOK && st < http.StatusMultipleChoices {
		return letGo // answered: a model list, whose request has no body to keep
	}
	if rr.bodyRead || r.Body == nil || r.Body == http.NoBody || rr.stage.store == nil {
		return letGo
	}
	s := rr.stage.settings()
	size := s.MaxRequestBytes // a chunked body can be any size
	if r.ContentLength > 0 {
		size = min(size, r.ContentLength)
	}
	rr.waitsUntil = time.Now().Add(rr.holdWait())
	room := rr.takeUnread(size, s)
	if room == 0 {
		return letGo
	}
	letGo = func() {
		rr.req.Body = nil
		rr.shrinkUnread(0)
	}
	late := time.AfterFunc(time.Until(rr.waitsUntil), rr.cutRead)
	defer late.Stop()
	body, whole := readUnread(r, room)
	rr.setBody(body, whole)
	rr.shrinkUnread(int64(cap(body))) // it has arrived: what it did not need is free
	if !whole && room < size && int64(len(body)) == room {
		slog.Warn("gateway: no room to read on in the body of a refused request for its recording — the row holds what came",
			"consumer_id", rr.req.ConsumerID, "recording_id", rr.req.ID, "bytes", len(body))
	}
	if rr.cut { // settled: setBody ended the read
		rr.w.Header().Set("Connection", "close")
	}
	return letGo
}

// readUnread reads up to room bytes of r's body into a buffer that grows as
// they come. whole: that is all of it.
func readUnread(r *http.Request, room int64) (body []byte, whole bool) {
	for int64(len(body)) < room {
		if len(body) == cap(body) {
			next := min(max(2*int64(cap(body)), readChunkMin), room)
			body = append(make([]byte, 0, next), body...) // the old buffer: garbage from here on
		}
		n, err := r.Body.Read(body[len(body):cap(body)])
		body = body[:len(body)+n]
		if err != nil {
			return body, errors.Is(err, io.EOF)
		}
	}
	if r.ContentLength > room {
		return body, false
	}
	var probe [1]byte // whole only when nothing follows
	_, err := io.ReadFull(r.Body, probe[:])
	return body, errors.Is(err, io.EOF)
}

// dropCapture gives the captured answer back to the account.
func (rr *requestRecording) dropCapture() {
	rr.acct.release(rr.held)
	rr.capture, rr.held = nil, 0
}

// endStage is the stage's end of the request, after the route returned or
// panicked: the outcome with the access record's code — a recovered panic as
// the 503 internal_error oai.Recover answers, unless the response had begun
// —, then the request's count. r is the request as the stage got it.
func (rr *requestRecording) endStage(p any, w http.ResponseWriter, r *http.Request) {
	code := ""
	if rr.access != nil {
		code = rr.access.Reason
	}
	if p != nil && !rr.answerPassed() {
		// oai.Recover answers the panic: nothing of the route's went out, and
		// its answer — the fixed bytes of WriteInternal — is the row's, over
		// an answer the row holds already (issue #574).
		if rr.ended {
			rr.withhold()
		}
		rr.holdInstead(renderAnswer(WriteInternal))
		code, rr.panicked = CodeInternalError, true
	}
	if p == nil && code == CodeRecordingUnavailable {
		// The database is in trouble: the client gets its 503 now, not after
		// the row's own attempt below (its wait and recordWriteTimeout more).
		_ = http.NewResponseController(w).Flush()
	}
	func() {
		if p == nil {
			defer rr.keepUnread(r)()
		}
		rr.endRead()
		rr.end(code)
	}()
	if p == nil {
		if o := rr.release(w); o != nil {
			rr.supersedeReplaced(*o)
		}
	}
	recStats.done(rr.stats, rr.row, rr.unfinished, rr.unfinished && rr.streamed)
}

// hold reports whether the answer that starts with status code is held from
// the client until the request's outcome is committed (release): every
// answer that is not a 2xx, except the 503 recording_unavailable — that one
// goes out at once (the database is in trouble; endStage flushes it before
// the row's own attempt). A second status of a held answer is dropped, as
// net/http drops a superfluous WriteHeader.
func (rr *requestRecording) hold(code int) bool {
	rr.statusMu.Lock()
	defer rr.statusMu.Unlock()
	switch {
	case rr.holding:
		return true
	case rr.passed || code < http.StatusMultipleChoices || (rr.access != nil && rr.access.Reason == CodeRecordingUnavailable):
		rr.passed = true
		return false
	}
	rr.holding, rr.heldCode = true, code
	return true
}

// keep takes p into the held answer; false when nothing is held — p goes
// to the client. A held answer is an error envelope of the gateway's
// (WriteCode, refuseParam: a message of at most relayTextMax runes), bounded
// like the bytes the client gets.
func (rr *requestRecording) keep(p []byte) bool {
	rr.statusMu.Lock()
	defer rr.statusMu.Unlock()
	if !rr.holding {
		rr.passed = true
		return false
	}
	rr.heldBody = append(rr.heldBody, p...)
	return true
}

// holdingAnswer reports a held answer.
func (rr *requestRecording) holdingAnswer() bool {
	rr.statusMu.Lock()
	defer rr.statusMu.Unlock()
	return rr.holding
}

// heldAnswer is the held answer's bytes (nil: none held).
func (rr *requestRecording) heldAnswer() []byte {
	rr.statusMu.Lock()
	defer rr.statusMu.Unlock()
	if !rr.holding {
		return nil
	}
	if rr.heldBody == nil {
		return []byte{}
	}
	return rr.heldBody
}

// answerPassed reports that something of the route's answer went to the
// client.
func (rr *requestRecording) answerPassed() bool {
	rr.statusMu.Lock()
	defer rr.statusMu.Unlock()
	return rr.passed
}

// holdInstead replaces a held answer — or nothing written — by a, the answer
// the client gets from elsewhere (oai.Recover's 503 after a panic): the row
// records a's status and bytes, and nothing of a goes out from here (release
// does not run on a panic).
func (rr *requestRecording) holdInstead(a *renderedAnswer) {
	rr.statusMu.Lock()
	rr.holding, rr.heldCode, rr.heldBody = true, a.code, a.body.Bytes()
	rr.status = a.code
	rr.statusMu.Unlock()
}

// renderedAnswer is an answer written into memory: the status, headers and
// bytes a writer function produces (WriteInternal for oai.Recover's answer).
type renderedAnswer struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

// renderAnswer is what write writes.
func renderAnswer(write func(http.ResponseWriter)) *renderedAnswer {
	a := &renderedAnswer{header: http.Header{}}
	write(a)
	if a.code == 0 {
		a.code = http.StatusOK
	}
	return a
}

func (a *renderedAnswer) Header() http.Header { return a.header }

func (a *renderedAnswer) WriteHeader(code int) {
	if a.code == 0 {
		a.code = code
	}
}

func (a *renderedAnswer) Write(p []byte) (int, error) {
	if a.code == 0 {
		a.code = http.StatusOK
	}
	return a.body.Write(p)
}

// release writes the held answer once the request's outcome is decided:
// as held when the row holds it (settled) or when the request never reached
// its walk (no open row: a refusal in the gateway's own words, nothing a
// backend sent). Otherwise something else goes out in its place, from the
// headers at the stage and flushed before the row's superseding attempt,
// and release returns that outcome for the row (endStage supersedes it):
// 503 recording_unavailable when the row was opened and could not take what
// the client would get; the 401 invalid_api_key of a key that stopped
// authenticating between the commit of an opened request's held answer and
// this write (read on the request's own context, as heldStillServes does) —
// the held answer can carry a backend's text, and a revoked key gets
// nothing of it.
func (rr *requestRecording) release(w http.ResponseWriter) *llmlog.RecordedOutcome {
	rr.statusMu.Lock()
	holding, code, body := rr.holding, rr.heldCode, rr.heldBody
	rr.holding, rr.heldBody, rr.passed = false, nil, true
	rr.statusMu.Unlock()
	if !holding {
		return nil
	}
	if rr.opened && (!rr.settled || errors.Is(context.Cause(rr.client), auth.ErrCredentialRevoked)) {
		h := w.Header()
		clear(h)
		for k, v := range rr.entry {
			h[k] = v
		}
		if !rr.settled {
			refuseRecording(rr.access, w)
			_ = http.NewResponseController(w).Flush()
			return &llmlog.RecordedOutcome{Status: http.StatusServiceUnavailable, Code: CodeRecordingUnavailable}
		}
		a := renderAnswer(WriteInvalidAPIKey)
		if rr.access != nil {
			rr.access.Reason = CodeInvalidAPIKey
		}
		for k, v := range a.header {
			h[k] = v
		}
		w.WriteHeader(a.code)
		if _, err := w.Write(a.body.Bytes()); err != nil {
			slog.Warn("gateway: failed to write the refusal of a revoked key", "error", err, "recording_id", rr.req.ID)
		}
		_ = http.NewResponseController(w).Flush()
		return &llmlog.RecordedOutcome{Status: a.code, Code: CodeInvalidAPIKey, Response: a.body.Bytes()}
	}
	w.WriteHeader(code)
	if _, err := w.Write(body); err != nil { //nolint:gosec // G705: body is the route's own error envelope (WriteCode, refuseParam — encoding/json's escape), held and written unchanged: the bytes the unrecorded path writes
		slog.Warn("gateway: failed to write a held answer", "error", err, "recording_id", rr.req.ID)
	}
	return nil
}

// refuseRecording answers a request whose recording failed: 503
// recording_unavailable, Retry-After: 1, x-should-retry: true — a fault of
// the gateway's database, not of the request, and no rule's refusal (no
// ledger note).
func refuseRecording(rec *AccessRecord, w http.ResponseWriter) {
	if rec != nil {
		rec.Reason = CodeRecordingUnavailable
	}
	w.Header().Set("Retry-After", overloadedRetryAfter)
	WriteCode(w, CodeRecordingUnavailable, recordingMessage, true)
}

// recordingWriter notes the status the client gets on the request's
// recording and holds a non-2xx answer until its outcome is committed
// (hold). Unwrap lets http.ResponseController reach the connection (flush,
// write deadlines).
type recordingWriter struct {
	http.ResponseWriter
	rr *requestRecording
}

func (w recordingWriter) WriteHeader(code int) {
	if code >= http.StatusOK {
		w.rr.noteStatus(code)
		if w.rr.hold(code) {
			return // held until the outcome is committed (release)
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w recordingWriter) Write(p []byte) (int, error) {
	w.rr.noteStatus(http.StatusOK)
	if w.rr.keep(p) {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

func (w recordingWriter) FlushError() error {
	w.rr.noteStatus(http.StatusOK)
	if w.rr.holdingAnswer() {
		return nil // nothing of a held answer goes out before release
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w recordingWriter) Flush() { _ = w.FlushError() }

// SetWriteDeadline notes the deadline on its way to the connection
// (keepWritable).
func (w recordingWriter) SetWriteDeadline(t time.Time) error {
	w.rr.statusMu.Lock()
	w.rr.writeBy = t
	w.rr.statusMu.Unlock()
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(t)
}

func (w recordingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recordingConsumerStats are one recording consumer's counts in this
// process (GET /api/status, docs/operations.md "Recording a consumer"):
// admitted = in_flight + recorded + unrecordable at every moment.
type recordingConsumerStats struct {
	admitted, inFlight, recorded, unrecordable int64
	unfinished, streamAnswersUnrecorded        int64
	// unread is what the consumer's bodies read for their row alone hold
	// (takeUnread), wherever it is booked; under unreadAccount.mu.
	unread int64
}

// recordingStats are the counts of every recording consumer since the
// process started.
type recordingStats struct {
	mu   sync.Mutex
	by   map[string]*recordingConsumerStats
	from time.Time
}

var recStats = &recordingStats{by: map[string]*recordingConsumerStats{}, from: time.Now().UTC()}

func (s *recordingStats) admit(consumer string) *recordingConsumerStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.by[consumer]
	if c == nil {
		c = &recordingConsumerStats{}
		s.by[consumer] = c
	}
	c.admitted++
	c.inFlight++
	return c
}

func (s *recordingStats) done(c *recordingConsumerStats, row, unfinished, streamLost bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.inFlight--
	if row {
		c.recorded++
	} else {
		c.unrecordable++
	}
	if unfinished {
		c.unfinished++
	}
	if streamLost {
		c.streamAnswersUnrecorded++
	}
}

// RecordingConsumer is one recording consumer's counts in GET /api/status
// (gateway.recording.consumers).
type RecordingConsumer struct {
	ConsumerID string `json:"consumer_id"`
	// Admitted requests passed the door as this consumer since Since; each
	// is in flight, recorded (its row was written to context_llm_recordings
	// — a count in this process's memory, which a deleted row does not
	// lower) or unrecordable (no row could be written: an inference request
	// was refused, not served; a model list may have been answered).
	Admitted     int64 `json:"admitted"`
	InFlight     int64 `json:"in_flight"`
	Recorded     int64 `json:"recorded"`
	Unrecordable int64 `json:"unrecordable"`
	// Unfinished rows were opened and their outcome could not be recorded
	// (they stay open); StreamAnswersUnrecorded are the streams among them
	// that had sent lines.
	Unfinished              int64 `json:"unfinished"`
	StreamAnswersUnrecorded int64 `json:"stream_answers_unrecorded"`
}

// RecordingSnapshot is gateway.recording of GET /api/status.
type RecordingSnapshot struct {
	// ProcessID is context_llm_recordings.process_id of this process's
	// rows, Since when its counts began.
	ProcessID string    `json:"process_id"`
	Since     time.Time `json:"since"`
	// HeldBytes is what the recording account holds now.
	HeldBytes int64 `json:"held_bytes"`
	// WaitingStatements are the recording statements that wait now — for
	// room in the account or for one of the statement slots —, and the bodies
	// read for their row alone that wait for others of their consumer: above 0
	// for longer than a moment, the database takes the rows slower than the
	// recording consumers send them, or a client stalls in such bodies.
	WaitingStatements int64               `json:"waiting_statements"`
	Consumers         []RecordingConsumer `json:"consumers"`
}

// RecordingStats is the snapshot of this process's recording counts, sorted
// by consumer.
func RecordingStats() RecordingSnapshot {
	snap := RecordingSnapshot{ProcessID: llmlog.ProcessID, HeldBytes: RecordingHeld(),
		WaitingStatements: recordWaiting.Load(), Consumers: []RecordingConsumer{}}
	recStats.mu.Lock()
	snap.Since = recStats.from
	for id, c := range recStats.by {
		snap.Consumers = append(snap.Consumers, RecordingConsumer{ConsumerID: id,
			Admitted: c.admitted, InFlight: c.inFlight, Recorded: c.recorded, Unrecordable: c.unrecordable,
			Unfinished: c.unfinished, StreamAnswersUnrecorded: c.streamAnswersUnrecorded})
	}
	recStats.mu.Unlock()
	sort.Slice(snap.Consumers, func(i, j int) bool { return snap.Consumers[i].ConsumerID < snap.Consumers[j].ConsumerID })
	return snap
}
