package oai

import (
	"context"
	"sync"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/llmlog"
)

// The call archive's backend side of a /v1 request (#680 layer 4, issue
// #677's archive): every wire call the gateway makes for a request of a
// consumer that records its requests (record_bodies) is a row of
// context_call_archive — what ctx sent the backend (the row's model, its
// sampling defaults and extra_body, the reasoning overlay, the frame) and
// what the backend answered, byte for byte, as the tap in
// httpx.DoRetryOnce copies them. The consumer's recording (record.go) holds
// the client side of the same request; this side changes nothing of it.
//
//   - One call per request, built at its first wire call and shared by every
//     later one (a failover's attempt, an embedding's or a rerank's next
//     block): one call id — stamped on the request's llmlog row as
//     metadata.call_id, also on the row the shutdown's forced settle writes
//     (registerForcedRow) — and the request's id, which is its recording's
//     id (adoptRecording), as the group: group_id names the
//     context_llm_recordings row of the client side.
//   - Each wire call is one attempt: the row it went to, its place in the
//     request (attempt = n − 1 for the server-side request id <id>-a<n>
//     the wire carries; a chat attempt that failed before its wire call —
//     its body refused, its run ended — keeps its number and leaves no
//     row), the row's model and what decoding the answer into the client's
//     needs and the wire does not carry (decode).
//   - A consumer that does not record gets no call context: its refusal in
//     its place (callarchive.RefusedConsumer, skipped_consumer). The writer
//     reads the switch again at each insert, under the consumer's archive
//     gate (callarchive.Call.Consumer): switching it off during a request
//     leaves no row after the switch.
//   - The row's scopes are the consumer's: its tenant scope, or every scope
//     of its tenant for a consumer without one — read at the insert.
//
// Off (archive.record false) a request pays callarchive.Enabled's check at its
// first wire call and an uncontended lock per wire call and at its row; a
// consumer that does not record pays its site's few values once and a
// refusal value on each wire call's context.

// requestArchive is the call archive's call of one request's backend side,
// built once (archiveCall). A request's wire calls run one after the other
// on its walk (the chat attempts, the blocks of an embeddings or a rerank
// request), and the route writes its llmlog row after the walk. mu is for
// the one reader on another goroutine: the shutdown's forced settle, whose
// writer reads the call id while the handler may still run (registerForcedRow).
type requestArchive struct {
	mu    sync.Mutex // held while the call is built or its id read; never across a wire call
	built bool
	call  *callarchive.Call
	why   callarchive.Refusal
}

// archiveSite is a route's request as its backend side's call site
// (archiveCall): the pipeline, the group (the request's id, its
// recording's) and what callarchive.WithSite takes.
type archiveSite interface {
	archiveSite() (pipeline, group string, s callarchive.Site)
	// archiveDecode is the decode of the wire call on row b over the
	// request's inputs [lo, hi) (an embedding's or a rerank's block; 0, 0
	// for a chat attempt), asked only for a call the archive admitted.
	archiveDecode(b *backends.Backend, lo, hi int) map[string]any
}

// archiveCall returns rc carrying the call context of the request's backend
// side and the attempt context of the request's wire call n (0-based) on row
// b to model over the request's inputs [lo, hi): the call is built at the
// first wire call from site and is the same for every later one. rc is the wire call's own context — a lease's, which never saw
// the request's — so the call goes onto it here, at the wire. Without a
// call (recording off, a consumer that does not record, a refusal of the
// archive) rc carries the refusal or nothing.
func archiveCall(rc context.Context, a *requestArchive, site archiveSite,
	b *backends.Backend, model string, n, lo, hi int) context.Context {
	a.mu.Lock()
	if !a.built {
		a.built = true
		if callarchive.Enabled() {
			pipeline, group, s := site.archiveSite()
			ctx, _ := callarchive.WithSite(callarchive.WithGroup(context.Background(), group), pipeline, s)
			a.call, a.why = callarchive.CallFrom(ctx), callarchive.RefusalFrom(ctx)
		}
	}
	call, why := a.call, a.why
	a.mu.Unlock()
	if call == nil {
		return callarchive.WithRefusal(rc, why)
	}
	return callarchive.WithAttempt(callarchive.WithCall(rc, call), &callarchive.Attempt{
		Backend: b.Name, Index: n, ProviderClass: b.ProviderClass, Model: model, Decode: site.archiveDecode(b, lo, hi),
	})
}

// callID is the request's archive call id, "" for none (the llmlog row's
// metadata.call_id).
func (a *requestArchive) callID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.call == nil {
		return ""
	}
	return a.call.ID
}

