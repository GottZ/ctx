package oai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/fedhop"
	"github.com/GottZ/ctx/internal/keyquota"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/modelalias"
)

// POST /v1/chat/completions (wave W02-07 non-stream, W02-08 stream;
// design/02 §4.5–§4.7, §4.10–§4.12; design/06 §4.1 steps 4–12). The order
// of one request:
//
//	invariants (admit, inference dependencies) → write deadline at entry →
//	body → top-level parse → the request's frame (non-stream: the request
//	deadline on the request context; stream: none, the commit grace and its
//	write deadline instead) → Resolve → kind → policy parse (messages,
//	vision, caps) → effective max_tokens → answer reserve →
//	RequiredSensitivity + scan → chain build (Pool.Chain, gateway wire,
//	federation, export) → GateTenant → limiter → planner → watcher →
//	WalkChain(BuildUpstreamBody, ChatRaw | ChatRawStream + relay) → check
//	before the write (non-stream) → answer rewrite → one llmlog row, one
//	access record.
//
// Memory (FOLGE-P): what the request allocates in proportion to its body —
// the body, a rewritten message array, every attempt's upstream body — is
// booked against the request share of its reservation (cover) before it is
// allocated; past that share the reservation grows, and a budget that cannot
// hold it is the 503 server_overloaded of §4.10.2.
//
// Nothing is written before the planner's First acquire returned (design/03
// §4.9 step 6, masterplan K7) — a stream commits at max(admission, entry +
// grace_eff) or with its first data frame (sse.go). Every refusal names its
// code as the access record's reason; after a stream's commit a refusal is
// the stream's error frame (reply).

// writeMargin is the margin of every write deadline over the request's own
// frame (design/02 §4.12: "Eintritt + MaxWait + request_deadline + 30 s",
// "jetzt + Restfrist + 30 s"): the time an answer that is ready at the end of
// the frame has to reach the socket. A derived mechanism constant, not a
// policy (the policy values are MaxWait and gateway.request_deadline).
const writeMargin = 30 * time.Second

// chatPipeline is the llmlog pipeline of the route's row — a local name for
// the llmlog constant, the shape the promptguard census resolves
// (constPipelineSites, one alias level).
const chatPipeline = llmlog.PipelineGatewayChat

// chatUnits is the engine work of one chat request for the weight plan: one
// choice (n > 1 is RC-F, E4).
const chatUnits = 1

// The texts of the route's own refusals.
const (
	noEligibleMessage    = "No backend is currently eligible to serve this model."
	limiterMissingText   = "The service is temporarily unavailable; retry shortly."
	quotaMessage         = "The tenant's request quota is exhausted."
	modelKindMessage     = "The model does not support chat completions."
	shutdownMessage      = "The server is shutting down; retry."
	bodyTimeoutMessage   = "The request body did not arrive in time; retry."
	internalErrorMessage = "The server could not complete the request."
)

// ChatCompletions is the handler of POST /v1/chat/completions.
func ChatCompletions(d Deps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := time.Now()
		ca, ok := d.admit(w, r)
		if !ok {
			return
		}
		if m := d.inferenceMissing(); m != "" {
			slog.Error("gateway: inference dependency missing (wiring defect)", "missing", m,
				"path", r.URL.Path, "request_id", w.Header().Get("X-Request-ID"))
			refuseInternal(w, r)
			return
		}
		rr, ok := routeRecording(r, ca, llmlog.GatewayOpChat)
		if !ok {
			refuseRecording(AccessRecordFrom(r.Context()), w)
			return
		}
		c := newChatCall(d, w, r, ca, entry)
		c.adoptRecording(rr)
		func() {
			defer c.close()
			c.serve()
		}()
		// A refused request's row while its in-flight reservation still
		// books its body (record.go endInRoute); not on a panic — the stage
		// ends that one.
		rr.endInRoute(w, r)
	})
}

// chatCall is one request's state.
type chatCall struct {
	d      Deps
	w      http.ResponseWriter
	r      *http.Request // carries ctx
	client context.Context
	ctx    context.Context
	cancel context.CancelCauseFunc
	stops  []func() bool
	s      Settings
	ca     *auth.ConsumerAuth
	rec    *AccessRecord
	entry  time.Time
	dl     time.Time
	id     string

	alias    modelalias.Alias
	pin      string      // the pinned model ("" for an alias): Resolution.Pin
	gen      uint64      // the alias registry generation read right before the entry Resolve (B-3)
	target   watchTarget // what the watcher and the check before the write re-check (the consumer the last re-auth read)
	req      *chatRequest
	// view is what the client sees of the engine's reasoning trace: the
	// request's thinking stage on the alias (thinkingRequest.view).
	view     reasoningView
	required backends.Sensitivity
	// image is the first image part of the request (FOLGE-Z), recorded by
	// the parse; image.seen false: the request carries no image.
	image    imagePart
	limit    LimitReservation
	limitEnd bool
	// maxTokens is the effective max_tokens the request sends upstream
	// (serve; a row can lower it further, never raise it): no backend
	// generates more, so a stream's completion estimate stops there
	// (streamTokens). meterHeld is what the meter's admission charged —
	// LimitReservation.Held, the tokens Keep books — the ceiling of a
	// stream's estimate (book); held/spent below are the request's byte
	// ledger (FOLGE-P).
	maxTokens int
	meterHeld int64
	// wired: a byte of the request can have reached a backend in some
	// attempt (wireTrace) — set from inside net/http, on its transport
	// goroutines. Without it the reservation goes back in full (Abort);
	// after it, never (Keep without a usage).
	wired atomic.Bool

	// sse is the relay writer of a stream (nil: non-stream); grace is its
	// effective commit grace (sse.go). relay is the stream's buffer between
	// the upstream reader and the client writer (A03-W10, relay.go), made by
	// the first attempt (startRelay).
	sse   *streamWriter
	grace time.Duration
	relay *streamRelay

	// held is the request share of the reservation (the stage's
	// requestReserveFactor × body, grown by cover), spent what the request
	// has allocated against it (cover).
	held, spent int64

	// recording is the request's recording (record.go): nil for a consumer
	// that does not record.
	recording *requestRecording

	// spec is the walk's upstream spec; arch the call archive's call of
	// the request's backend side (archive_call.go, #680 layer 4).
	spec llm.UpstreamSpec
	arch requestArchive
}

func newChatCall(d Deps, w http.ResponseWriter, r *http.Request, ca *auth.ConsumerAuth, entry time.Time) *chatCall {
	s := d.Settings()
	c := &chatCall{d: d, w: w, s: s, ca: ca, entry: entry, client: r.Context(), rec: AccessRecordFrom(r.Context())}
	if c.rec == nil {
		c.rec = &AccessRecord{} // outside a model group: filled, never read
	}
	c.rec.Op, c.rec.Stream = llmlog.GatewayOpChat, false
	c.rec.Hop = len(fedhop.InboundFrom(r.Context()).Hop)
	// The write deadline at entry (§4.12, B23): the server's WriteTimeout
	// counts from the end of the header read, and an answer written after
	// it — a 429 after the queue wait — would reach the client as a broken
	// connection. Entry + the longest wait + the whole request frame; a
	// stream shortens it once the parse knows the form (frame).
	setWriteDeadline(w, entry.Add(d.MaxWait()+s.RequestDeadline+writeMargin))
	ctx, cancel := context.WithCancelCause(r.Context())
	c.ctx, c.cancel = ctx, cancel
	if d.Lifecycle != nil {
		c.stops = append(c.stops, context.AfterFunc(d.Lifecycle, func() { cancel(errShutdown) }))
		// AfterFunc runs f in its own goroutine even when the lifecycle has
		// already ended: a request that enters during the shutdown would
		// otherwise race that goroutine through plan, acquire and wire
		// (Fremd-Review 2 F2-1). Synchronously, so the run is ended before
		// serve looks at it.
		if d.Lifecycle.Err() != nil {
			cancel(errShutdown)
		}
	}
	c.r = r.WithContext(ctx)
	id, err := uuid.NewV7()
	if err != nil {
		id = uuid.New()
	}
	c.id = id.String()
	return c
}

// close ends the request's contexts and a reservation nobody ended — after
// wire contact (a panic inside ChatRaw once the request was written, or in
// the answer path) by keeping its charge, the usage is unknown; without it
// by Abort — and stops a stream's timer (a panic can leave it armed).
func (c *chatCall) close() {
	if c.relay != nil {
		// The relay's writer takes no further chunk (A03-W10, Fremd-Review 1
		// F2); freeze below waits for a write in its hand, frameLocked refuses
		// every later one, join waits for the writer's end.
		c.relay.fail(context.Canceled)
	}
	if c.sse != nil {
		c.sse.freeze()
	}
	if c.relay != nil {
		c.relay.join()
	}
	if c.limit != nil && !c.limitEnd {
		if c.wired.Load() {
			c.limit.Keep()
		} else {
			c.limit.Abort()
		}
	}
	c.cancel(context.Canceled)
	for _, stop := range c.stops {
		stop()
	}
}

// adoptRecording binds the request's recording (nil: the consumer does not
// record): the request's id becomes the recording's, so the answer's id
// ("chatcmpl-<id>") names the recorded row.
func (c *chatCall) adoptRecording(rr *requestRecording) {
	c.recording = rr
	if rr != nil {
		c.id = rr.req.ID
	}
}

