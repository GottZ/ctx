package handler

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The server line of an MCP write tool (issue #453).
//
// A /mcp POST carries one tools/call (stateless Streamable HTTP, a JSON
// answer), and the request logger writes one "http request" line for it —
// status 200 whatever the tool did, since the SDK answers a tool's failure
// inside the JSON-RPC body. The write tools answered their outcome to the
// client only. Every call that reaches a tool without ReadOnlyHint now writes
// one line, "mcp tool write", at INFO when the tool returns: the tool, the
// block (or blob) it wrote or the number of items of a batch, the write's
// outcome, the call's duration, the request id that joins it to the request
// line, and client_gone=true when the client had left by then. Arguments,
// titles and content never go into it.
//
// "Client gone" is read from the request, not from the tool's context, whose
// end (mcp_cancel.go) does not say why it came. The line asks the request
// logger's record (responseWriter.clientGone), which
// travels in the context's values; the SDK's handler waits for the tool, so
// the record is still open when the line is written. A client that leaves
// after the tool returned and before the SDK wrote the answer is seen only
// by the request line (499).
//
// A call the SDK refuses before the tool runs — arguments that fail the
// schema, an unknown tool — reaches no tool and writes no tool line; nothing
// was written.

// toolWriteLineMsg is the message of the line.
const toolWriteLineMsg = "mcp tool write"

// writeNone is the outcome of a write tool call that wrote nothing: it was
// refused before its write, found nothing to change, or never reached it.
const writeNone = "none"

// toolWrite is the record of one write tool call: what the tool noted while
// it ran. Only the tool's own goroutine touches it.
type toolWrite struct {
	tool    string
	start   time.Time
	blockID string
	blobID  string
	count   int
	outcome string
	staged  bool
}

type toolWriteKey struct{}

// toolWriteOf returns the record of the write tool call ctx belongs to, nil
// outside one (a REST request, a tool handler called directly).
func toolWriteOf(ctx context.Context) *toolWrite {
	tw, _ := ctx.Value(toolWriteKey{}).(*toolWrite)
	return tw
}

// noteToolWrite records the end of the call's write: committed for a nil
// err, else what writeOutcome states — so err must come from a labeled
// bracket (pgxdb.Write with Stages). A no-op outside a write tool call, so a
// core both transports share notes for both.
func noteToolWrite(ctx context.Context, err error) {
	noteToolOutcome(ctx, err, writeOutcome)
}

// noteToolStatement is noteToolWrite for a write that is one statement
// outside a transaction bracket (statementOutcome).
func noteToolStatement(ctx context.Context, err error) {
	noteToolOutcome(ctx, err, statementOutcome)
}

// noteToolStaged records that the call's write is a staged card (a
// confirm_writes key): the block itself is untouched. err is the card's
// write, which runs in a labeled bracket (store.StagePendingWrite,
// stageWithIntent).
func noteToolStaged(ctx context.Context, err error) {
	tw := toolWriteOf(ctx)
	if tw == nil {
		return
	}
	tw.staged = true
	noteToolWrite(ctx, err)
}

func noteToolOutcome(ctx context.Context, err error, failed func(error) string) {
	tw := toolWriteOf(ctx)
	if tw == nil {
		return
	}
	if err == nil {
		tw.outcome = writeCommitted
		return
	}
	tw.outcome = failed(err)
}

// noteToolBlock names the block the call wrote or meant to write.
func noteToolBlock(ctx context.Context, id string) {
	if tw := toolWriteOf(ctx); tw != nil {
		tw.blockID = id
	}
}

// noteToolBlob names the blob the call wrote or meant to write.
func noteToolBlob(ctx context.Context, id string) {
	if tw := toolWriteOf(ctx); tw != nil {
		tw.blobID = id
	}
}

// noteToolCount names the number of items (blocks, ids) of a batch call.
func noteToolCount(ctx context.Context, n int) {
	if tw := toolWriteOf(ctx); tw != nil {
		tw.count = n
	}
}

// log writes the call's line.
func (tw *toolWrite) log(ctx context.Context) {
	outcome := tw.outcome
	if outcome == "" {
		outcome = writeNone
	}
	args := make([]any, 0, 16)
	args = append(args, "tool", tw.tool)
	if tw.blockID != "" {
		args = append(args, "block_id", tw.blockID)
	}
	if tw.blobID != "" {
		args = append(args, "blob_id", tw.blobID)
	}
	if tw.count > 0 {
		args = append(args, "count", tw.count)
	}
	args = append(args, "write_outcome", outcome)
	if tw.staged {
		args = append(args, "staged", true)
	}
	args = append(args, "duration_ms", time.Since(tw.start).Milliseconds(), "request_id", RequestIDFromContext(ctx))
	if rw := loggedRequest(ctx); rw != nil && rw.clientGone() {
		args = append(args, "client_gone", true)
	}
	slog.Info(toolWriteLineMsg, args...)
}

// addMCPTool registers a tool: mcp.AddTool, and for a tool without
// ReadOnlyHint the call ends with its client and writes its server line
// (withToolWriteLine), while the call of a tool with it ends with its client
// and with its answer (withClientBound). Every tool of the
// server is registered through it, so a new write tool gets its line and a
// new read tool its end from its annotations, and every tool refuses a NUL in
// its arguments (withNULRefusal).
func addMCPTool[In any](server *mcp.Server, t *mcp.Tool, h mcp.ToolHandlerFor[In, any]) {
	h = withNULRefusal(t.Name, h)
	if t.Annotations != nil && t.Annotations.ReadOnlyHint {
		h = withClientBound(h)
	} else {
		h = withToolWriteLine(t.Name, h)
	}
	mcp.AddTool(server, t, h)
}

// withToolWriteLine wraps a write tool's handler with its line, on a context
// that ends with the call's client and with nothing else, as the request
// context of the same write over REST does: a write that waits behind a lock,
// or for a database that has stopped answering, is given up with its client
// and gives its connection back. What a tool does once its write is committed
// must not be on that context: it runs on followUpContext, as REST runs it.
// The line is written when the handler returns — also when it panics (the
// deferred line runs while the panic unwinds to mcpRecover), with what the
// tool noted up to then.
//
// The cancellation of the SDK stays outside. It reaches a running call on two
// occasions, on /mcp both within one JSON-RPC batch only, since every POST is
// a connection of its own: a notifications/cancelled that names the call, which
// no REST route knows, and the first answer that cannot be written, which comes
// after the client has left.
func withToolWriteLine[In any](name string, h mcp.ToolHandlerFor[In, any]) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		tw := &toolWrite{tool: name, start: time.Now()}
		ctx, release := mcpRequestBoundContext(context.WithValue(context.WithoutCancel(ctx), toolWriteKey{}, tw))
		defer release()
		defer tw.log(ctx)
		return h(ctx, req, in)
	}
}

