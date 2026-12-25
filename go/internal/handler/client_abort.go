package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// StatusClientClosedRequest is the status the request log gives a request
// whose client closed the connection before the handler was done (issue
// #417) — nginx's 499 for the same case. It is a log status only: nothing
// reaches a client that is gone, and no handler writes it.
const StatusClientClosedRequest = 499

// requestLogKey carries Logger's *responseWriter through the request context,
// so a handler's error line can ask whether the request's client is gone.
type requestLogKey struct{}

// loggedRequest returns Logger's record of the request ctx belongs to, nil
// for a context that never passed Logger.
func loggedRequest(ctx context.Context) *responseWriter {
	if ctx == nil {
		return nil
	}
	rw, _ := ctx.Value(requestLogKey{}).(*responseWriter)
	return rw
}

// loggedResponse walks a handler's writer chain down to Logger's record, for
// the writers that have no context at hand (writeJSON and the store-error
// writers). The /api/query keepalive does not unwrap — it guards the writer
// under it with its lock, which an Unwrap caller would pass — so the walk
// steps through it by name (issue #453); w never changes after
// armQueryKeepalive. Any other writer in between that does not unwrap ends
// the walk with nil.
func loggedResponse(w http.ResponseWriter) *responseWriter {
	for w != nil {
		switch u := w.(type) {
		case *responseWriter:
			return u
		case interface{ Unwrap() http.ResponseWriter }:
			w = u.Unwrap()
		case *queryKeepalive:
			w = u.w
		default:
			return nil
		}
	}
	return nil
}

// clientGaveUp is the one rule (issue #417): a failure is the client's
// leaving, not a server fault, when the request's own context ended because
// its client went away (responseWriter.clientGone) AND the failure is that
// cancellation (it wraps context.Canceled). Anything else — a failure that
// is no cancellation, a deadline, a cancellation while the client still
// waits, a request outside Logger — stays a fault.
func clientGaveUp(rw *responseWriter, err error) bool {
	return rw != nil && err != nil && errors.Is(err, context.Canceled) && rw.clientGone()
}

// logRequestError writes a handler's error line for a failure of a call that
// ran on ctx; it takes slog.Error's arguments and writes the record
// slog.Error(msg, args...) writes — at ERROR — unless the client gave up
// (clientGaveUp) on the failure named by the "error" argument and ctx itself
// ended with the request: then the same record at INFO with client_gone=true.
// A line without an "error" argument stays ERROR, and so does the failure of
// a call on a context detached from the request (context.WithoutCancel): it
// never ends with the request.
func logRequestError(ctx context.Context, msg string, args ...any) {
	rw, err := loggedRequest(ctx), errorArg(args)
	logFailure(ctx != nil && ctx.Err() != nil && clientGaveUp(rw, err), rw, err, msg, args)
}

// logResponseError is logRequestError for a writer that has the response but
// no context: the request is found through w's chain.
func logResponseError(w http.ResponseWriter, msg string, args ...any) {
	rw, err := loggedResponse(w), errorArg(args)
	logFailure(clientGaveUp(rw, err), rw, err, msg, args)
}

// logEncodeError writes the line of a response body that could not be
// written: ERROR, unless the client is gone and the failure is the write to
// it — a JSON marshal error, or a body the response may not carry, is a
// server fault whatever the client does.
func logEncodeError(w http.ResponseWriter, msg string, args ...any) {
	var (
		unsupportedValue *json.UnsupportedValueError
		unsupportedType  *json.UnsupportedTypeError
		marshaler        *json.MarshalerError
	)
	err := errorArg(args)
	serverFault := errors.As(err, &unsupportedValue) || errors.As(err, &unsupportedType) || errors.As(err, &marshaler) ||
		errors.Is(err, http.ErrBodyNotAllowed) || errors.Is(err, http.ErrHijacked) || errors.Is(err, http.ErrContentLength)
	rw := loggedResponse(w)
	logFailure(err != nil && !serverFault && rw != nil && rw.clientGone(), rw, err, msg, args)
}