// refuse answers code and names it as the access record's reason.
func (c *chatCall) refuse(code, message string, shouldRetry bool) {
	c.rec.Reason = code
	c.reply(func(w http.ResponseWriter) { WriteCode(w, code, message, shouldRetry) })
}

// refuseRecording answers a request whose recording failed (record.go).
func (c *chatCall) refuseRecording() {
	c.reply(func(w http.ResponseWriter) { refuseRecording(c.rec, w) })
}

func (c *chatCall) internal(msg string, args ...any) {
	slog.Error("gateway: "+msg, append(args, "path", c.r.URL.Path, "request_id", c.w.Header().Get("X-Request-ID"))...)
	c.rec.Reason = CodeInternalError
	c.reply(WriteInternal)
}

// reply writes one refusal: as the response itself while nothing is out,
// as the stream's error frame once a stream has committed (design/02 §4.6
// "Fehler nach Commit": the envelope as a data frame, no [DONE]). The
// refusal helpers stay the one source of every code's envelope; after the
// commit their status and headers are dropped — no second status ever
// reaches the response (Z2). A stream's timer must be frozen before a
// refusal after the walk (answerStream), so the commit cannot land between
// the check and the write.
func (c *chatCall) reply(write func(w http.ResponseWriter)) {
	if c.sse == nil || !c.sse.committed() {
		write(c.w)
		return
	}
	fc := &frameCapture{}
	write(fc)
	if fc.buf.Len() == 0 {
		// The writer wrote nothing (the admission writer on a canceled run):
		// no frame — an empty data event would end the stream before the
		// caller's own verdict (Fremd-Review 2 L-1).
		return
	}
	if err := c.sse.errorFrame(fc.buf.Bytes()); err != nil {
		slog.Warn("gateway: failed to write the stream's error frame", "error", err, "request_id", c.w.Header().Get("X-Request-ID"))
	}
}

func (c *chatCall) serve() {
	// A run that ended before the request did anything (the lifecycle was
	// already done at entry) is answered at once: no parse, no grant read
	// on a canceled context, no meter reservation (H-1).
	if ended, _ := c.verdict(); ended {
		return
	}
	body, ok := c.readBody()
	if !ok {
		return
	}
	depth := jsonDepth(body)
	if !c.cover(depth * jsonDepthStateBytes) { // the JSON check's nesting state, booked before it runs
		refuseOverloaded(c.rec, c.w)
		return
	}
	req, perr := parseTopLevel(body)
	if perr != nil {
		c.refuseParam(perr)
		return
	}
	c.recording.parsed(req.model, req.stream)
	c.frame(req.stream)
	if !c.resolve(req.model, req.modelOverlong) {
		return
	}
	limits := limitsOf(c.alias, c.s)
	limits.image = &c.image
	if perr := req.parsePolicy(limits, c.cover); perr != nil {
		c.refuseParam(perr)
		return
	}
	c.req = req
	c.view = req.thinking.view(c.alias)
	if len(req.ignored) > 0 {
		c.w.Header().Set("X-Ctx-Ignored-Params", strings.Join(req.ignored, ", "))
	}
	maxTokens := effectiveMaxTokens(req.maxTokens, c.alias, c.s)
	if maxTokens <= 0 {
		c.internal("effective max_tokens is not positive (settings defect)", "max_tokens", maxTokens)
		return
	}
	c.maxTokens = maxTokens
	if !c.reserveAnswer() {
		return
	}
	required := c.sensitivity()
	if overScanCap(c.rec, c.w, required, body, c.s) {
		return
	}
	if !c.coverScan(required, body, depth) {
		refuseOverloaded(c.rec, c.w)
		return
	}
	c.required = c.d.Federation.Scan(required, body)
	chain, ok := c.chain()
	if !ok {
		return
	}
	if !c.admitLimiter(maxTokens) {
		return
	}
	c.walk(chain, llm.UpstreamSpec{
		Client: req.pass, Messages: req.messages, Role: c.alias.Role, Stream: req.stream, MaxTokens: maxTokens,
		ReasoningOff: reasoningOff(c.alias), Thinking: req.thinking.stage(), Reserve: c.reserveUpstream,
	})
}

// frame derives the request's time frame once the top-level parse knows its
// form (W02-08 lead decision 2, RC-C Index F3). Non-stream: the request
// deadline on the request context, measured from entry and set before the
// planner (W02-07 lead decision 5: A03-W8 reads Request.ServeBy from it).
// Stream: no deadline at all — a stream lasts as long as its attempt's wire
// timeout (§4.12), and a deadline would make the dispatcher refuse a long
// stream in the queue as "predicted" (briefing (c)) — but the commit grace
// clamped to [MaxWait + 5 s, 50 s] and the write deadline entry + grace +
// 30 s (§4.7, §4.12). The lifecycle binding (newChatCall) holds for both.
func (c *chatCall) frame(stream bool) {
	c.rec.Stream = stream
	if stream {
		maxWait := c.d.MaxWait()
		grace, clamped := effectiveGrace(c.s.StreamCommitGrace, maxWait)
		if clamped {
			warnClampedGrace(c.s.StreamCommitGrace, maxWait, grace)
		}
		c.grace = grace
		setWriteDeadline(c.w, c.entry.Add(grace+writeMargin))
		c.sse = newStreamWriter(c.w, c.s, func(error) { c.cancel(errClientGone) }, c.rateHeaders)
		if c.recording != nil {
			c.sse.keep = c.recording.keepErrorFrame
		}
		return
	}
	c.dl = c.entry.Add(c.s.RequestDeadline)
	ctx, cancelDl := context.WithDeadline(c.ctx, c.dl)
	c.stops = append(c.stops, func() bool { cancelDl(); return true })
	c.ctx = ctx
	c.r = c.r.WithContext(ctx)
}

// runeCount is utf8.RuneCount without its copy (hardening 6, the class
// gate): on go1.27 RuneCount converts the bytes after the first non-ASCII
// one into a string — a copy of the message array outside the reservation,
// the fourth one of a rewritten array. The same count: an invalid byte is
// one rune, as for range over a string.
func runeCount(p []byte) int {
	n := 0
	for i := 0; i < len(p); n++ {
		if p[i] < utf8.RuneSelf {
			i++
			continue
		}
		_, size := utf8.DecodeRune(p[i:])
		i += size
	}
	return n
}

// reasoningOff is the alias's reasoning policy for a request without a
// thinking stage (design/02 §3.2: default off — the reasoning-off object and
// no trace; passthrough: neither). A request's own stage decides for itself
// unless the policy pins reasoning off (reasoningPinnedOff, thinking.go).
func reasoningOff(a modelalias.Alias) bool {
	return !a.Policy.Reasoning.Set || a.Policy.Reasoning.V != modelalias.ReasoningPassthrough
}

// readBody reads the body under the strict cap and the in-flight budget: a
// chunked body past the budget is the budget's 503, never a 400 (§4.2.1).
// The ledger starts here: the stage reserved requestReserveFactor × the
// body, the read spent what readRequestBody allocated.
func (c *chatCall) readBody() ([]byte, bool) {
	body, spent, err := readBodyKeep(c.r.Body, c.r.ContentLength, c.recording != nil)
	c.recording.setBody(body, err == nil)
	var tooLarge *http.MaxBytesError
	switch {
	case err == nil:
		reserved := int64(len(body))
		if cl := c.r.ContentLength; cl > 0 {
			reserved = cl
		}
		c.held, c.spent = requestReserveFactor*reserved, 0
		if !c.cover(spent) { // a small undeclared body's first chunk can pass its share
			refuseOverloaded(c.rec, c.w)
			return nil, false
		}
		return body, true
	case errors.Is(err, ErrBudgetExhausted):
		refuseOverloaded(c.rec, c.w)
	case errors.As(err, &tooLarge):
		refuseTooLarge(c.rec, c.w, tooLarge.Limit)
	case lateBody(c.client, err):
		c.refuse(c.d.lateBodyRefusal())
	case c.client.Err() != nil:
		// The client went away while sending, or its key was revoked.
		c.verdict()
	default:
		c.refuse(CodeInvalidJSON, "The request body could not be read.", false)
	}
	return nil, false
}

// lateBody reports a body read that failed because the time for it was over
// while the request was still served: its client is there, although net/http
// ends the request's context for such a read as for a client that left, and
// verdict would take it for gone. A key revoked before that is verdict's.
//
// In the end of a chunked body (its trailer) net/http names a deadline as it
// names a client that left, with an error of its own. That read counts as late:
// a refusal nobody reads costs less than a client without an answer.
func lateBody(client context.Context, err error) bool {
	var broken net.Error // the connection's own: a reset, say
	switch {
	case errors.Is(context.Cause(client), auth.ErrCredentialRevoked):
		return false
	case errors.Is(err, os.ErrDeadlineExceeded):
		return true
	}
	return client.Err() != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.As(err, &broken)
}

// lateBodyRefusal is what the client of a late body gets: 408 when the server's
// time for reading a request is over (http.Server.ReadTimeout), 503 once the
// daemon stops (cutRead ends the read of a recording's body then). A retry may
// do better.
func (d Deps) lateBodyRefusal() (code, message string, shouldRetry bool) {
	if d.Lifecycle != nil && d.Lifecycle.Err() != nil {
		return CodeInternalError, shutdownMessage, true
	}
	return CodeRequestTimeout, bodyTimeoutMessage, true
}

