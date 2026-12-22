package main

import (
	"context"
	"log/slog"
	"strings"
)

// idleBytesPrefix begins the one line of Go's HTTP client that quotes bytes
// of a peer (net/http's transport, readLoopPeekFailLocked): what a backend
// sent on a kept-alive connection after its answer had ended, whole and
// unasked for. It comes through the log package, which slog.SetDefault routes
// into the daemon's handler; ctx has no hand in the call itself.
const idleBytesPrefix = "Unsolicited response received on idle HTTP channel starting with "

// idleBytesHandler is the daemon's log handler without those bytes: a backend
// that writes past its answer can quote what it was sent, and no log line
// carries a prompt that way (issue #574). The event itself stays — a backend
// that does this breaks HTTP framing — with the error the transport names.
type idleBytesHandler struct{ slog.Handler }

func (h idleBytesHandler) Handle(ctx context.Context, r slog.Record) error {
	if rest, ok := strings.CutPrefix(r.Message, idleBytesPrefix); ok {
		reason := ""
		if i := strings.LastIndex(rest, `"; err=`); i >= 0 {
			reason = rest[i+1:]
		}
		r.Message = idleBytesPrefix + "[withheld]" + reason
	}
	return h.Handler.Handle(ctx, r)
}

func (h idleBytesHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return idleBytesHandler{h.Handler.WithAttrs(as)}
}

func (h idleBytesHandler) WithGroup(name string) slog.Handler {
	return idleBytesHandler{h.Handler.WithGroup(name)}
}