// stampCallID puts the request's archive call id on its llmlog row: the
// bridge from the archive's rows to it. Without a call the row stays as it
// is.
func (a *requestArchive) stampCallID(e *llmlog.Entry) {
	id := a.callID()
	if id == "" {
		return
	}
	if e.Metadata == nil {
		e.Metadata = map[string]any{}
	}
	e.Metadata["call_id"] = id
}

// archiveConsumer is the request's consumer as the archive needs it: its
// id, tenant and tenant scope as the door read them, and whether it records
// its requests — the recording stage opened a recording for it (rr not
// nil), which it does for exactly the consumers with record_bodies.
func archiveConsumer(ca *auth.ConsumerAuth, rr *requestRecording) *callarchive.Consumer {
	if ca == nil {
		return &callarchive.Consumer{}
	}
	return &callarchive.Consumer{ID: ca.ConsumerID, Tenant: ca.TenantID, Scope: ca.TenantScope, Records: rr != nil}
}

// gatewaySite is the Site of a request's backend side: the consumer — also
// the caller of the archive's per-caller row limit —, the sensitivity the
// chain was resolved at and the builder's inputs.
func gatewaySite(ca *auth.ConsumerAuth, rr *requestRecording, required backends.Sensitivity, inputs any) callarchive.Site {
	k := archiveConsumer(ca, rr)
	return callarchive.Site{Sensitivity: string(required), Caller: k.ID, Inputs: inputs, Consumer: k}
}

// chatArchiveInputs are the inputs llm.BuildUpstreamBody renders a chat
// attempt's body from besides the row and the client's values: the
// client's keys and messages are the recording's request body (group_id),
// parsed again, and are not copied here a second time.
type chatArchiveInputs struct {
	Role         string `json:"role"`
	Stream       bool   `json:"stream"`
	MaxTokens    int    `json:"max_tokens"`
	ReasoningOff bool   `json:"reasoning_off"`
	Thinking     string `json:"thinking,omitempty"`
}

// viewName is the name of a reasoning view in a row's decode.
func viewName(v reasoningView) string {
	switch v {
	case reasoningStrip:
		return "strip"
	case reasoningNormal:
		return "normal"
	case reasoningExcluded:
		return "excluded"
	}
	return "verbatim"
}

// archiveSite: a chat request's backend side is a call of gateway-chat, its
// inputs the walk's spec without the client's keys and messages.
func (c *chatCall) archiveSite() (string, string, callarchive.Site) {
	in := chatArchiveInputs{Role: c.spec.Role, Stream: c.spec.Stream, MaxTokens: c.spec.MaxTokens,
		ReasoningOff: c.spec.ReasoningOff, Thinking: c.spec.Thinking}
	return llmlog.PipelineGatewayChat, c.id, gatewaySite(c.ca, c.recording, c.required, in)
}

// archiveDecode: what the route reads the backend's answer with besides
// its bytes — the request's reasoning view (what of the trace the client
// gets) and, for a stream, whether the client asked for the usage chunk.
func (c *chatCall) archiveDecode(_ *backends.Backend, _, _ int) map[string]any {
	d := map[string]any{"reasoning_view": viewName(c.view)}
	if c.spec.Stream {
		d["include_usage"] = c.req.includeUsage
	}
	return d
}

// archiveSite: an embeddings request's backend side is a call of
// gateway-embeddings. Its texts are the recording's input list (group_id);
// each block's range is in its attempt's decode.
func (c *embedCall) archiveSite() (string, string, callarchive.Site) {
	return llmlog.PipelineGatewayEmbeddings, c.id, gatewaySite(c.ca, c.recording, c.required, nil)
}

// archiveDecode: the block's inputs [lo, hi) — where its vectors go in the
// answer — and the client's dimensions and encoding the answer is written
// in.
func (c *embedCall) archiveDecode(_ *backends.Backend, lo, hi int) map[string]any {
	return map[string]any{"block": [2]int{lo, hi}, "dimensions": c.req.dims, "base64": c.req.base64}
}

// archiveSite: a rerank request's backend side is a call of gateway-rerank.
// Its query and documents are the recording's (group_id), cut as the
// request body shows; each block's range is in its attempt's decode.
func (c *rerankCall) archiveSite() (string, string, callarchive.Site) {
	return llmlog.PipelineGatewayRerank, c.id, gatewaySite(c.ca, c.recording, c.required, nil)
}

// archiveDecode: the block's documents [lo, hi) — the indexes its scores
// answer for — and the row's score domain the scores are read in.
func (c *rerankCall) archiveDecode(b *backends.Backend, lo, hi int) map[string]any {
	return map[string]any{"block": [2]int{lo, hi}, "score_domain": b.ScoreDomain()}
}