// readRequestBody reads the body with what it costs on the heap: a declared
// length is read into one buffer of that size (io.ReadAll grows its way
// there and spends about twice the body), an undeclared one in chunks that
// double up to readChunkMax and are joined into one buffer at the end.
func readRequestBody(r io.Reader, declared int64) ([]byte, int64, error) {
	return readBodyKeep(r, declared, false)
}

// readBodyKeep is readRequestBody; keep (a recording consumer's request,
// record.go) returns what an undeclared body's failed read got as well —
// its chunks joined — where readRequestBody returns nothing. A declared
// body's failed read returns its part either way.
func readBodyKeep(r io.Reader, declared int64, keep bool) ([]byte, int64, error) {
	if declared > 0 {
		buf := make([]byte, declared)
		n, err := io.ReadFull(r, buf)
		if err == nil {
			var probe [1]byte
			if k, _ := r.Read(probe[:]); k > 0 { // more than declared: never from net/http
				rest, spent, err := readRequestBody(io.MultiReader(bytes.NewReader(probe[:k]), r), -1)
				return append(buf, rest...), declared + spent + int64(len(buf)+len(rest)), err
			}
			return buf, declared, nil
		}
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return buf[:n], declared, err
	}
	var chunks [][]byte
	var spent int64
	total, size := 0, readChunkMin
	for {
		chunk := make([]byte, size)
		spent += int64(size)
		n := 0
		var err error
		for n < size && err == nil {
			var k int
			k, err = r.Read(chunk[n:])
			n += k
		}
		total += n
		chunks = append(chunks, chunk[:n])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if keep {
				return slices.Concat(chunks...), spent + int64(total), err
			}
			return nil, spent, err
		}
		size = min(2*size, readChunkMax)
	}
	if len(chunks) == 1 {
		return chunks[0], spent, nil
	}
	body := make([]byte, 0, total)
	for _, ch := range chunks {
		body = append(body, ch...)
	}
	return body, spent + int64(total), nil
}

// The chunk sizes of an undeclared body: the first chunk holds a small
// request whole, the largest bounds what is allocated ahead of the bytes the
// budget stage reserves while they are read. What the chunks and their join
// spend beyond a declared read is ChunkedReadReserve, which the
// configuration's budget floor counts.
const (
	readChunkMin = 512
	readChunkMax = 1 << 20
)

// cover books n more bytes against the request share before they are
// allocated (FOLGE-P) and grows the reservation by what the bookings pass
// the share; false when the budget cannot hold them — nothing is reserved
// then, and the caller answers 503 server_overloaded.
func (c *chatCall) cover(n int64) bool {
	if c.spent+n <= c.held {
		c.spent += n
		return true
	}
	res := ReservationFrom(c.ctx)
	if res == nil || !res.Grow(c.spent+n-c.held) {
		return false
	}
	c.spent += n
	c.held = c.spent
	return true
}

// coverScan books the heap of the sensitivity scan of the body before it
// runs (FOLGE-P hardening H-8): federation.ScanRaise decodes every token of
// the body into a string and runs the scanner's patterns over each — up to
// scanBooking, what one scan call holds at once: scanReserveFactor × the
// body + scanReserveBase, and scanDepthStateBytes for each level of the
// body's nesting (depth, jsonDepth; hardening 7: a 20 KB body nested to the
// decoder's limit held up to 891 000 bytes more than the body's share). One
// form is scanned twice in a row — a key of the whole body with a
// scalar value, as a key and in the probe "key: value" (Delta-Review 2 F-1):
// it allocates about two bookings in total, but never more than one at once
// (the first call's garbage is dead before the second begins; pinned by
// TestScanTwiceHoldsOneScanAtOnce, see scanReserveFactor). At credentials the
// scan returns at once (its short circuit, pinned) and nothing is booked. The
// booking stays until the request ends: the scan's garbage is heap until the
// collector runs, and a reservation has no partial release. Past the end it
// is garbage the booking no longer covers while the next request books the
// freed budget: the heap stays within the bookings under a set GOMEMLIMIT
// (the image's 200MiB), not without one (Delta-Review 3 R3-1, the numbers at
// scanReserveFactor).
func (c *chatCall) coverScan(required backends.Sensitivity, body []byte, depth int64) bool {
	if required.Rank() >= backends.SensCredentials.Rank() {
		return true
	}
	return c.cover(scanBooking(body, depth))
}

// scanBooking is what coverScan books for the scan of body nested depth deep.
func scanBooking(body []byte, depth int64) int64 {
	return scanReserveFactor*int64(len(body)) + scanReserveBase + depth*scanDepthStateBytes
}

// reserveUpstream is UpstreamSpec.Reserve: an attempt's upstream body is
// booked before it is built — every attempt's, the earlier ones stay on the
// heap until the collector runs. A refusal ends the walk as an admission
// outcome (no health report for the row) and is answered 503 (outcome).
func (c *chatCall) reserveUpstream(n int) error {
	if !c.cover(int64(n)) {
		return ErrBudgetExhausted
	}
	return nil
}

// refuseParam answers a parse refusal with its param (the envelope's
// "param" names the field, §4.10.1), bound to the vocabulary like WriteCode.
// errParseOverloaded is the in-flight budget's 503.
func (c *chatCall) refuseParam(perr *paramError) {
	if perr == errParseOverloaded {
		refuseOverloaded(c.rec, c.w)
		return
	}
	i := slices.IndexFunc(codes, func(s CodeSpec) bool { return s.Code == perr.code })
	if i < 0 {
		c.internal("parse error code outside the vocabulary", "code", perr.code)
		return
	}
	c.rec.Reason = perr.code
	spec := codes[i]
	Write(c.w, Error{Status: spec.Status, Type: spec.Type, Code: spec.Code, Param: perr.param, Message: perr.message})
}

// resolve is §4.4 steps 1–6: the alias in the consumer's scope — or a real
// model name pinned through the alias that carries it (ResolveModel) —,
// released by all_models or a grant (the one 404 for every reason), then the
// kind. An overlong name (the parse did not decode it) is looked up nowhere: it
// takes the grant probe of a name that is no alias and gets the 404
// (hardening 6, P-4 — looked up as "", it matched a registry row named "",
// which only migration 162's CHECK keeps out).
func (c *chatCall) resolve(name string, overlong bool) bool {
	// The generation the watcher starts from is the one this Resolve saw at
	// most: read BEFORE it, a change between the Resolve and the watcher
	// start (limiter, plan, the queue) moves the generation past it and the
	// first tick resolves again (Copilot review on PR #144). Read after, the
	// watcher would start from a generation that already holds the change
	// and skip every Resolve until the check before the write.
	c.gen = c.d.Aliases.Generation()
	// The grant read under the door's deadline (Fremd-Review 2 H-1): a stream
	// carries no request deadline, and a locked grants table would hold it
	// until the client gives up; past the deadline it is a failed grant read.
	rctx, cancel := context.WithTimeout(c.ctx, grantReadDeadline)
	// An overlong name's probe (P-4) is the same grant read, under the same
	// deadline.
	var res Resolution
	var found bool
	var err error
	if overlong {
		err = c.d.probeNoAlias(rctx, c.ca)
	} else {
		res, found, err = c.d.ResolveModel(rctx, c.ca, name)
	}
	cancel()
	a := res.Alias
	switch {
	case err != nil:
		// A grant read the shutdown or the watcher ended is their answer
		// (503 with x-should-retry true, resp. 404), not a read fault.
		if ended, _ := c.verdict(); ended {
			return false
		}
		grantReadFailed(c.w, c.r, err)
		return false
	case !found:
		c.rec.NoteRejection(keyquota.RejectModel, keyquota.DetailNotFound)
		refuseModelNotFound(c.w, c.r)
		return false
	case a.Kind != modelalias.KindChat:
		c.rec.NoteRejection(keyquota.RejectModel, keyquota.DetailNotSupported)
		c.refuse(CodeModelNotSupported, modelKindMessage, false)
		return false
	}
	c.alias, c.pin = a, res.Pin
	c.rec.Alias = res.Name()
	return true
}

// name is the name the client sent and every answer, row and record names:
// the alias, or the pinned model.
func (c *chatCall) name() string { return Resolution{Alias: c.alias, Pin: c.pin}.Name() }

// reserveAnswer takes the answer's share of the in-flight budget (§4.2.1):
// the upstream body and the rewritten one exist at the same time — for a
// stream one frame and its rewrite (briefing (d): 2 × max_stream_frame_bytes),
// at the same place as non-stream (after the parse, before the queue; the
// open user decision N-3 would move both).
func (c *chatCall) reserveAnswer() bool {
	res := ReservationFrom(c.ctx)
	if res == nil {
		c.internal("inference handler outside the in-flight budget stage (wiring defect)")
		return false
	}
	share := c.s.MaxResponseBytes
	if c.sse != nil {
		share = c.s.MaxStreamFrameBytes
	}
	// The normal reasoning view writes a trace under two names: its rewrite
	// can reach twice the upstream (viewBufferLen).
	shares := int64(2)
	if c.view == reasoningNormal {
		shares = 3
	}
	if !res.Grow(shares * share) {
		refuseOverloaded(c.rec, c.w)
		return false
	}
	return true
}

