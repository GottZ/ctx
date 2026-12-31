package handler

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/modelkey"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// validRequestID matches only hex characters and hyphens.
var validRequestID = regexp.MustCompile(`^[0-9a-fA-F-]+$`)

const maxRequestIDLen = 64

// SchedulerNotifier signals interactive demand for the lifetime of one HTTP
// request. InteractiveArrived marks the request entering the house and returns
// an idempotent done that MUST run at handler end to mark it leaving
// (design/05 §4.1, A5-W0). The process-wide dispatcher implements this directly
// — its demand herald is the successor of the old scheduler query-demand
// mirror. The single-method closure form is deliberate: it keeps the
// idempotent-done guarantee the herald primitive already pins (dispatch
// TestHeraldDoneIdempotent) and needs no caller-side start/end pairing state —
// the returned done IS the "InteractiveDone".
type SchedulerNotifier interface {
	InteractiveArrived() func()
}

// WithScheduler wraps an http.HandlerFunc to signal interactive demand for the
// duration of the request. The wrapper and every mount stay structurally
// unchanged across A5-W0 — only the injected object moves from the scheduler
// (old QueryStart/QueryEnd mirror) to the dispatcher (the demand herald).
func WithScheduler(sn SchedulerNotifier, next http.HandlerFunc) http.HandlerFunc {
	if sn == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		done := sn.InteractiveArrived()
		defer done()
		next(w, r)
	}
}

type contextKey string

const (
	requestIDKey contextKey = "request_id"
	authResultKey contextKey = "auth_result"
	// consumerAuthKey carries the *auth.ConsumerAuth of a model-key request
	// (the /v1 door, ModelAuth). A request carries it or an AuthResult,
	// never both: each door refuses a context the other one filled
	// (design/01 §4.2 stage 0 and its counterpart in Auth).
	consumerAuthKey contextKey = "consumer_auth"
	// askingKeyKey carries the AuthResult of the key a request runs for when
	// its own AuthResult is not that key's (askingKey).
	askingKeyKey contextKey = "asking_key"
	// questionRaiseKey carries the level the MCP query tool's caller asks its
	// question to be handled at, at least (questionRaise).
	questionRaiseKey contextKey = "question_raise"
)

// RequestIDFromContext extracts the request ID from the context.
func RequestIDFromContext(ctx context.Context) string {
	if id, ok := ctx.Value(requestIDKey).(string); ok {
		return id
	}
	return ""
}

// AuthResultFromContext extracts the AuthResult from the context.
func AuthResultFromContext(ctx context.Context) *auth.AuthResult {
	if ar, ok := ctx.Value(authResultKey).(*auth.AuthResult); ok {
		return ar
	}
	return nil
}

// askingKey is the AuthResult of the key a request runs for. That is the
// request's own, but for a request a handler makes under a narrower AuthResult
// it builds itself (chatQueryRunner: the session's scopes, no tenant), which
// keeps the key's beside it. What a tenant sets for all of its keys is asked of
// this one (callerFloor); what the request may read never is.
func askingKey(ctx context.Context) *auth.AuthResult {
	if ar, ok := ctx.Value(askingKeyKey).(*auth.AuthResult); ok {
		return ar
	}
	return AuthResultFromContext(ctx)
}

// withQuestionRaise asks the /api/query handler behind ctx to handle its
// question at level s at least.
func withQuestionRaise(ctx context.Context, s backends.Sensitivity) context.Context {
	return context.WithValue(ctx, questionRaiseKey, s)
}

// questionRaise is the level withQuestionRaise left in ctx; false without one.
func questionRaise(ctx context.Context) (backends.Sensitivity, bool) {
	s, ok := ctx.Value(questionRaiseKey).(backends.Sensitivity)
	return s, ok
}

// ConsumerAuthFromContext extracts the ConsumerAuth of a model-key request
// (ModelAuth); nil on every knowledge path.
func ConsumerAuthFromContext(ctx context.Context) *auth.ConsumerAuth {
	if ca, ok := ctx.Value(consumerAuthKey).(*auth.ConsumerAuth); ok {
		return ca
	}
	return nil
}

