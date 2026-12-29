package events

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/guard"
)

// channelVerdictStart carries the start of a guard verdict pass to every ctxd
// of the store (issue #691, point 4). Each of them runs its own scheduler, and
// guard-stats of one answered for its own passes alone. The payload is the
// start in RFC 3339, from the database's clock, which they share. It is a
// notification and not a row: what it serves is one line of guard-stats, a
// lost one is made good by the next pass, and a ctxd of a release before it
// neither sends nor hears it.
const channelVerdictStart = "ctx_guard_verdict_start"

// announceVerdictPass tells the other ctxd processes that a pass starts. The
// pass does not depend on it: a failure is a log line.
func (s *Scheduler) announceVerdictPass(ctx context.Context) {
	if _, err := s.pool.Exec(ctx, `SELECT pg_notify($1, to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'))`, channelVerdictStart); err != nil && ctx.Err() == nil {
		slog.Warn("scheduler: guard verdict pass not announced to the other instances", "error", err)
	}
}

// VerdictPassHandler books the passes the ctxd processes of the store
// announce, this one's own among them (guard.NoteVerdictPassHeard). Nothing is
// made up for after a reconnect: the next pass says it.
type VerdictPassHandler struct{}

// HandleNotification is called by pgxlisten for each announced pass.
func (VerdictPassHandler) HandleNotification(_ context.Context, n *pgconn.Notification, _ *pgx.Conn) error {
	at, err := time.Parse(time.RFC3339Nano, n.Payload)
	if err != nil {
		slog.Warn("listener: a guard verdict pass announced without a readable time", "error", err)
		return nil
	}
	guard.NoteVerdictPassHeard(at)
	return nil
}