// sensitivity is RequiredSensitivity over the request's terms (K30).
func (c *chatCall) sensitivity() backends.Sensitivity {
	t := SensitivityTerms{Floor: c.d.Federation.Floor(c.ctx), Alias: c.alias, Overlay: c.d.TenantSensitivity(c.ctx)}
	if g, ok := c.d.Aliases.Snapshot().Shadowed(c.alias.Name); ok {
		t.Shadowed = &g
	}
	return RequiredSensitivity(t)
}

// chain builds and gates the chain (§4.4.3 steps 1–5).
func (c *chatCall) chain() ([]backends.Backend, bool) {
	chain, err := BuildChain(ChainSpec{
		Alias: c.alias, TenantScope: c.ca.TenantScope, Required: c.required, ExportableRoles: c.s.ExportableRoles,
		Chain: c.d.chainOf(Resolution{Alias: c.alias, Pin: c.pin}),
		Federation: func(chain []backends.Backend, required backends.Sensitivity) ([]backends.Backend, error) {
			return c.d.Federation.Filter(c.ctx, chain, required)
		},
	})
	var ne *backends.ErrNoEligibleBackend
	switch {
	case errors.As(err, &ne):
		slog.Warn("gateway: no eligible backend", "alias", c.alias.Name, "role", ne.Role, "required", string(ne.Required),
			"excluded", fmt.Sprintf("%+v", ne.Excluded), "request_id", c.w.Header().Get("X-Request-ID"))
		c.rec.NoteRejection(keyquota.RejectCapacity, keyquota.DetailEgressDenied)
		c.refuse(CodeNoEligibleBackend, noEligibleMessage, false)
		return nil, false
	case err != nil:
		c.internal("chain build failed", "error", err)
		return nil, false
	}
	gated, err := c.d.gateChain(c.ctx, c.ca, llmlog.GatewayOpChat, chain)
	var qe *backends.ErrQuotaExceeded
	switch {
	case errors.As(err, &qe):
		writeRetryAfter(c.w.Header(), tenantQuotaRetryAfter(qe, time.Now()))
		c.rec.NoteRejection(keyquota.RejectQuota, tenantQuotaDetail(qe))
		c.refuse(CodeInsufficientQuota, quotaMessage, false)
		return nil, false
	case err != nil:
		c.internal("tenant quota gate refused the request (wiring defect)", "error", err)
		return nil, false
	case len(gated) == 0:
		c.rec.NoteRejection(keyquota.RejectCapacity, keyquota.DetailEgressDenied)
		c.refuse(CodeNoEligibleBackend, noEligibleMessage, false)
		return nil, false
	}
	// The image filter judges the rows the request may reach — after the
	// tenant quota and egress gate (PR #178 review): an image-capable row
	// the gate drops is no image-capable row of this request's chain.
	if gated = c.visionChain(gated); gated == nil {
		return nil, false
	}
	if gated = c.thinkingChain(gated); gated == nil {
		return nil, false
	}
	return gated, true
}

// visionChain narrows the gated chain of an image request on an alias whose
// vision comes from the backends (FOLGE-Z, modelalias.VisionBackend) to the
// rows that reported vision=true, in chain order — the alias-level answer is
// "some row of the chain at the alias's floor can", the request's own chain
// (the consumer's sensitivity, the export rule, cooldown order) decides
// which rows may get the image (Fremd-Review 1 R1-1/R1-3). No such row: the
// door's refusal (400 unsupported_value at the image part) — written here,
// nil returned. A request without images, and an alias whose policy.vision
// decides, keep the chain as built.
func (c *chatCall) visionChain(chain []backends.Backend) []backends.Backend {
	if !c.image.seen {
		return chain
	}
	if _, src := modelalias.DoorVision(c.alias); src != modelalias.VisionBackend {
		return chain
	}
	capable := c.d.RowVision
	if capable == nil {
		capable = c.d.Pool.RowImageCapable
	}
	out := make([]backends.Backend, 0, len(chain))
	for i := range chain {
		if capable(&chain[i]) {
			out = append(out, chain[i])
		}
	}
	if len(out) == 0 {
		slog.Info("gateway: image request without an image-capable row in its chain", "alias", c.alias.Name,
			"rows", len(chain), "request_id", c.w.Header().Get("X-Request-ID"))
		c.refuseParam(unsupportedValue(c.image.param(), limitsOf(c.alias, c.s).visionRefusal))
		return nil
	}
	return out
}

// thinkingChain narrows the gated chain of a request to think to the rows
// whose thinking levels serve its stage (backends.ThinkingSpec.Select,
// model_map of the alias's role), in chain order: a row that cannot think
// would answer without thinking, one whose levels lack the stage and every
// stage below it would have to think more than was asked — a failover must
// land on neither. No such row in the gated chain: written here, nil
// returned, nothing booked yet — 400 unsupported_value at the param when no
// row of the alias serves the stage at all (aliasServes: a request this alias
// never serves), else 503 no_eligible_backend like any request whose rows are
// out of reach right now (a disable profile, trust against Ctx-Sensitivity,
// cooldown, the tenant gate), which a client may retry. A request without
// one, or for off, keeps the chain as built.
func (c *chatCall) thinkingChain(chain []backends.Backend) []backends.Backend {
	t := &c.req.thinking
	if !t.thinks() {
		return chain
	}
	stage := t.stage()
	serves := func(b *backends.Backend) bool {
		_, ok := b.ModelFor(c.alias.Role).Thinking.Select(stage)
		return ok
	}
	out := make([]backends.Backend, 0, len(chain))
	for i := range chain {
		if serves(&chain[i]) {
			out = append(out, chain[i])
		}
	}
	if len(out) > 0 {
		return out
	}
	if c.aliasServes(serves) {
		slog.Info("gateway: request to think whose thinking rows are out of reach", "alias", c.alias.Name,
			"stage", stage, "rows", len(chain), "request_id", c.w.Header().Get("X-Request-ID"))
		c.rec.NoteRejection(keyquota.RejectCapacity, keyquota.DetailEgressDenied)
		c.refuse(CodeNoEligibleBackend, noEligibleMessage, false)
		return nil
	}
	slog.Info("gateway: request to think without a row that serves its stage", "alias", c.alias.Name,
		"stage", stage, "rows", len(chain), "request_id", c.w.Header().Get("X-Request-ID"))
	param, msg := t.from, "this model does not support reasoning"
	if t.effort != "" && c.aliasServes(func(b *backends.Backend) bool { return b.ModelFor(c.alias.Role).Thinking.CanThink() }) {
		param, msg = t.effortFrom, fmt.Sprintf("this model does not support reasoning effort %q", t.effort)
	}
	c.refuseParam(unsupportedValue(param, msg))
	return nil
}

// aliasServes reports whether a row of the alias satisfies ok, whatever the
// request may reach of it right now: a row of the alias's role — for a pin,
// a row that sends the pinned model for it, as the pinned chain sees the row
// (backends.PinnedRow) —, switched on (enabled), visible to the consumer's
// tenant, on a wire the gateway serves for the alias's kind and — for a
// tenant alias — not an operator row of a role the server admin did not
// export (BuildChain's lasting rules). Its sensitivity, a disable profile,
// cooldown and quota are left out: they change between requests.
func (c *chatCall) aliasServes(ok func(*backends.Backend) bool) bool {
	role := c.alias.Role
	exportRule := tenantAlias(c.alias) && !slices.Contains(c.s.ExportableRoles, role)
	snap := c.d.Pool.Snapshot()
	for i := range snap {
		b := &snap[i]
		if c.pin != "" {
			row, member := b.PinnedRow(role, c.pin)
			if !member {
				continue
			}
			b = &row
		}
		switch {
		case !b.Enabled, c.pin == "" && !b.HasRole(role), !backends.VisibleTo(b.Scope, c.ca.TenantScope),
			!gatewayWire(c.alias.Kind, b.Protocol),
			exportRule && (b.Scope == "" || b.Scope == backends.GlobalScope):
			continue
		}
		if ok(b) {
			return true
		}
	}
	return false
}

// untilNextHour is the Retry-After of a tenant quota refusal whose relief is
// unknown (design/02 §4.10.2: "bis zur nächsten vollen Stunde";
// tenantQuotaRetryAfter, W06-14); at least one second.
func untilNextHour(now time.Time) time.Duration {
	return max(now.Truncate(time.Hour).Add(time.Hour).Sub(now), time.Second)
}