// RequestTenantScope resolves the authenticated tenant scope from a request
// context, for config's per-tenant snapshot resolution (MT 06-C5). It is the
// cycle-free wrapper the config package cannot write itself — config must not
// import handler/auth — so main wires it via config.SetRequestScopeHook at boot.
//
// The scope is the requesting key's HomeScope: the tenant's OWN policy scope,
// the same string that already drives writeScope (context_store.go:93) and is
// consistent with the read-scope set Achse 02 feeds ctx_rrf. Per design §11.1
// the tenant identity IS the scope namespace, NOT the tenant UUID
// (AuthResult.TenantID): the per-tenant config lives in context_settings.scope,
// so the overlay keys on the scope string, and a UUID would match no settings
// row. An absent AuthResult (anonymous/health paths) or an empty HomeScope
// returns "", which makes SnapshotForRequest fall back to the base generation
// (fail-safe, §4.2); a reserved (_-prefixed) scope is rejected inside the store.
//
// TENANT-DECISION(06-C5-scope): tenantScope == ar.HomeScope (scope namespace).
// Alt: ar.TenantID (UUID). Reversible if Achse 01 ever splits a parallel
// tenant_id away from the scope dimension — then this wrapper and
// LoadSettingOverrides would key on the UUID (§11.1).
//
// A model-key request (W01-6, design/01 §4.5) resolves its consumer's
// tenant_scope, so tenant overrides apply to the tenant's consumers too;
// an empty tenant_scope means the base snapshot. A context with both
// credentials is a wiring defect the doors refuse; should one reach here it
// stays on the base snapshot.
func RequestTenantScope(ctx context.Context) string {
	ar, ca := AuthResultFromContext(ctx), ConsumerAuthFromContext(ctx)
	switch {
	case ar != nil && ca != nil:
		return ""
	case ar != nil:
		return ar.HomeScope
	case ca != nil && ca.IsValid:
		return ca.TenantScope
	}
	return ""
}

// RequestPrincipal resolves the dispatch admission principal from the
// authenticated request context (Vorhaben E MW4, design/03 §4.1.1). It is
// the cycle-free wrapper dispatch cannot write itself — dispatch is a leaf
// package and must not import handler/auth — so main wires it via
// dispatch.SetPrincipalHook at boot, BEFORE the scheduler goroutines spawn:
// unlike the HTTP-only request-scope hooks, Acquire also runs on detached
// background contexts. An absent AuthResult (detached scheduler ctx,
// anonymous paths) yields the zero Principal, which is structurally
// background — an interactive acquire on such a ctx runs into the B8
// downgrade. Emptiness stays pinned on ApiKeyID inside dispatch: a synthetic
// AuthResult with an empty key id (chat.go RunQuery, the S9 finding)
// downgrades too instead of forming an anonymous interactive bucket.
//
// A model-key request (ModelAuth, design/01 §4.5, wave W01-7) resolves to a
// consumer principal: ApiKeyID, HomeScope and PrincipalID stay empty (I-K0 —
// B8 remains the only interactive entrance for knowledge keys, a consumer
// has no corpus home and is no person), TenantID is attribution only. The
// dispatcher refuses it in every class with External() == false (I-K10).
// A context with both credentials — the doors refuse each other's context,
// so this is the second line — or with a ConsumerAuth that is invalid or
// names no consumer (AuthenticateModelKey produces neither: consumer_id is
// NOT NULL; review 2 FR2-1) yields the poisoned principal {Conflict: true}:
// never the zero principal, which is ctx' own detached work. The knowledge
// branch is byte-identical to before.
func RequestPrincipal(ctx context.Context) dispatch.Principal {
	ar, ca := AuthResultFromContext(ctx), ConsumerAuthFromContext(ctx)
	switch {
	case ar != nil && ca != nil:
		slog.Error("dispatch: request carries both a knowledge and a model credential")
		return dispatch.Principal{Conflict: true}
	case ca != nil && ca.IsValid && ca.ConsumerID != "":
		return dispatch.Principal{
			TenantID:     ca.TenantID,
			ConsumerID:   ca.ConsumerID,
			ConsumerKind: string(ca.Kind),
			FairWeight:   ca.FairWeight,
		}
	case ca != nil:
		slog.Error("dispatch: request carries an invalid model credential (not valid, or without a consumer id)")
		return dispatch.Principal{Conflict: true}
	case ar != nil:
		return dispatch.Principal{
			ApiKeyID:    ar.ApiKeyID,
			TenantID:    ar.TenantID,
			HomeScope:   ar.HomeScope,
			PrincipalID: ar.PrincipalID,
		}
	}
	return dispatch.Principal{}
}

// isValidRequestID checks that a client-supplied request ID contains only
// hex characters (0-9, a-f, A-F) and hyphens, and is at most 64 characters.
func isValidRequestID(id string) bool {
	return len(id) > 0 && len(id) <= maxRequestIDLen && validRequestID.MatchString(id)
}

