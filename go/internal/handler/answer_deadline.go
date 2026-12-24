package handler

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// A request that only reads ends when its answer can no longer be written.
//
// Every answer has a write deadline: http.Server.WriteTimeout (cmd/ctxd,
// newHTTPServer) after the request was read, unless the route moves it ahead
// while it works (query_keepalive.go, mcp_keepalive.go, the event streams, a
// chat answer). Once it has passed, nothing the handler writes reaches the
// client, and the client learns that only when the handler returns. Nothing
// ended the handler, though: a search on /mcp or on REST ran its statement to
// its end and held one of the pool's connections for as long.
//
// The deadline is the connection's own, never a number of this file: Logger
// starts from the server's WriteTimeout, and every SetWriteDeadline of a
// handler passes Logger's writer on its way to the connection and moves the
// end with it. A stream or a query that keeps its deadline ahead therefore
// never reaches it.
//
// Only a request that reads is bound: the REST routes mounted with
// EndsWithAnswer, the /api/manage actions whose row says reads, and the tools
// of /mcp with ReadOnlyHint. A request that writes or books runs on: cut off
// between its commit and its booking it would leave half of its work, and the
// client that got no answer finds the whole of it on its next read. For the
// same reason a bound request does two things on a context of their own: the
// record that it has read (store.RecordBlockReads, the row of a graph read),
// and what it builds for the requests after it (sharedbuild, the cold start of
// GET /api/status).

// errAnswerDeadline is the cause of a context that ended because its answer's
// write deadline passed.
var errAnswerDeadline = errors.New("the answer's write deadline passed")

// answerDeadline is the write deadline of one answer and the reads bound to
// it. Its timer runs only while there is one.
type answerDeadline struct {
	mu    sync.Mutex
	at    time.Time // zero: the answer has none
	timer *time.Timer
	reads map[*context.CancelCauseFunc]struct{}
	ended bool // it passed and ended a read
	over  bool // the handler returned: the connection may serve its next request
}

// serverWriteDeadline is the write deadline net/http has set for the answer
// to r: WriteTimeout after the request's header was read, which was just
// before start. Zero for a server without one, and outside a server.
func serverWriteDeadline(r *http.Request, start time.Time) time.Time {
	srv, _ := r.Context().Value(http.ServerContextKey).(*http.Server)
	if srv == nil || srv.WriteTimeout <= 0 {
		return time.Time{}
	}
	return start.Add(srv.WriteTimeout)
}

// EndsWithAnswer ends the context of a request that only reads once its
// answer can no longer be written. A route that writes, books or moves its
// own deadline is mounted without it.
func EndsWithAnswer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, unbind := withAnswerDeadline(r.Context())
		defer unbind()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// withAnswerDeadline returns ctx, ended as well when the write deadline of
// the answer it works for passes. unbind must run when the work is done.
// Outside Logger, and once its handler has returned, there is no deadline to
// follow, and ctx comes back as it is.
func withAnswerDeadline(ctx context.Context) (bound context.Context, unbind func()) {
	rw := loggedRequest(ctx)
	if rw == nil {
		return ctx, func() {}
	}
	d := &rw.deadline
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.over {
		return ctx, func() {}
	}
	bound, end := context.WithCancelCause(ctx)
	if d.reads == nil {
		d.reads = make(map[*context.CancelCauseFunc]struct{}, 1)
	}
	d.reads[&end] = struct{}{}
	rw.followDeadline()
	return bound, func() {
		d.mu.Lock()
		delete(d.reads, &end)
		if len(d.reads) == 0 && d.timer != nil {
			d.timer.Stop()
		}
		d.mu.Unlock()
		end(nil)
	}
}

// SetWriteDeadline moves the end of the answer with the connection's deadline
// (http.ResponseController finds it here before it unwraps to the
// connection). A deadline the connection did not take moves nothing.
func (rw *responseWriter) SetWriteDeadline(t time.Time) error {
	d := &rw.deadline
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := http.NewResponseController(rw.ResponseWriter).SetWriteDeadline(t); err != nil {
		return err
	}
	d.at = t
	rw.followDeadline()
	return nil
}

// followDeadline ends the bound reads if the deadline has passed, and
// otherwise sets the timer to it. It is the timer's function as well, so a
// timer that fires beside a move finds the moved deadline. Caller holds
// deadline.mu.
func (rw *responseWriter) followDeadline() {
	d := &rw.deadline
	if len(d.reads) == 0 {
		return
	}
	if d.at.IsZero() {
		if d.timer != nil {
			d.timer.Stop()
		}
		return
	}
	if left := time.Until(d.at); left > 0 {
		if d.timer == nil {
			d.timer = time.AfterFunc(left, func() {
				d.mu.Lock()
				defer d.mu.Unlock()
				rw.followDeadline()
			})
		} else {
			d.timer.Reset(left)
		}
		return
	}
	d.ended = true
	// Close the answer first: the connection's deadline runs on a timer of its
	// own, and one that comes a moment later would let out what a handler
	// answers when its read is cut off, a 200 with a part missing at worst.
	_ = http.NewResponseController(rw.ResponseWriter).SetWriteDeadline(d.at)
	// The server's own deadline ended this request, whatever its client does
	// from here on (clientGone).
	if rw.alive() {
		rw.serverDeadline.Store(true)
	}
	for end := range d.reads {
		(*end)(errAnswerDeadline)
	}
	clear(d.reads)
}

// leaveDeadline lets go of the connection when the handler has returned:
// from then on the connection's deadline is the next request's, and a read
// that is still bound, on a goroutine the handler left behind, must not close
// it. Such a read ends here, as net/http ends the request's context.
func (rw *responseWriter) leaveDeadline() {
	d := &rw.deadline
	d.mu.Lock()
	defer d.mu.Unlock()
	d.over = true
	if d.timer != nil {
		d.timer.Stop()
	}
	for end := range d.reads {
		(*end)(nil)
	}
	clear(d.reads)
}

// readEnded reports whether the answer's write deadline ended a read.
func (d *answerDeadline) readEnded() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ended
}

// endedByDeadline reports whether err is the cancellation of a read that the
// answer's write deadline ended. False for a request outside Logger.
func (rw *responseWriter) endedByDeadline(err error) bool {
	return rw != nil && errors.Is(err, context.Canceled) && rw.deadline.readEnded()
}