// admitLimiter is design/06 §4.1 steps 7–9. No limiter ⇒ 503
// service_unavailable with the largest Retry-After step (L11, lead decision
// O5 (b)): never served without it.
func (c *chatCall) admitLimiter(maxTokens int) bool {
	if c.d.Limiter == nil {
		if steps := c.d.RetryAfterSteps(); len(steps) > 0 {
			writeRetryAfter(c.w.Header(), steps[len(steps)-1])
		}
		c.refuse(CodeServiceUnavailable, limiterMissingText, true)
		return false
	}
	res, refusal := c.d.Limiter.Admit(c.ctx, c.ca, c.alias, Estimate{
		Op: llmlog.GatewayOpChat, MaxTokens: maxTokens, ClientMaxTokens: c.req.maxTokens > 0,
		PromptBytes: len(c.req.messages), PromptRunes: runeCount(c.req.messages), ServiceTier: c.req.serviceTier,
	})
	if refusal != nil {
		// The meter's Retry-After is exact (design/06 §4.4): both headers,
		// no jitter — the jitter is the L2 contract (A03-W8).
		writeRetryAfter(c.w.Header(), refusal.RetryAfter)
		writeRetryAfterMs(c.w.Header(), refusal.RetryAfter)
		c.refuse(refusal.Code, refusal.Message, refusal.ShouldRetry)
		return false
	}
	if res == nil {
		c.internal("limiter admitted without a reservation (wiring defect)")
		return false
	}
	c.limit = res
	// What the admission charged, from the admission itself (W02-09: one
	// source; a rebuild here missed a reserve reloaded since the request's
	// settings snapshot and a limiter without the capacity header).
	c.meterHeld = res.Held()
	// The row the shutdown's forced settle writes should the request still
	// be open after the HTTP drain (W06-13 (e)).
	registerForcedRow(res, c.d.Record, func() llmlog.GatewayRow {
		return llmlog.GatewayRow{Pipeline: chatPipeline, ConsumerID: c.ca.ConsumerID, Recorded: c.recording != nil, RecordingID: c.recording.id(),
			Gateway: withFederation(c.r.Context(), llmlog.Gateway{Alias: c.name(), Hop: c.rec.Hop, ClientReqID: clientRequestID(c.r), ModelKeyID: c.ca.ModelKeyID, Stream: c.sse != nil})}
	}, string(c.required), &c.arch)
	return true
}

// rateHeaders are the meter's x-ratelimit-* headers of the request's
// admission (nil before it, and without a limiter): the one source of both
// forms — written on a non-streamed answer before its first byte (success),
// with a stream's status at its commit (streamWriter.commitLocked), which
// comes after the admission. A stream's commit runs on the handler's or the
// grace timer's goroutine; c.limit is set before the attempt arms the timer
// (time.AfterFunc orders the write before the timer's read) and never again.
func (c *chatCall) rateHeaders() http.Header {
	if c.limit == nil {
		return nil
	}
	return c.limit.Headers()
}

func (c *chatCall) endLimit(fn func(LimitReservation)) {
	if c.limit != nil && !c.limitEnd {
		c.limitEnd = true
		fn(c.limit)
	}
}

// walkState is what the attempts of one walk leave behind.
type walkState struct {
	// served is the row the walk ended on (llm.WalkChain), for the answer's
	// HeaderModel; set before the outcome.
	served   *backends.Backend
	n        int
	wired    int // attempts that called the wire (ChatRaw, ChatRawStream)
	admitted time.Time
	result   *llm.RawChatResult
	failed   []failedAttempt
	last     failedAttempt
	lease    *dispatch.Lease

	// The request's token counts for Settle, the row and the access record,
	// and their source (llmlog.UsageBackend, llmlog.UsageEstimated or "").
	tokens    dispatch.Usage
	usageKind string

	// stream (W02-08): the last attempt's relay — its result, the frames it
	// handed to the client, the runes it generated, its usage chunk and
	// llama.cpp's timings.prompt_n.
	stream    *llm.RawStreamResult
	relayed   int
	runes     int
	usage     *[2]int
	promptN   int
	streamErr error // the relay's own failure (a chunk that is no JSON), the attempt's error
}

// walk runs the planner and the chain walk, then answers.
func (c *chatCall) walk(chain []backends.Backend, spec llm.UpstreamSpec) {
	// A run ended while the request was parsed and its chain built never
	// reaches the planner, an acquire or the wire; the reservation the
	// limiter just took ends with Abort (no wire call, design/06 §4.2).
	if ended, _ := c.verdict(); ended {
		c.endLimit(func(l LimitReservation) { l.Abort() })
		return
	}
	if c.d.Planner == nil {
		c.endLimit(func(l LimitReservation) { l.Abort() })
		c.refuse(CodeNoEligibleBackend, noEligibleMessage, false)
		return
	}
	plan, err := c.d.Planner.Plan(c.ctx, c.ca, AdmissionInput{Chain: chain, ServiceTier: c.req.serviceTier, Units: chatUnits, Stream: c.req.stream})
	if err != nil {
		// A run the route itself ended (shutdown, watcher) is answered
		// first: the writer stays silent on a canceled request context,
		// which would leave an empty 200 (Fremd-Review 1 F-1).
		if ended, code := c.verdict(); ended {
			c.endLimit(func(l LimitReservation) { l.Reject(code, 0) })
			return
		}
		c.admissionRefused(err, 0, false)
		return
	}
	// A run ended while the planner built the plan never reaches an acquire
	// (Fremd-Review 4 R4-1: a shutdown here used to book an attempt on the
	// ended run — no wire contact, but a row and Settle).
	if ended, _ := c.verdict(); ended {
		c.endLimit(func(l LimitReservation) { l.Abort() })
		return
	}
	c.rec.Class = planClass(plan) // the class of an L2 refusal (W06-12); a lease names it again
	c.target = newWatchTarget(c.ca, c.req.model, c.alias.ID, c.gen).pinned(c.pin)
	// A recording consumer's request is held before its first attempt and
	// before any queue wait (record.go); one that cannot be is not served.
	if !c.recording.open(c.ctx) {
		c.endLimit(func(l LimitReservation) { l.Abort() })
		// A run that ended while it waited (a revoked key, the shutdown, a
		// client that left) gets that answer.
		if ended, _ := c.verdict(); !ended {
			c.refuseRecording()
		}
		return
	}
	if c.recording != nil && !c.d.servesAfterHold(c.ctx, c.cancel, c.target, c.verdict, c.rec, c.w, c.r) {
		c.endLimit(func(l LimitReservation) { l.Abort() })
		return
	}
	stop := c.d.watch(c.ctx, c.cancel, c.target)
	defer stop()

	var st walkState
	c.spec = spec
	// The window check before the call (#721, promptfloor.go): a row whose
	// declared counter proves the prompt over its window is passed over as
	// if it had refused it.
	floors := &promptFloors{messages: c.req.messages}
	rules := llm.WalkRules{WindowRule: true, AllowedClasses: c.d.Planner.AllowedClasses(), Timeout: c.attemptTimeout, OverWindow: floors.over}
	// The turns of one conversation home on one of equal rows (prefix cache,
	// balance.md §2.4); the key is the walk's only, never sent upstream.
	walkCtx := c.ctx
	if key := conversationAffinity(c.ca.ConsumerID, c.req.messages); key != "" {
		walkCtx = backends.WithAffinity(walkCtx, key)
	}
	served, attempts, werr := llm.WalkChain(walkCtx, plan.Chain, c.alias.Role, plan.Acquirer, llm.PoolReporter(c.d.Pool), rules,
		func(runCtx context.Context, b *backends.Backend, lease *dispatch.Lease, timeout time.Duration) (dispatch.Usage, bool, error) {
			if !c.recording.ready() {
				return dispatch.Usage{}, false, &llm.AdmissionError{Err: errRecordingUnavailable, Backend: b.Name, Host: b.Host}
			}
			if c.sse != nil {
				return c.streamAttempt(&st, spec, plan.Lane, runCtx, b, lease, timeout)
			}
			return c.attempt(&st, spec, runCtx, b, lease, timeout)
		})
	if c.relay != nil {
		// The lease ended with the upstream (A03-W10, I-03-7); the client
		// writer drains what the upstream left, under the watcher. The
		// meter's reservation — and the consumer's concurrency slot with it
		// (W06-11: one slot end per exit, endLimit) — ends after the drain,
		// in answerStream's book (A03-W10 hardening 1, Fremd-Review 2 F3b):
		// a draining stream holds no engine capacity, but it binds the
		// buffer in the in-flight budget, a socket and the writer — a slot
		// that ended with the lease let one consumer fill the instance's
		// budget with draining streams. The usage booked there is the
		// upstream's (the chunks were counted before the buffer).
		c.relay.wait()
	}
	stop()
	if c.sse != nil {
		c.answerStream(plan, served, attempts, werr, &st)
		return
	}
	c.answer(plan, served, attempts, werr, &st)
}

// attemptTimeout is one attempt's wire deadline (§4.12): the alias's
// timeout_s, else the row's role timeout over gateway.request_timeout,
// capped by the tenant ceiling for a tenant alias and, non-stream, by what
// is left of the request deadline (every attempt lives inside it). A stream
// has no request deadline: its attempt timeout is its whole duration.
func (c *chatCall) attemptTimeout(b *backends.Backend) time.Duration {
	t := b.TimeoutFor(c.alias.Role, c.s.RequestTimeout)
	if c.alias.Policy.TimeoutS.Set {
		t = time.Duration(c.alias.Policy.TimeoutS.V) * time.Second
	}
	if tenantAlias(c.alias) && c.s.TenantAliasCeiling.Timeout > 0 {
		t = min(t, c.s.TenantAliasCeiling.Timeout)
	}
	if !c.dl.IsZero() {
		t = min(t, time.Until(c.dl))
	}
	// ≥ 1 ms: a non-positive value would make the walker fall back to the
	// house chat timeout; an expired deadline ends the acquire anyway.
	return max(t, time.Millisecond)
}