// RequestID assigns a unique ID to each request and adds it to the context and response header.
// Client-supplied IDs are accepted only if they contain hex characters and hyphens
// and are at most 64 characters long; otherwise a server-generated ID is used.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !isValidRequestID(id) {
			b := make([]byte, 8)
			if _, err := rand.Read(b); err != nil {
				slog.Error("failed to generate request ID", "error", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			id = hex.EncodeToString(b)
		}

		ctx := context.WithValue(r.Context(), requestIDKey, id)
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// responseWriter wraps http.ResponseWriter to capture the status code and,
// for the request log and the handlers' error lines, whether the request's
// client went away (issue #417, clientGone).
type responseWriter struct {
	http.ResponseWriter
	statusCode int
	// logClaimed: a stage further in writes this request's log line
	// itself (the model groups' access log, W06-9), so Logger stays
	// silent — a request is one line, not two.
	logClaimed bool
	// reqCtx is the request's own context as Logger received it: the one
	// net/http cancels when the client closes the connection or a write to
	// it fails. nil for a writer built outside Logger.
	reqCtx context.Context
	// serverDeadline: a write, a flush or a read of the request body failed
	// on a deadline of the connection while reqCtx was still alive, or the
	// answer's write deadline ended the request's reads (answer_deadline.go). net/http
	// then cancels reqCtx exactly as for a client that left, but it was the
	// server's own deadline (http.Server.WriteTimeout or ReadTimeout, a
	// stream's SetWriteDeadline window) that ended the request. Atomic: a
	// stream's heartbeat writes from a goroutine of its own.
	serverDeadline atomic.Bool
	// deadline follows the connection's write deadline for the reads that end
	// with their answer (answer_deadline.go).
	deadline answerDeadline
	// verdict is clientGone's answer, fixed by Logger when the handler
	// returned (issue #453): net/http then cancels reqCtx with the same plain
	// cancellation a client that leaves causes (server.go: w.cancelCtx after
	// ServeHTTP), so a goroutine that outlives the handler asks the request's
	// verdict, not reqCtx. verdictOpen while the handler runs.
	verdict atomic.Int32
	// start is when Logger received the request: the duration a client-gone
	// line states (issue #453).
	start time.Time
	// waited names what the request waited for when its client gave up
	// (waitNone, waitPool, waitAdmission): set by the pool's acquire tracer
	// (NoteAbandonedAcquire) or by an error line whose failure is an
	// abandoned admission wait. The server had no slot ready — such an
	// abort is logged at WARN (issue #453).
	waited atomic.Int32
	// wrote: the handler wrote a status, a body byte or a flush. Until then
	// statusCode holds its start value, the 200 net/http answers a live
	// request whose handler wrote nothing — not a status the handler wrote
	// into a gone connection (issue #453). Atomic: a stream writes from a
	// heartbeat goroutine of its own.
	wrote atomic.Bool
}

// handlerWroteNothing is the handler_status of a request whose client left
// while its handler wrote nothing (issue #453): no status, no byte.
const handlerWroteNothing = 0

// handlerStatus is the handler_status of the 499 line: the status the
// handler wrote, or handlerWroteNothing.
func (rw *responseWriter) handlerStatus() int {
	if !rw.wrote.Load() {
		return handlerWroteNothing
	}
	return rw.statusCode
}

// The values of responseWriter.waited.
const (
	waitNone int32 = iota
	waitPool
	waitAdmission
)

// NoteAbandonedAcquire is pgxdb.AcquireWaitNoter: a pool acquire on a
// context of this request ended on a cancellation. It counts only when the
// request's own context has ended by then — a context the server cancelled
// itself (a child with its own cancel) while the request lives is no client
// that gave up.
func (rw *responseWriter) NoteAbandonedAcquire() {
	if rw.reqCtx != nil && rw.reqCtx.Err() == nil {
		return
	}
	rw.waited.CompareAndSwap(waitNone, waitPool)
}

// waitedFor names what the request waited for when its client gave up, ""
// for nothing.
func (rw *responseWriter) waitedFor() string {
	switch rw.waited.Load() {
	case waitPool:
		return "db_connection"
	case waitAdmission:
		return "admission"
	}
	return ""
}

// The values of responseWriter.verdict.
const (
	verdictOpen int32 = iota // the handler has not returned
	verdictLive              // it returned with the client still there
	verdictGone              // it returned after the client went away
)

// clientGone reports whether the request ended because its client went away
// (issue #417): reqCtx carries net/http's plain cancellation — no deadline,
// no cause of its own, which only a stage inside Logger could set — and no
// write or body read failed on a connection deadline before it
// (serverDeadline). Shutdown does not cancel reqCtx (it waits for the
// request), and http.Server.ReadTimeout reaches it only through a body read
// that runs past it, which requestBody notes; once the body is read, net/http
// clears the read deadline before it watches the connection. Two cases count
// as gone although the peer may still read: a client that half-closes its
// sending side (net/http sees EOF; no proxy in front of ctxd does this), and
// HTTP/2, where the WriteTimeout timer resets the stream before a write
// fails — ctxd serves HTTP/1.1 only (newHTTPServer).
//
// Once the handler returned, the answer is the one Logger fixed at that
// moment (verdict).
func (rw *responseWriter) clientGone() bool {
	switch rw.verdict.Load() {
	case verdictLive:
		return false
	case verdictGone:
		return true
	}
	return rw.clientLeft()
}

// clientLeft is clientGone's answer while the handler runs.
func (rw *responseWriter) clientLeft() bool {
	if rw.reqCtx == nil || rw.reqCtx.Err() != context.Canceled || context.Cause(rw.reqCtx) != context.Canceled { //nolint:errorlint // net/http's plain cancellation is exactly the sentinel
		return false
	}
	return !rw.serverDeadline.Load()
}

// noteDeadline records a write, flush or body read that failed on a
// connection deadline while the request was still alive (see
// serverDeadline).
func (rw *responseWriter) noteDeadline(alive bool, err error) {
	if alive && err != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		rw.serverDeadline.Store(true)
	}
}

