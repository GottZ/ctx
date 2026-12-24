package handler

import (
	"context"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The read tools end with their client (#195 for query, the others since).
//
// go-sdk v1.8.0 does not end a tool call when the client goes away. In
// stateless mode every POST gets a jsonrpc2 connection over the request
// context, and that connection hides the context's cancellation from the
// handlers (internal/jsonrpc2/conn.go, notDone); the deferred session.Close
// in serveStateless (mcp/streamable.go) then waits for them. A query whose
// client had disconnected ran retrieval, rerank and synthesis to the end, on
// the operator's backends and the tenant's quota, for an answer nobody
// received; a search ran its statement to the end and held one of the pool's
// connections for as long.
//
// The SDK's StreamableHTTPOptions.PropagateRequestCancellation is not the
// fix. It applies to protocol 2026-07-28 and later only, so a client on the
// default protocol keeps the hidden cancellation. And it applies to every
// handler at once, the write tools included: there a cancel between the
// committed upsert and its booking (mcpStoreHandler: store.UpsertBlock, then
// store.LogAccess) leaves a written block without the row the write rate
// limit counts.
//
// Values do pass the SDK, so the request context travels as one, and
// addMCPTool binds the call of every tool with ReadOnlyHint to it
// (withClientBound), and to the write deadline of its answer
// (answer_deadline.go). A tool without the hint is never bound: it runs to
// its end whether or not its client is still there, also in one batch with a
// read tool or with a notifications/cancelled that names it
// (withToolWriteLine). The REST routes always ended with their client this
// way.
//
// What the hint promises here: nothing the tool does on its context may
// leave a trace that a cancel could cut in half. The read record is therefore
// not on it: it is booked after the last read, on the writer's own context
// (store.RecordBlockReads), so a call that was cut off in a read books
// nothing. The hint does not say that a tool writes nothing: query has it and
// embeds pending blocks on its way, each vector whole or not at all, and notes
// a failed attempt on a context of its own. The tenant's config and block types are built for every caller that
// asks meanwhile, and that build does not end with one of them
// (config.Store, blocktype.Registry).

type mcpRequestContextKey struct{}

// withMCPRequestContext hands the HTTP request context to the tool handlers.
func withMCPRequestContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mcpRequestContextKey{}, r.Context())))
	})
}

// mcpRequestBoundContext returns ctx, canceled as well when the HTTP request
// that carries the call ends: net/http cancels it when it sees the client
// close the connection, and when the request is over. release must run when
// the call returns. Without a request context in ctx (a handler called
// directly) ctx comes back unchanged.
func mcpRequestBoundContext(ctx context.Context) (bound context.Context, release func()) {
	reqCtx, _ := ctx.Value(mcpRequestContextKey{}).(context.Context)
	if reqCtx == nil {
		return ctx, func() {}
	}
	bound, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(reqCtx, cancel)
	return bound, func() {
		stop()
		cancel()
	}
}

// withClientBound ends a read tool's call with its client, and once its
// answer can no longer be written.
func withClientBound[In any](h mcp.ToolHandlerFor[In, any]) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		ctx, release := mcpRequestBoundContext(ctx)
		defer release()
		ctx, unbind := withAnswerDeadline(ctx)
		defer unbind()
		return h(ctx, req, in)
	}
}