// attempt is one wire attempt under its lease: the body for this row, the
// server-side request id of the attempt, the one non-stream wire site.
func (c *chatCall) attempt(st *walkState, spec llm.UpstreamSpec, runCtx context.Context, b *backends.Backend,
	lease *dispatch.Lease, timeout time.Duration) (dispatch.Usage, bool, error) {
	st.n++
	st.lease = lease
	if st.admitted.IsZero() {
		st.admitted = time.Now()
	}
	// Admitted: the write deadline follows the rest of the request frame
	// (§4.12 "bei jeder Admission jetzt + Restfrist + 30 s").
	setWriteDeadline(c.w, time.Now().Add(time.Until(c.dl)+writeMargin))
	body, err := llm.BuildUpstreamBody(spec, b)
	if errors.Is(err, ErrBudgetExhausted) {
		err = &llm.AdmissionError{Err: err, Backend: b.Name, Host: b.Host}
	}
	if err != nil {
		st.last = failedAttempt{b: b, err: err}
		st.failed = append(st.failed, st.last)
		return dispatch.Usage{}, false, err
	}
	// <oaiReqID>-a<n>: hex and "-", ≤ 64 — the grammar fedhop and the
	// house middleware check (FR2-4); sent to ctx rows only (K28, tier F).
	runCtx = fedhop.WithRequestID(runCtx, attemptRequestID(c.id, st.n))
	// A run that ended while the lease was acquired does not dial: the
	// attempt fails with the run's cause (a cancellation, no health report)
	// and, without any wire call, the request books no row and aborts its
	// reservation (answer; Fremd-Review 4 R4-1, the window inside the walk).
	c.syncLifecycle()
	if runCtx.Err() != nil {
		err := fmt.Errorf("oai: the run ended before the wire call: %w", context.Cause(runCtx))
		st.last = failedAttempt{b: b, err: err}
		st.failed = append(st.failed, st.last)
		return dispatch.Usage{}, false, err
	}
	// st.wired counts the wire calls for the census (Σ acquire = Σ wire);
	// c.wired is the meter's wire contact (wireContext).
	st.wired++
	xctx := archiveCall(runCtx, &c.arch, c, b, b.ModelFor(spec.Role).Model, st.n-1, 0, 0)
	actx, done := c.wireContext(xctx, timeout)
	res, err := llm.ChatRaw(actx, *b, body, timeout, c.s.MaxResponseBytes)
	done(err)
	if err != nil {
		st.last = failedAttempt{b: b, err: err}
		st.failed = append(st.failed, st.last)
		return dispatch.Usage{}, false, err
	}
	st.result = res
	return dispatch.Usage{PromptTokens: res.PromptTokens, CompletionTokens: res.CompletionTokens}, false, nil
}

// attemptRequestID is the server-side id of attempt n of request id
// (design/02 §4.5.3: "<oaiReqID>-a<n>", fresh per attempt): the UUIDv7 is
// hex and "-", "a" and the digits are hex too, so the id stays inside the
// grammar fedhop.validRequestID (internal/fedhop/grammar.go) and the house
// RequestID middleware (internal/handler/middleware.go isValidRequestID)
// share: [0-9A-Fa-f-]{1,64} (F-W3 review FR2-4). 36 + 2 + digits ≤ 64.
func attemptRequestID(id string, n int) string { return fmt.Sprintf("%s-a%d", id, n) }

// wireContext is the context of one wire call of an attempt — ChatRaw or
// ChatRawStream, the one mechanism of both forms (W06-10 hardening 3, H3-1;
// W02-08 rebase round): runCtx with the attempt's trace (wireTrace), which
// marks c.wired, the meter's wire contact, from inside net/http, and with
// the attempt's deadline — the wire call sets the same one inside; it is
// held here too, so the call's end is read off the context, not off its
// error. The trace rides on the request context, and req.Clone carries it
// into httpx.DoRetryOnce's retry: every try of the attempt reports. done,
// called with the wire call's error right after it returned, applies the
// context rule: an attempt that ended by its context with a connection in
// hand may still write — HTTP/2 returns on the context without waiting for
// the stream's writer — and counts as wire contact, the conservative side.
func (c *chatCall) wireContext(runCtx context.Context, timeout time.Duration) (ctx context.Context, done func(err error)) {
	var conn atomic.Bool
	actx, cancel := context.WithTimeout(httptrace.WithClientTrace(runCtx, c.wireTrace(&conn)), timeout)
	return actx, func(err error) {
		ended := actx.Err() != nil
		cancel()
		if err != nil && conn.Load() && ended {
			c.wired.Store(true)
		}
	}
}

// wireTrace marks wire contact where a byte of the request can leave for a
// backend, in any try, instead of reading it off the error of the last try
// (Fremd-Review 4 F4-1, F4-2, F4-7): the hooks are wireContactTrace's,
// shared with the embeddings route. conn records a connection in hand.
func (c *chatCall) wireTrace(conn *atomic.Bool) *httptrace.ClientTrace {
	return wireContactTrace(&c.wired, conn)
}

// admissionRefused answers an admission failure through the planner's
// writer — only these (A03-W8 handover: plan errors, acquire errors, the
// class assert); waited is the time the request queued.
func (c *chatCall) admissionRefused(err error, waited time.Duration, wired bool) {
	var reason string
	c.reply(func(w http.ResponseWriter) { reason = c.d.Planner.WriteAdmissionError(c.ctx, w, err) })
	if reason == "" {
		// The writer wrote nothing: it saw the run context canceled. The
		// route answers its own cause (shutdown 503, watcher 404) — the
		// cause can land after the route's own verdict() and before the
		// writer's context check (Fremd-Review 2 F2-1). Only a gone client
		// stays unanswered; anything else is a defect and gets the 503.
		if ended, code := c.verdict(); ended {
			reason = code
		} else {
			c.internal("the admission writer wrote nothing on a live request", "error", err)
			reason = CodeInternalError
		}
	}
	c.rec.Reason = reason
	// After a wire call (a failover acquire refused behind a row that
	// answered) the reservation keeps its charge: the first row did the
	// work (W06-10 hardening 2, H2-3; the ledger reason is W06-12's).
	c.endLimit(func(l LimitReservation) {
		if wired {
			l.Keep()
			return
		}
		l.Reject(reason, waited)
	})
}

// isAdmissionFailure is the writer's domain (A03-W8 §Übergaben): an acquire
// error of the walk and the walk's class assert.
func isAdmissionFailure(err error) bool {
	return llm.IsAdmissionError(err) || errors.Is(err, llm.ErrWalkClass)
}

// answer writes the outcome of the walk and its one llmlog row.
func (c *chatCall) answer(plan Plan, served *backends.Backend, attempts []llm.ChainAttempt, err error, st *walkState) {
	if st.result != nil {
		st.tokens = dispatch.Usage{PromptTokens: st.result.PromptTokens, CompletionTokens: st.result.CompletionTokens}
		if usageTotal(st.tokens.PromptTokens, st.tokens.CompletionTokens) > 0 {
			st.usageKind = llmlog.UsageBackend
		}
	}
	c.leaseStats(st)
	st.served = served
	out := c.outcome(plan, attempts, err, st)
	c.book(plan, served, attempts, err, st, out)
}

// leaseStats puts the queue wait and the class of the last lease on the
// access record.
func (c *chatCall) leaseStats(st *walkState) {
	if st.lease != nil {
		c.rec.QueueWaitMs = st.lease.WaitDur().Milliseconds()
		c.rec.Class = st.lease.Class().String()
	}
}

// book ends the reservation with the request's usage and writes its row —
// only for a request that reached the wire, or whose walk failed on its
// own: a run that ended before any wire call (aborted, no wire) is no LLM
// call, and close() aborts its reservation. After wire contact without a
// usage (an upstream error, an answer without usage, the client gone during
// the call) the reservation keeps its charge: never a full refund after the
// wire (W06-10 hardening H-7). Wire calls of which no byte reached a backend
// (wireTrace) give it back: Abort (H2-4, H3-1). The counters are tested one
// by one — their int sum can overflow (H2-5). A stream's estimate (no usage
// chunk, streamTokens) books at most what the reservation holds: below it
// Settle, at or above it Keep (Delta-Review 4 F4-1) — the estimate of a
// stream cut short never charges more than a request whose usage is unknown,
// however large its prompt (a reservation above the bucket is charged at the
// bucket's capacity). A non-streamed answer never carries an estimate.
func (c *chatCall) book(plan Plan, served *backends.Backend, attempts []llm.ChainAttempt, err error, st *walkState, out chatOutcome) {
	if len(attempts) > 0 && (st.wired > 0 || out.finish != llmlog.FinishAborted) {
		// The provider-reported cost (an openrouter row) moves the
		// consumer's monthly cost budget (W06-14); it books on the end below.
		switch {
		case st.result != nil:
			addCost(c.limit, st.result.CostUSD)
		case st.stream != nil:
			addCost(c.limit, st.stream.CostUSD)
		}
		c.endMeter(st)
		if forcedEnded(c.limit) {
			return // the shutdown's forced settle wrote the request's row (W06-13)
		}
		c.record(plan, served, attempts, err, st, out)
	}
}

// endMeter ends the meter's reservation by book's rule (the one place of
// it): Abort when no byte reached a backend, Keep after wire contact without
// usage or with an estimate at or above the charge, else Settle. A
// reservation already ended stays ended (endLimit).
func (c *chatCall) endMeter(st *walkState) {
	wired := c.wired.Load()
	c.endLimit(func(l LimitReservation) {
		switch {
		case st.wired > 0 && !wired:
			l.Abort()
		case wired && st.tokens.PromptTokens <= 0 && st.tokens.CompletionTokens <= 0:
			l.Keep()
		case st.usageKind == llmlog.UsageEstimated && int64(usageTotal(st.tokens.PromptTokens, st.tokens.CompletionTokens)) >= c.meterHeld:
			l.Keep()
		default:
			l.Settle(st.tokens)
		}
	})
}