// settle fixes the verdict when the handler returned and reports it: net/http
// has not cancelled reqCtx for the return yet (it does once Logger returns),
// so a cancelled reqCtx here is the client's leaving.
func (rw *responseWriter) settle() bool {
	left := rw.clientLeft()
	v := verdictLive
	if left {
		v = verdictGone
	}
	rw.verdict.Store(v)
	return left
}

func (rw *responseWriter) alive() bool { return rw.reqCtx == nil || rw.reqCtx.Err() == nil }

func (rw *responseWriter) Write(p []byte) (int, error) {
	alive := rw.alive()
	rw.wrote.Store(true)
	n, err := rw.ResponseWriter.Write(p)
	rw.noteDeadline(alive, err)
	return n, err
}

// requestBody wraps the request body for serverDeadline: a body read that
// runs past http.Server.ReadTimeout fails with a timeout, and net/http
// cancels the request context for it as for a client that left.
type requestBody struct {
	io.ReadCloser
	rw *responseWriter
}

func (b *requestBody) Read(p []byte) (int, error) {
	alive := b.rw.alive()
	n, err := b.ReadCloser.Read(p)
	b.rw.noteDeadline(alive, err)
	return n, err
}

// FlushError is what http.ResponseController.Flush calls first: the flush
// reaches the writer underneath as before (through its controller), and a
// flush that fails on the write deadline is noted. No Flush method: an
// http.Flusher assertion on this writer answers as it always did.
func (rw *responseWriter) FlushError() error {
	alive := rw.alive()
	rw.wrote.Store(true)
	err := http.NewResponseController(rw.ResponseWriter).Flush()
	rw.noteDeadline(alive, err)
	return err
}

// claimRequestLog marks the request whose response chain w belongs to as
// logged by the caller: it walks w's Unwrap chain to Logger's writer. A
// writer in between that does not unwrap ends the walk, and Logger then
// logs as usual — the failure direction is a second line, never a missing
// one.
func claimRequestLog(w http.ResponseWriter) {
	if rw := loggedResponse(w); rw != nil {
		rw.logClaimed = true
	}
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.wrote.Store(true)
	rw.ResponseWriter.WriteHeader(code)
}

// Unwrap exposes the underlying ResponseWriter so http.NewResponseController can
// reach Flush/Hijack through this status-capturing wrapper. Without it the
// controller stops here and the query heartbeat's flushes are buffered to the
// end of the response (no streaming -> reverse-proxy read-timeout 504).
func (rw *responseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}

