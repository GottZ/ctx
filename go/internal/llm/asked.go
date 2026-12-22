package llm

import (
	"errors"
	"net/http"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llmlog"
)

// What a failed call says about its prompt, for a pipeline that books what it
// asked: the guard's verdict counts its attempts by it, the distiller books
// the chunks a call had.

// ModelAsked reports whether a model may have got the call: an attempt
// that ended in an answer (ok), a timeout, a server fault (the server ran
// the request, the failover doctrine's own reading of a 500), or a lease the
// reaper ended past the call's own timeout and grace (reaped: the model had
// the call for longer than any answer may take, a timeout by another
// hand). A call the dispatcher preempted for interactive work is no attempt
// (issue #673): the prompt is not at fault, and on an instance that answers
// queries all the time it would be used up by load alone. A refused
// connection, an answer 401, 403, 404 or 400, a rate limit, a gateway error
// or a busy backend reached no model (review F2 of the C1–C6 wave: they
// counted, and nine days of a wrong key used a block up); nor did a row
// skipped for want of a model, a chain that came up empty (no backend the
// sensitivity admits) or an admission that refused the call: those record no
// attempt at all.
func ModelAsked(attempts []ChainAttempt) bool {
	for _, a := range attempts {
		if askedClasses[a.Class] {
			return true
		}
	}
	return false
}

// askedClasses are the attempt classes after which a model may have got the
// call (ModelAsked).
var askedClasses = map[string]bool{
	backends.ClassOK.String():          true,
	backends.ClassTimeout.String():     true,
	backends.ClassServerFault.String(): true,
	llmlog.AbortReaped:                 true,
}

// RequestRefused reports whether the call failed because of what it sent: an
// HTTP 400, 413 or 422, a malformed or too long request and the same on every
// retry. The failover class does not tell it apart from a misconfigured
// backend (bad_request covers 404 as well), so the status decides; the sealed
// error keeps it (SealedChatFunc). A refusal of the backend's own (401, 403,
// 404, a refused connection, 429) is none.
func RequestRefused(err error) bool {
	var se *httpx.StatusError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	}
	return false
}