// chatOutcome is what the client got, for the row.
type chatOutcome struct {
	finish   string
	redacted *llmlog.RedactedErr
	// response is the client body as written — the rewrite's buffer, never
	// touched after the write (FOLGE-S S4: no copy of the answer for the
	// row; the row takes its bodyLogTextMax prefix).
	response []byte
}

// outcome answers the walk: the watcher's verdict and a gone client first,
// then success (after the check before the write), the admission writer's
// domain, and the route's own attempt mapping.
func (c *chatCall) outcome(plan Plan, attempts []llm.ChainAttempt, err error, st *walkState) chatOutcome {
	if ended, code := c.verdict(); ended {
		return chatOutcome{finish: llmlog.FinishAborted, redacted: &llmlog.RedactedErr{Class: backends.ClassCanceled.String(), Code: code}}
	}
	if err == nil {
		return c.success(plan, st)
	}
	return c.outcomeError(plan, attempts, err, st)
}

// outcomeError answers a failed walk: the admission writer's domain, an
// empty walk, and the route's own attempt mapping — as a status, or as the
// error frame of a committed stream (reply).
func (c *chatCall) outcomeError(plan Plan, attempts []llm.ChainAttempt, err error, st *walkState) chatOutcome {
	if errors.Is(err, errRecordingUnavailable) {
		// An attempt found the request's recording not open (ready): it went
		// to no backend (record.go).
		c.refuseRecording()
		return chatOutcome{finish: llmlog.FinishAborted, redacted: &llmlog.RedactedErr{Class: "admission", Code: CodeRecordingUnavailable}}
	}
	if errors.Is(err, ErrBudgetExhausted) {
		// The budget refused an attempt's upstream body (reserveUpstream):
		// the stage's 503. Without a wire call no row, and the meter's
		// reservation goes back in full (close: Abort); on a failover attempt
		// after a wire call the earlier attempt's row stands and the
		// reservation settles or keeps its charge (answer) — never a full
		// refund after the wire (W06-10). A committed stream gets it as its
		// error frame, never a second status (reply, Z2).
		c.reply(func(w http.ResponseWriter) { refuseOverloaded(c.rec, w) })
		finish := llmlog.FinishError
		if st.wired == 0 {
			finish = llmlog.FinishAborted
		}
		return chatOutcome{finish: finish, redacted: &llmlog.RedactedErr{Class: "admission", Code: CodeServerOverloaded}}
	}
	if isAdmissionFailure(err) {
		waited := time.Duration(0)
		if st.lease == nil {
			waited = time.Since(c.entry)
		}
		c.admissionRefused(err, waited, c.wired.Load())
		return chatOutcome{finish: llmlog.FinishError, redacted: &llmlog.RedactedErr{Class: "admission", Code: c.rec.Reason}}
	}
	if errors.Is(err, llm.ErrPromptOverWindow) {
		// The window check before the call ended the walk (#721): the
		// prompt cannot fit the row it would have called, nor any other row
		// of the chain (llm.WalkChain, walkEnd) — the answer an upstream's
		// refusal of the prompt gets. Without a wire attempt the request
		// writes no row (book) and its reservation goes back (close: Abort);
		// after one (a smaller row refused the prompt before the check) the
		// row of that attempt is written and the reservation ends by the
		// wire contact (book: endMeter), as after any refusal.
		code, msg := contextLengthAnswer(c.alias, plan.Chain)
		c.rec.Reason = code
		window := llm.OverWindow(err)
		c.reply(func(w http.ResponseWriter) { writeCode(w, Error{Code: code, Message: msg, OverWindow: window}) })
		return chatOutcome{finish: llmlog.FinishError, redacted: &llmlog.RedactedErr{Class: backends.ClassBadRequest.String(), Code: code}}
	}
	if len(attempts) == 0 {
		// The walk ended without one wire attempt and without an admission
		// failure: no row of the chain serves the role (no model for it, or
		// every row window-skipped) — nothing eligible, no upstream fault.
		slog.Warn("gateway: the walk found no row to try", "alias", c.alias.Name, "role", c.alias.Role,
			"error", err, "request_id", c.w.Header().Get("X-Request-ID"))
		c.rec.NoteRejection(keyquota.RejectCapacity, keyquota.DetailNotOffered)
		c.refuse(CodeNoEligibleBackend, noEligibleMessage, false)
		return chatOutcome{finish: llmlog.FinishError, redacted: &llmlog.RedactedErr{Code: CodeNoEligibleBackend}}
	}
	lastClass := attempts[len(attempts)-1].Class
	if st.last.err == nil {
		st.last.err = err
	}
	// The attempt the walk names answers, not necessarily the last one: a
	// walk that ran out of rows answers by a row that could still take the
	// prompt (llm.WalkChain, #732).
	last, failed := walkAnswer(err, st.last, st.failed)
	a := mapAttemptFailure(last, failed, lastClass, answerContext{
		alias: c.alias, name: c.name(), chain: plan.Chain, relay4xx: c.s.RelayUpstream4xxMessages, snapshot: c.d.Pool.Snapshot,
	})
	a.namesWindow(err)
	c.rec.Reason = a.code
	c.reply(func(w http.ResponseWriter) {
		writeRetryAfter(w.Header(), a.retryAfter)
		writeCode(w, Error{Code: a.code, Message: a.message, ShouldRetry: a.shouldRetry, OverWindow: a.overWindow})
	})
	return chatOutcome{finish: llmlog.FinishError, redacted: &llmlog.RedactedErr{Class: a.class, Status: a.status, Code: a.code}}
}

// verdict answers a run the watcher, the shutdown or the client ended:
// ended reports one of them, code is what was written ("" when the client
// is gone and nothing could be).
//
// What ended the request's own context (left) is read there, not at the run:
// the run hears of it a moment later, and one that ended before — at its
// deadline — keeps its first cause. A revoked key taken for a client that left
// would be an empty 200. The run is read first, so that what it has heard is
// in left as well.
func (c *chatCall) verdict() (ended bool, code string) {
	c.syncLifecycle()
	cause, left := context.Cause(c.ctx), context.Cause(c.client)
	switch {
	case errors.Is(cause, errGatewayOff):
		c.rec.Reason = CodeNotFound
		c.reply(func(w http.ResponseWriter) { NotFound(w, c.r) })
		return true, CodeNotFound
	case errors.Is(cause, errModelGone):
		c.reply(func(w http.ResponseWriter) { refuseModelNotFound(w, c.r) })
		return true, CodeModelNotFound
	case errors.Is(cause, errShutdown):
		c.refuse(CodeInternalError, shutdownMessage, true)
		return true, CodeInternalError
	case errors.Is(cause, errRelayOverflow):
		// The client fell behind by more than the relay buffer (A03-W10):
		// it still reads — the stream ends with its error frame.
		c.refuse(CodeServerOverloaded, relayOverflowMessage, true)
		return true, CodeServerOverloaded
	case errors.Is(cause, errRecordingUnavailable):
		// A recording consumer's stream had no room to keep its next line
		// (record.go): it ends before that line, with its error frame.
		c.refuseRecording()
		return true, CodeRecordingUnavailable
	case errors.Is(cause, errClientGone):
		// A write to the client failed (it stopped reading): nothing more
		// can reach it (D4).
		return true, ""
	case errors.Is(left, auth.ErrCredentialRevoked):
		// The door's in-flight registry ended the request: its key stopped
		// authenticating (W01-8, K22).
		c.rec.Reason = CodeInvalidAPIKey
		c.reply(WriteInvalidAPIKey)
		return true, CodeInvalidAPIKey
	case left != nil:
		// The client is gone: nothing reaches it (design/02 §4.10.2 "Client
		// weg"); the row says aborted.
		return true, ""
	}
	return false, ""
}

// syncLifecycle puts an ended lifecycle on the run synchronously: AfterFunc
// delivers its cause from a goroutine of its own, so a shutdown that landed
// after the entry need not be on the run yet when the route asks
// (Fremd-Review 3 R3-1). A cause already set (client gone, watcher) stays
// the cause.
func (c *chatCall) syncLifecycle() {
	if c.d.Lifecycle != nil && c.d.Lifecycle.Err() != nil {
		c.cancel(errShutdown)
	}
}