// Logger logs each HTTP request with method, path, status, and duration —
// except the requests a model group (/v1, /v2) logs itself
// (GatewayAccessLog claims them, W06-9): there the group's own line or
// throttled refusal count is the request's one log entry, so a refusal
// flood cannot write a line per request through this logger (B-06-22). The
// claim, not a path prefix, decides: a /v1 path that never reaches the
// group (no group mounted, or a raw path chi routes elsewhere) keeps its
// line here.
//
// A request whose client went away before the handler returned
// (responseWriter.clientGone, issue #417) is logged with status 499
// (StatusClientClosedRequest) and the status the handler wrote into the dead
// connection as handler_status — 0 when it wrote nothing (issue #453);
// nothing reached the client. A request whose read the answer's write deadline
// ended (answer_deadline.go) carries answer_deadline=true. Every other
// request keeps its line byte for byte. The writer travels in the request
// context, so a handler's error line can ask the same question
// (logRequestError).
func Logger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK, reqCtx: r.Context(), start: start}
		rw.deadline.at = serverWriteDeadline(r, start)
		inner := r.WithContext(pgxdb.WithAwaitedCommit(pgxdb.WithAcquireWaitNoter(context.WithValue(r.Context(), requestLogKey{}, rw), rw)))
		if r.Body != nil && r.Body != http.NoBody {
			inner.Body = &requestBody{ReadCloser: r.Body, rw: rw}
		}

		defer rw.leaveDeadline()
		next.ServeHTTP(rw, inner)
		left := rw.settle()

		if rw.logClaimed {
			return
		}
		status, log := rw.statusCode, slog.Info
		var gone []any
		if left {
			status, gone = StatusClientClosedRequest, []any{"handler_status", rw.handlerStatus()}
			if w := rw.waitedFor(); w != "" {
				log, gone = slog.Warn, append(gone, "waited_for", w)
			}
		}
		if rw.deadline.readEnded() {
			gone = append(gone, "answer_deadline", true)
		}
		log("http request", append([]any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"duration_ms", time.Since(start).Milliseconds(),
			"request_id", RequestIDFromContext(r.Context()),
		}, gone...)...)
	})
}

// Recovery recovers from panics in HTTP handlers and returns a 500 error.
func Recovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic recovered",
					"error", rec,
					"stack", string(debug.Stack()),
					"method", r.Method,
					"path", r.URL.Path,
					"request_id", RequestIDFromContext(r.Context()),
				)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// credentialFromRequest extracts the RAW credential from the X-Context-Key
// header or an Authorization: Bearer token — deliberately WITHOUT SanitizeKey:
// the ctxt_/ctxr_ prefix of an opaque token (S3) must survive extraction so
// resolveCredential can branch on it, and it must do so header-agnostically
// (a ctxt_ token via X-Context-Key would otherwise be hex-stripped into the
// raw-key path — design 03 §4, RVW-Vollst-F6). Shared by the Auth middleware
// (connect-time) and both SSE in-stream re-auth paths (events.go,
// project_events.go) so all three read the credential identically.
func credentialFromRequest(r *http.Request) string {
	rawKey := r.Header.Get("X-Context-Key")
	if rawKey == "" {
		if bearer := r.Header.Get("Authorization"); strings.HasPrefix(bearer, "Bearer ") {
			rawKey = strings.TrimPrefix(bearer, "Bearer ")
		}
	}
	return strings.TrimSpace(rawKey)
}

// sessionCookieName is the httpOnly web-session cookie (design 05 §4.2 path
// 3, wave R2). Its value is the context_web_sessions row id; issuance (login)
// lands in R3 — until then only seeded rows can resolve.
const sessionCookieName = "ctx_session"

// requestCredential extracts the request's credential with the §4.2
// precedence: a header credential (X-Context-Key / Bearer) ALWAYS wins; only
// a request with no header credential at all falls through to the session
// cookie (isSession=true). The discrimination is an explicit flag, never a
// value shape — a session id is a dashed UUID that SanitizeKey would strip
// into a 32-hex, key-shaped string, so shape-sniffing could misroute it.
// Shared by the Auth middleware and both SSE re-auth seams: the streams
// capture (raw, isSession) at connect time and the tick re-resolves the
// same pair, so a cookie-carried stream dies with its session exactly like
// a token-carried stream dies with its token.
func requestCredential(r *http.Request) (raw string, isSession bool) {
	if raw = credentialFromRequest(r); raw != "" {
		return raw, false
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		return c.Value, true
	}
	return "", false
}

// resolveRequestCredential resolves either credential shape onto the ONE
// AuthResult gate: a session id runs overlay→token→ctx_auth_by_id (05 §4.2
// path 3), everything else takes the S3 resolveCredential branches. A
// session miss of ANY kind never falls back to the key path (fail-closed,
// same rule as the ctxt_ branch). csrfSecret is non-empty ONLY on a valid
// session resolve — the Auth middleware checks it against X-CSRF-Token on
// state-changing cookie requests (R3, 05 §4.4); header-credential paths
// carry no ambient authority and need no CSRF.
func resolveRequestCredential(ctx context.Context, pool *pgxpool.Pool, raw string, isSession bool) (*auth.AuthResult, string, error) {
	if !isSession {
		ar, err := resolveCredential(ctx, pool, raw)
		return ar, "", err
	}
	apiKeyID, csrfSecret, ok, err := store.ResolveWebSession(ctx, pool, raw)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return &auth.AuthResult{IsValid: false}, "", nil
	}
	ar, err := auth.AuthenticateByID(ctx, pool, apiKeyID)
	return ar, csrfSecret, err
}