// statementOutcome states the outcome of a failed write whose commit is not
// recognisable (writeOutcome needs a labeled bracket): one statement outside
// a transaction (it commits on its own), or a bracket without a commit label
// (the issue writes). Rolled back when the database answered with an error
// of severity ERROR other than a query cancel (a statement or the COMMIT
// refused —
// pgx.ErrTxCommitRollback for a transaction that had failed), the statement
// found no row to write, no connection was made (pgconn.ConnectError, also
// when the server refused it with a FATAL), or nothing left
// (pgconn.SafeToRetry); unknown otherwise — it was sent and its answer never
// came, or came and could not be read, and the database may have committed
// it. What cannot be told apart from that stays unknown, the safe side: a
// context that ended before the pool handed out a connection (pgx reports
// the bare cancellation), a closed pool, an error of the caller's own between
// two statements of an unlabeled bracket, pgconn.ErrConnClosed — pgx's
// answer for a COMMIT whose connection broke while it waited (writeOutcome),
// which it marks safe to retry — and an error that says nothing about a
// commit (commitAmbiguous: the session ended, or a query cancel, 57014): it
// may follow an implicit or unlabeled commit that landed, and from here it
// reads the same as one that cut a statement off (a statement_timeout's
// 57014 included).
func statementOutcome(err error) string {
	if errors.Is(err, pgconn.ErrConnClosed) {
		return writeUnknown
	}
	var (
		pgErr      *pgconn.PgError
		connectErr *pgconn.ConnectError
	)
	switch {
	case errors.As(err, &connectErr):
		// Before the PgError: a connection the server refused carries its
		// FATAL inside, and nothing was sent on it.
		return writeRolledBack
	case errors.As(err, &pgErr):
		if commitAmbiguous(pgErr) {
			return writeUnknown
		}
		return writeRolledBack
	case errors.Is(err, pgx.ErrNoRows), errors.Is(err, pgx.ErrTxCommitRollback), pgconn.SafeToRetry(err):
		return writeRolledBack
	}
	return writeUnknown
}