// errorArg returns the error value of the "error" key in slog-style
// arguments (key-value pairs or slog.Attr), nil when there is none.
func errorArg(args []any) error {
	for i := 0; i < len(args); i++ {
		switch a := args[i].(type) {
		case slog.Attr:
			if a.Key == "error" {
				if e, ok := a.Value.Any().(error); ok {
					return e
				}
			}
		case string:
			if i+1 >= len(args) {
				return nil
			}
			if a == "error" {
				if e, ok := args[i+1].(error); ok {
					return e
				}
			}
			i++
		}
	}
	return nil
}

// logFailure writes the line: ERROR, with answer_deadline=true when the
// answer's write deadline ended the read (endedByDeadline), or — the client
// gave up (gone, which
// every caller decides on a non-nil rw) — the
// same record at INFO with client_gone=true and the request's duration so far
// (issue #453), at WARN with waited_for when the request waited for a
// database connection or an admission when its client went away: the server
// had no slot ready for it. A failure that is an abandoned admission wait
// marks the request for its 499 line as well.
func logFailure(gone bool, rw *responseWriter, err error, msg string, args []any) {
	if !gone {
		if rw.endedByDeadline(err) {
			args = append(append(make([]any, 0, len(args)+2), args...), "answer_deadline", true)
		}
		slog.Error(msg, args...)
		return
	}
	out := append(append(make([]any, 0, len(args)+6), args...), "client_gone", true)
	markAbandonedWait(rw, err)
	out = append(out, "duration_ms", time.Since(rw.start).Milliseconds())
	if w := rw.waitedFor(); w != "" {
		slog.Warn(msg, append(out, "waited_for", w)...)
		return
	}
	slog.Info(msg, out...)
}

// followUpTimeout bounds the follow-up of a committed write that no answer
// depends on (the type classification after an upsert, issue #453): it runs
// detached from the client, so a client that leaves after the commit no
// longer cancels it, and this bound keeps it inside the HTTP drain of a
// shutdown (ctxd's shutdownHTTPTimeout, 15 s) — http.Server.Shutdown waits
// for the handler that runs it, and the pool closes after that. The same
// 10 s bound the handlers' detached write-log and temporal goroutines carry.
const followUpTimeout = 10 * time.Second

// followUpContext is ctx detached from the request's cancellation, with its
// values (request id, credentials, the tenant's settings) and
// followUpTimeout: the context of a committed write's follow-up. A failure
// on it is never a client abort (logRequestError keeps it ERROR).
func followUpContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), followUpTimeout)
}

// markAbandonedWait marks the request rw records as having waited for an
// admission when err is an admission wait abandoned on the request's own
// cancellation (dispatch.AbandonedWait, the request context ended): for the
// request's 499 line and the /v1 access line, which a route that answers a
// gone client with nothing (V1Admission.WriteAdmissionError) writes without
// a handler line of its own.
func markAbandonedWait(rw *responseWriter, err error) {
	if rw == nil || (rw.reqCtx != nil && rw.reqCtx.Err() == nil) || !dispatch.AbandonedWait(err) {
		return
	}
	rw.waited.CompareAndSwap(waitNone, waitAdmission)
}

// Write outcomes a failed write states in its line (issue #417): the client
// of a cancelled write does not learn what happened, the operator reads it.
const (
	writeRolledBack = "rolled_back" // the transaction ended without a commit
	writeCommitted  = "committed"   // the write committed; a later step failed
	// writeUnknown: the COMMIT was sent and its answer never arrived (the
	// request was cancelled or the connection broke during it), or the
	// answer says nothing about it (commitAmbiguous: the server ended the
	// session or cancelled the query while it committed) — the database may
	// have committed the transaction.
	writeUnknown = "unknown"
)