// csrfTokenKey carries the session's csrf_secret through the request context
// (set by Auth on the cookie path) so whoami can hand it to the SPA — the
// synchronizer-token delivery channel (05 §4.4).
type csrfTokenContextKey struct{}

// CSRFTokenFromContext returns the session csrf token, or "" on header-
// credential requests.
func CSRFTokenFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(csrfTokenContextKey{}).(string); ok {
		return v
	}
	return ""
}

// stateChanging reports whether the method mutates (the CSRF-relevant set).
func stateChanging(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// resolveCredential is the ONE credential→AuthResult gate for all HTTP auth
// paths (design 03 §4, wave S3). Branching happens on the extracted value,
// BEFORE SanitizeKey, independent of the source header:
//
//   - ctxt_ (opaque access token, 099): token-store lookup → ctx_auth_by_id.
//     A miss NEVER falls back to the raw-key path (explicit fail-closed) —
//     unknown, expired and revoked tokens are all the same invalid result.
//   - ctxr_ (refresh token): explicitly rejected — a refresh token is not an
//     access credential; the SQL token_type='access' filter is only the
//     second belt.
//   - ctxm_ (model key of the /v1 model API, modelkey.HasPrefix — also behind
//     whitespace and the invisible characters a paste carries): explicitly
//     rejected without a database round-trip (design/01 §4.3, W01-4). Model
//     keys are their own credential class and never authenticate a knowledge
//     request (masterplan I-K0); before this branch SanitizeKey reduced one to
//     a hex remnant and sent that to ctx_auth.
//   - anything else: the raw-api-key path, byte-identical to the pre-S3
//     behaviour (auth.AuthenticateRaw: SanitizeKey → ctx_auth). Raw keys are
//     pure hex, so a prefixed token can never be misclassified here and vice
//     versa.
//
// Both token and key materialise through the SAME ctx_auth_by_id scope-build
// (095): a revoked key or deactivated principal kills its tokens instantly,
// with no separate token-revocation bookkeeping.
func resolveCredential(ctx context.Context, pool *pgxpool.Pool, raw string) (*auth.AuthResult, error) {
	switch {
	case strings.HasPrefix(raw, store.AccessTokenPrefix):
		// RFC 8707 audience membership (S5/W03-6): the token's audiences
		// must contain OUR canonical MCP resource. Enforceable only with a
		// configured canonical issuer (S2) — unset skips the gate (see
		// LookupAccessToken doc); raw api keys bypass it by design (the
		// documented E2 spec deviation, design 03 §4).
		requiredAudience := ""
		if issuer := strings.TrimRight(strings.TrimSpace(os.Getenv(EnvCanonicalIssuer)), "/"); issuer != "" {
			requiredAudience = issuer + "/mcp"
		}
		apiKeyID, ok, err := store.LookupAccessToken(ctx, pool, raw, requiredAudience)
		if err != nil {
			return nil, err
		}
		if !ok {
			return &auth.AuthResult{IsValid: false}, nil
		}
		return auth.AuthenticateByID(ctx, pool, apiKeyID)
	case strings.HasPrefix(raw, store.RefreshTokenPrefix):
		return &auth.AuthResult{IsValid: false}, nil
	case modelkey.HasPrefix(raw):
		return &auth.AuthResult{IsValid: false}, nil
	default:
		return auth.AuthenticateRaw(ctx, pool, raw)
	}
}

// Auth creates middleware that authenticates requests via X-Context-Key header
// or Authorization: Bearer token — resolveCredential branches on opaque ctxt_
// tokens vs raw API keys (S3) — or, header-less, via the ctx_session cookie
// (R2: overlay→token→ctx_auth_by_id, same downstream AuthResult shape).
func Auth(pool *pgxpool.Pool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Mutual exclusion, first check (design/01 §4.2, B6): a request
			// the model-key door already authenticated is a wiring defect
			// here — the two doors are stacked. A hard 500 instead of a
			// request that carries both credential classes.
			if ConsumerAuthFromContext(r.Context()) != nil {
				slog.Error("auth: request already carries a model-key ConsumerAuth — handler.Auth stacked behind ModelAuth (wiring defect)",
					"path", r.URL.Path,
					"request_id", RequestIDFromContext(r.Context()),
				)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "authentication error"})
				return
			}
			raw, isSession := requestCredential(r)
			result, csrfSecret, err := resolveRequestCredential(r.Context(), pool, raw, isSession)
			if err != nil {
				logRequestError(r.Context(), "auth failed",
					"error", err,
					"request_id", RequestIDFromContext(r.Context()),
				)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "authentication error"})
				return
			}

			// CSRF synchronizer gate (R3, 05 §4.4) — cookie path ONLY: the
			// cookie is ambient, so every state-changing request must echo
			// the per-session secret in X-CSRF-Token (delivered via whoami).
			// Header-credential requests carry no ambient authority and pass
			// untouched (the MCP-Bearer regression gate). Comparison is
			// constant-time — the secret is high-entropy, but the check is
			// on the hot path and the guard costs nothing.
			if isSession && result.IsValid && stateChanging(r.Method) {
				if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(csrfSecret)) != 1 {
					writeJSON(w, http.StatusForbidden, map[string]string{"error": "missing or invalid CSRF token"})
					return
				}
			}

			if !result.IsValid {
				// RFC 9728 §5.1 (S5/W03-5): the 401 points the client at
				// the protected-resource metadata AND names the scope to
				// request — MCP clients bootstrap their auth flow from
				// exactly this header.
				issuer := strings.TrimRight(strings.TrimSpace(os.Getenv(EnvCanonicalIssuer)), "/")
				if issuer == "" {
					issuer = "https://" + r.Host
				}
				w.Header().Set("WWW-Authenticate",
					fmt.Sprintf(`Bearer resource_metadata=%q, scope="mcp"`,
						issuer+"/.well-known/oauth-protected-resource/mcp"))
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}

			// Per-request narrowing (Achse 02 C-1, narrowing.go): the handlers
			// see the narrowed AuthResult; the request key below stays the
			// key's own. Every answer of an accepted narrowing carries its echo.
			narrowed, rej := narrowAuth(r, result)
			if rej != nil {
				writeJSONReject(w, rej)
				return
			}
			setNarrowingEcho(w, narrowed)

			ctx := context.WithValue(r.Context(), authResultKey, narrowed)
			// The request's key and the scopes it granted travel to every
			// write the request makes (issue #555, store.WithRequestKey): a
			// write whose key a tenant-delete removed, or took a scope from,
			// while the request ran writes nothing. Fed from the UNNARROWED
			// result: a narrowing shrinks what the request may do, never what
			// the recheck holds the key to.
			ctx = store.WithRequestKey(ctx, store.RequestKey{
				ID:            result.ApiKeyID,
				HomeScope:     result.HomeScope,
				AllowedScopes: result.AllowedScopes,
				WriteScopes:   result.WriteScopes,
			})
			if csrfSecret != "" {
				ctx = context.WithValue(ctx, csrfTokenContextKey{}, csrfSecret)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RequireMember gates a route on ANY valid authenticated key (member tier and
// up). Mount AFTER Auth — Auth already rejects invalid/missing keys with 401,
// so in the production chain this is the explicit, DB-free, PROBEABLE in-mount
// gate that makes a member surface fail-closed the same structural way
// RequireAdmin does (design/03 §5.1: the gate lives in the SAME function as the
// routes, so the negative probe exercises exactly the chain production mounts).
// A missing or invalid AuthResult yields 401 — no member handler downstream
// ever runs without a caller identity to scope against (the K-T1 pairing: the
// gate admits, the handler scopes reads to the caller's visible scopes).
// Negative probe: TestTypesMemberGate_NoAuth401 was red against MountTypes with
// this Use() line removed (the nil AuthResult reached the handler and panicked
// — into typeVisibleScopes then, into the store layer since #112 made it
// nil-safe — the fail-open trap made visible).
func RequireMember(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ar := AuthResultFromContext(r.Context())
		if ar == nil || !ar.IsValid {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"success": false, "error": "unauthorized",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAdmin gates a route on the admin tier (052). Mount AFTER Auth —
// it reads the AuthResult from the request context. Non-admin (or missing
// auth context) yields 403; the response shape matches the API envelope.
// Negative probe: TestRequireAdmin_NonAdmin403 / TestManageAdminGate_* were
// red against the ungated chain before this landed (G03, 2026-06-10).
func RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ar := AuthResultFromContext(r.Context())
		if ar == nil || !ar.IsValid || !ar.IsAdmin {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"success": false, "error": "admin key required",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAdminOrTenantAdmin gates a route on EITHER the server-admin tier (M052)
// OR a tenant-admin (owner/admin role) of the caller's OWN tenant (MT T37b,
// 04-W5). Mount AFTER Auth. It only ADMITS the caller — it does NOT filter the
// payload; the route's handler MUST itself scope the response to the caller's
// tenant (the /api/llmlog handler applies the per-tenant api_key_id filter).
// Pairing the looser gate with the in-handler filter is the K-T1 invariant: a
// gate-without-filter would leak every tenant's telemetry. A member or an
// unauthenticated caller gets 403 (same body as RequireAdmin — no tier oracle).
func RequireAdminOrTenantAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ar := AuthResultFromContext(r.Context())
		admitted := ar != nil && (ar.IsServerAdmin() || ar.IsTenantAdminOf(ar.TenantID))
		if !admitted {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"success": false, "error": "admin key required",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SecurityHeaders adds security-related response headers to every request.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// BlockBounds puts the instance's bounds on a block's tags and metadata
// (writes.block_tags_max_bytes, writes.block_metadata_max_bytes; issue #569)
// into the context of every request, where the store's block writes read them
// (store.WithBlockBounds). The settings are global-only, so the base snapshot
// is the value whoever asks; one snapshot holds for the whole request.
func BlockBounds(cfg ConfigStore) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(store.WithBlockBounds(r.Context(), BlockBoundsOf(cfg))))
		})
	}
}

// BlockBoundsOf is the two settings as they stand: for BlockBounds, and for the
// forge's pull, which cuts at the metadata's (store.CapForgeMeta).
func BlockBoundsOf(cfg ConfigStore) store.BlockBounds {
	writes := cfg.Snapshot().Writes //nolint:forbidigo // MT 06 OWNER: two global-only keys, read before the request has a tenant.
	return store.BlockBounds{TagsBytes: writes.BlockTagsMaxBytes, MetadataBytes: writes.BlockMetadataMaxBytes}
}

// MaxBodySize limits the request body to maxBytes. Returns 413 if exceeded.
func MaxBodySize(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}

// MaxBodySizeStrict is MaxBodySize for handlers that own their error surface —
// third-party ones above all. It rejects a declared over-cap body with the
// house envelope BEFORE the handler runs, and still wraps the body afterwards.
//
// Rationale (Gap-C6-b): MaxBodySize only wraps, so the verdict surfaces as a
// MaxBytesError inside whoever reads the body. Our own handlers translate that
// into 413 + envelope (decodeIssueBody); the MCP SDK does not — it answers
// plain-text 400 "failed to read body" (go-sdk streamable.go:433-435). A caller
// then cannot tell an over-cap body from a malformed one.
//
// Mount AFTER Auth: the pre-check answers before any handler work, so mounting
// it first would let an anonymous caller confirm route and cap.
//
// Residual: a request without a declared Content-Length (chunked) still falls
// through to the wrapping guard — memory stays bounded, only the response shape
// is the handler's. Declared-length requests are the ones we can answer cleanly,
// and every MCP client sends one.
//
// Since W02-02 a thin wrapper over MaxBodySizeStrictWith with the house 413
// writer; the bytes it answers are unchanged (TestMaxBodySizeStrictHouseBytes).
func MaxBodySizeStrict(maxBytes int64) func(http.Handler) http.Handler {
	return MaxBodySizeStrictWith(func() int64 { return maxBytes }, writeHouseTooLarge)
}

// writeHouseTooLarge is the house-envelope 413 of MaxBodySizeStrict.
func writeHouseTooLarge(w http.ResponseWriter, _ *http.Request, maxBytes int64) {
	writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
		"success": false,
		"error":   fmt.Sprintf("request body exceeds %s cap", byteCap(maxBytes)),
	})
}

// MaxBodySizeStrictWith is MaxBodySizeStrict with the cap and the 413 writer
// supplied by the surface that mounts it (design/02 §4.2 stage 3): the
// OpenAI-compatible gateway answers in its own envelope and counts the
// refusal in its ledger (oai.RefuseRequestTooLarge, which needs the request
// for its access record), and its cap is the hot gateway.max_request_bytes,
// so maxBytes is read once per request. Same mounting rule — AFTER the
// authenticating middleware — and the same residual for undeclared lengths.
func MaxBodySizeStrictWith(maxBytes func() int64, onTooLarge func(http.ResponseWriter, *http.Request, int64)) func(http.Handler) http.Handler {
	if maxBytes == nil || onTooLarge == nil {
		panic("handler.MaxBodySizeStrictWith: nil cap getter or writer")
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			limit := maxBytes()
			if r.ContentLength > limit {
				onTooLarge(w, r, limit)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			next.ServeHTTP(w, r)
		})
	}
}

// byteCap renders a body cap the way the existing 413 messages spell it
// ("1 MB cap") without lying about caps that are not whole MB.
func byteCap(n int64) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KB", n>>10)
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}