// success checks once more before the write (D8), rewrites and writes.
func (c *chatCall) success(plan Plan, st *walkState) chatOutcome {
	switch err := c.d.stillServes(c.ctx, c.target); {
	case errors.Is(err, errGatewayOff), errors.Is(err, errModelGone):
		c.cancel(err)
		ended, code := c.verdict()
		if !ended { // the run had passed its deadline, and keeps that cause
			code = refuseHeld(err, c.rec, c.w, c.r)
		}
		return chatOutcome{finish: llmlog.FinishAborted, redacted: &llmlog.RedactedErr{Class: backends.ClassCanceled.String(), Code: code}}
	case err != nil:
		if ended, code := c.verdict(); ended {
			return chatOutcome{finish: llmlog.FinishAborted, redacted: &llmlog.RedactedErr{Class: backends.ClassCanceled.String(), Code: code}}
		}
		grantReadFailed(c.w, c.r, err)
		return chatOutcome{finish: llmlog.FinishError, redacted: &llmlog.RedactedErr{Code: CodeInternalError}}
	}
	body, err := rewriteChat(st.result.Body, "chatcmpl-"+c.id, st.admitted.Unix(), c.name(), plan.Lane, c.view)
	if err != nil {
		slog.Warn("gateway: upstream answer could not be rewritten", "error", err, "request_id", c.w.Header().Get("X-Request-ID"))
		c.refuse(CodeUpstreamError, upstreamErrorMessage, false)
		return chatOutcome{finish: llmlog.FinishError, redacted: &llmlog.RedactedErr{Class: "server_fault", Code: CodeUpstreamError}}
	}
	c.rec.PromptTokens, c.rec.CompletionTokens = st.tokens.PromptTokens, st.tokens.CompletionTokens
	c.rec.Usage = st.usageKind
	// The meter's view of the request's op bucket, on the successful answer
	// only (design/06 §4.4; lead decision M2 (c)).
	answer := append(body, '\n')
	// A recording consumer's answer is held before its first byte goes out
	// (record.go); one that cannot be is refused instead.
	if !c.recording.answer(c.ctx, answer) {
		c.refuseRecording()
		return chatOutcome{finish: llmlog.FinishError, redacted: &llmlog.RedactedErr{Class: "admission", Code: CodeRecordingUnavailable}}
	}
	if c.recording != nil {
		// The commit took its time: a request that stopped being served
		// meanwhile does not get the answer it held (record.go).
		if err := c.d.heldStillServes(c.ctx, c.client, c.target); err != nil {
			c.recording.withhold()
			c.cancel(err)
			code := refuseHeld(err, c.rec, c.w, c.r)
			return chatOutcome{finish: llmlog.FinishAborted, redacted: &llmlog.RedactedErr{Class: backends.ClassCanceled.String(), Code: code}}
		}
	}
	for k, v := range c.rateHeaders() {
		c.w.Header()[k] = v
	}
	setServedModel(c.w.Header(), st.served, c.alias.Role)
	c.w.Header().Set("Content-Type", "application/json")
	c.w.WriteHeader(http.StatusOK)
	// The body is the rewrite walk's output (rewrite.go rewriteChat, FOLGE-S):
	// the upstream's values after the walk's syntax check, every string
	// written with encoding/json's HTML escape — byte for byte what
	// json.Marshal wrote before (TestRewriteChatEscapeParity over every
	// escape class, TestRewriteChatIsTheBase, FuzzRewriteChatIsTheBase) —,
	// served as application/json. The buffer has room for the newline: the
	// append does not copy the answer.
	if _, err := c.w.Write(answer); err != nil { //nolint:gosec // G705: the body carries json.Marshal's HTML escape, written by the rewrite walk gosec's taint check does not know as a sanitizer (pinned byte-equal, see above)
		slog.Warn("gateway: failed to write the answer", "error", err, "request_id", c.w.Header().Get("X-Request-ID"))
	}
	return chatOutcome{finish: finishOf(st.result.FinishReason), response: body}
}

// finishOf maps an upstream finish_reason into the row vocabulary.
func finishOf(f string) string {
	switch f {
	case llmlog.FinishStop, llmlog.FinishLength, llmlog.FinishToolCalls, llmlog.FinishContentFilter:
		return f
	}
	return ""
}

// usageTotal is prompt + completion as the meter counts them (keyquota
// Settle): a negative counter counts 0, the sum saturates at the int range
// — an int sum of two reported counters can overflow and drop the usage
// marker of the access record and the row (Fremd-Review 4 F4-6).
func usageTotal(prompt, completion int) int {
	p, q := max(prompt, 0), max(completion, 0)
	if p > math.MaxInt-q {
		return math.MaxInt
	}
	return p + q
}

// record writes the request's ONE llmlog row (design/06 §4.6): the walk's
// telemetry, every wire attempt in metadata.chain, a RedactedErr — never the
// walk's raw error, which can carry the upstream body (B20).
func (c *chatCall) record(plan Plan, served *backends.Backend, attempts []llm.ChainAttempt, err error, st *walkState, out chatOutcome) {
	// The token columns carry the estimate too (design/06 §4.2 B-06-8): the
	// rollup and the boot seed read the columns, not metadata.
	tel := llmlog.Entry{RequiredSensitivity: string(c.required), Metadata: map[string]any{},
		PromptTokens: st.tokens.PromptTokens, CompletionTokens: st.tokens.CompletionTokens}
	c.arch.stampCallID(&tel)
	switch {
	case st.result != nil:
		tel.CostUSD = st.result.CostUSD
	case st.stream != nil:
		tel.CostUSD = st.stream.CostUSD
	}
	llm.StampServed(&tel, c.alias.Role, served)
	var class dispatch.Class
	if plan.Acquirer != nil {
		class = plan.Acquirer.Class()
	}
	llm.ApplyDispatchOutcome(&tel, attempts, err, class)
	var ttft *int64
	if c.sse != nil {
		if first := c.sse.firstFrame(); !first.IsZero() {
			ms := first.Sub(c.entry).Milliseconds()
			ttft = &ms
		}
	}
	request, response := "", ""
	if c.recording.logsBodies(c.s.BodyLogging, out.redacted != nil) {
		// The row's text of the array is sized, then booked, then written
		// (hardening 6): under an exhausted budget the row goes without it.
		if n := bodyLogSize(c.req.messages); c.cover(int64(n)) {
			request = bodyLogText(c.req.messages, n)
		}
		// The answer's text likewise, its prefix the row stores (FOLGE-S S4:
		// not a copy of the whole answer).
		if n := min(len(out.response), bodyLogTextMax); c.cover(int64(n)) {
			response = string(out.response[:n])
		}
	}
	row := llmlog.GatewayRow{
		Pipeline:   chatPipeline,
		ConsumerID: c.ca.ConsumerID,
		Gateway: withFederation(c.r.Context(), llmlog.Gateway{
			Alias: c.name(), Hop: c.rec.Hop, Usage: st.usageKind, ClientReqID: clientRequestID(c.r),
			Finish: out.finish, ModelKeyID: c.ca.ModelKeyID, Stream: c.sse != nil, TTFTMs: ttft,
		}),
		Telemetry:   tel,
		Attempts:    attempts,
		Err:         out.redacted,
		Request:     request,
		Response:    response,
		BodyLogging: c.s.BodyLogging,
	}
	c.recording.mark(&row)
	c.d.Record(row)
}

// bodyLogTextMax is how much of the message array's text the route hands to
// the log row: the row stores at most llmlog's gateway body cap (64 KiB) of
// a body, cut on a rune boundary, so every longer prefix of the same text
// stores the same. Pinned by TestBodyLogTextStoresWhatTheArrayStored.
const bodyLogTextMax = 64<<10 + utf8.UTFMax

// bodyLogWalk yields the text of the message array raw for the log row as
// the row stores it before its cut — valid UTF-8 with each run of invalid
// bytes one U+FFFD and no NUL (llmlog's storable) — piece by piece to put,
// up to bodyLogTextMax bytes (hardening 6, the class gate: string(raw)
// copied the whole array outside the reservation, and the row's cleaning
// grew a text of invalid bytes between ASCII ones to 8 × its size before
// cutting it).
func bodyLogWalk(raw []byte, put func(p []byte)) {
	n := 0
	invalid := false // the byte before was part of an invalid sequence
	for i := 0; i < len(raw) && n < bodyLogTextMax; {
		c := raw[i]
		size := 1
		switch {
		case c == 0:
			invalid = false
		case c < utf8.RuneSelf:
			put(raw[i : i+1])
			n++
			invalid = false
		default:
			_, size = utf8.DecodeRune(raw[i:])
			switch {
			case size > 1:
				put(raw[i : i+size])
				n += size
				invalid = false
			case !invalid:
				put(replacementChar)
				n += len(replacementChar)
				invalid = true
			}
		}
		i += size
	}
}

// replacementChar is U+FFFD, what the log row writes for invalid bytes.
var replacementChar = []byte(string(utf8.RuneError))

// bodyLogSize is the length of bodyLogText(raw).
func bodyLogSize(raw []byte) int {
	n := 0
	bodyLogWalk(raw, func(p []byte) { n += len(p) })
	return n
}

// bodyLogText is the log row's text of raw, written once into size bytes
// (bodyLogSize).
func bodyLogText(raw []byte, size int) string {
	var b strings.Builder
	b.Grow(size)
	bodyLogWalk(raw, func(p []byte) { b.Write(p) })
	return b.String()
}

// clientRequestID is the client's own request id (X-Request-ID, else
// X-Client-Request-Id): stored in metadata.gw.client_req_id only, never
// sent upstream and never the answer's id (B16).
func clientRequestID(r *http.Request) string {
	if v := r.Header.Get("X-Request-ID"); v != "" {
		return v
	}
	return r.Header.Get("X-Client-Request-Id")
}

// setWriteDeadline moves the connection's write deadline (a writer without
// deadline support — a test recorder — ignores it).
func setWriteDeadline(w http.ResponseWriter, t time.Time) {
	_ = http.NewResponseController(w).SetWriteDeadline(t)
}