// writeOutcome states the outcome of a failed write bracket (pgxdb.Write,
// WriteOpts) whose Stages name the commit: unknown when the COMMIT was sent
// and its answer never came back (no PostgreSQL error answer, not the
// rollback answer pgx reports as ErrTxCommitRollback, not refused before
// sending — pgconn.SafeToRetry) or came back as an error that says nothing
// about the COMMIT (commitAmbiguous), rolled back for everything else (a
// statement inside the transaction failed — a cancel or timeout there too —,
// the database refused or rolled back the commit with another ERROR, or the
// commit never left). For an unlabeled bracket the commit is
// not recognisable and the answer would claim too much — use it only on
// labeled ones.
//
// A COMMIT whose connection broke while it waited for the answer is unknown
// too, although pgx says it was never sent: pgx v5 reports that break as
// pgconn.ErrConnClosed, the lock error of a call on a connection it had
// already closed, marked safe to retry (its MultiResultReader drops the read
// error, issue #483). The two cannot be told apart, so it stays unknown.
func writeOutcome(err error) string {
	if !pgxdb.FailedAtCommit(err) {
		return writeRolledBack
	}
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgconn.ErrConnClosed):
		return writeUnknown
	case errors.As(err, &pgErr):
		if commitAmbiguous(pgErr) {
			return writeUnknown
		}
		return writeRolledBack
	case errors.Is(err, pgx.ErrTxCommitRollback), pgconn.SafeToRetry(err):
		return writeRolledBack
	}
	return writeUnknown
}

// commitAmbiguous reports whether pgErr says nothing about a COMMIT it
// answers (issue #483): an error that ended the session (sessionEnded), or a
// query cancel (SQLSTATE 57014) — PostgreSQL holds a cancel
// (pg_cancel_backend) while it commits as it holds a terminate, and with a
// duration log reports it after the COMMIT's CommandComplete, as ERROR 57014
// for a transaction that committed. statement_timeout raises 57014 as well,
// and it too can follow a commit (issue #505, executed on PostgreSQL 18.6):
// disable_statement_timeout skips a timer that already fired, so a timeout
// that fired after the statement's last interrupt check is reported after
// the commit of a single statement, or as the answer to the bracket's
// COMMIT, which then never ran — only the localized message tells it from a
// cancel, and not even that for a timer that fires inside
// disable_statement_timeout: disable_timeout clears its indicator, and the
// held error reads as a cancel by user request (issue #632, PostgreSQL 18.6).
// ctx sets statement_timeout on read paths only. lock_timeout's 55P03
// can follow a commit the same way (issue #519, executed on PostgreSQL 18.6):
// ProcSleep keeps the lock timeout's indicator when it disarms the timer
// after the grant, and the waits at the commit — PreCommit_Notify's lock,
// which every transaction takes that ran one of ctx's NOTIFY triggers, and a
// deferred constraint's check — come before HOLD_INTERRUPTS with no
// interrupt check after them, so a timer that fired at the grant is reported
// after the commit record (15 of 8,000 runs at the edge); its fields are
// those of a 55P03 that cut the wait before the grant. ctx sets lock_timeout
// itself only on its migration and cutover paths; a role's or database's
// lock_timeout reaches every write.
func commitAmbiguous(pgErr *pgconn.PgError) bool {
	return sessionEnded(pgErr) || pgErr.Code == "57014" || pgErr.Code == "55P03"
}

// sessionEnded reports whether pgErr ends the session — severity FATAL or
// PANIC — rather than one statement (ERROR). Such an error says nothing about
// a COMMIT it answers (issue #483): PostgreSQL holds interrupts while it
// commits, so a backend terminated in that window (pg_terminate_backend, a
// fast shutdown) writes its commit record first and sends the FATAL at its
// next interrupt check, which with a duration log (log_min_duration_statement
// or log_duration) comes after the COMMIT's CommandComplete — pgx returns the
// FATAL for a transaction that committed. The unlocalized severity decides
// (the localized one follows lc_messages); a server that sends none leaves
// the localized one.
func sessionEnded(pgErr *pgconn.PgError) bool {
	sev := pgErr.SeverityUnlocalized
	if sev == "" {
		sev = pgErr.Severity
	}
	return strings.EqualFold(sev, "FATAL") || strings.EqualFold(sev, "PANIC")
}
