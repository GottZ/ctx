package llm

import (
	"context"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/prompts"
)

// Archive is what a chain call site hands the call archive (issues #677,
// #680) beyond what its call carries already — the pipeline, the prompt
// identity, the block ids, the sensitivity and the caller: the prompt
// builder's inputs, the nonces the build drew, and the scopes of every
// block whose text or title the prompt shows. The caller's home scope and
// tenant come from the request (callarchive.WithOwner). A call without an
// Archive records nothing (the recorder counts it as skipped_no_context);
// the call-site census in internal/callarchive holds every chain call site
// to one, or to an exemption with its reason.
type Archive struct {
	// Inputs are the builder's inputs in the form a later build of the
	// builder renders the same prompt from (the package's pure builder
	// takes them); marshalled only while the archive records.
	Inputs any
	// Nonces are the promptguard nonces the build drew; none for a builder
	// without one.
	Nonces []string
	// Scopes are the scopes of every block whose text or title the prompt
	// shows.
	Scopes []string
	// BlockIDs, when not nil, are the blocks the archive row names in place
	// of the call's BlockIDs and its variants' (the llmlog row's): every
	// block whose text or title the prompt or the inputs hold, no more. A
	// call site sets it where the llmlog row's list is another one: the
	// distill call keeps its whole group in its inputs, also the items its
	// budget pass leaves out of every rendering; the cluster label's llmlog
	// row names the topic's whole core (ctx-armcost joins on it), its prompt
	// at most PromptMaxTitles of it (#716). A hard delete of a named block
	// takes the row.
	BlockIDs []string
	// Consumer, when not nil, is the /v1 consumer whose content the prompt
	// carries (the translation of a recording, #680 layer 4): the consumer,
	// not the request's owner, anchors the call and names its scopes
	// (callarchive.Call.Consumer), and a consumer that does not record its
	// requests gets no call context — its refusal in its place.
	Consumer *callarchive.Consumer
}

// archiveCall puts the call context of one chain call into ctx while the
// call archive records, and returns its id for the llmlog row's
// metadata.call_id (the bridge from an archive row to it): a fresh id, the
// group of ctx, the prompt identity, a's inputs, nonces and scopes, the
// block ids (a's when it names them), the sensitivity the chain resolves at,
// the caller, and the
// request's owner (its home scope joins the scopes and anchors the call,
// callarchive.Call.Own). A call the recorder would refuse gets its refusal in
// place of a call context, and no id. Off, or without a, it returns ctx as it is and
// costs callarchive.Enabled's check; ChainCall.Do and Synthesize call it only while the
// archive records, so a call site's cost when off is the small Archive value
// a ChainCall literal builds (a few dozen bytes; the synthesis and the rerank
// judge build theirs only while the archive records).
func archiveCall(ctx context.Context, a *Archive, pipeline string, prompt prompts.Identity,
	blockIDs []string, required backends.Sensitivity, apiKeyID string,
) (context.Context, string) {
	if a == nil || !callarchive.Enabled() {
		return ctx, ""
	}
	if k := a.Consumer; k != nil && (!k.Records || k.ID == "") {
		return callarchive.WithRefusal(ctx, callarchive.RefusedConsumer), ""
	}
	// A call made for a caller carries the caller's query or text: without
	// the request's owner it would name only the scopes of the blocks it
	// shows, and the caller's tenant would neither decide nor offboard the
	// row. No owner, no call context. A call for a consumer carries that
	// consumer's content, and the consumer anchors it.
	if _, ok := callarchive.OwnerFrom(ctx); apiKeyID != "" && !ok && a.Consumer == nil {
		return ctx, ""
	}
	c := callarchive.NewCall(pipeline)
	c.Group = callarchive.GroupFrom(ctx)
	c.PromptID, c.PromptVersion, c.PromptVariant = prompt.ID, prompt.Version, prompt.Variant
	c.Nonces = callarchive.SortedSet(a.Nonces...)
	c.Scopes = callarchive.SortedSet(a.Scopes...)
	if a.BlockIDs != nil {
		blockIDs = a.BlockIDs
	}
	c.BlockIDs = callarchive.SortedSet(blockIDs...)
	c.Sensitivity = string(required)
	c.Caller = apiKeyID
	if a.Consumer != nil {
		c.ForConsumer(*a.Consumer)
	} else {
		c.Own(ctx)
	}
	// The recorder's admission before the inputs are marshalled: a call it
	// refuses (a tenant that does not record, a level above the ceiling, a
	// full budget) copies nothing and counts under its reason (#698 point F).
	if why := c.Refused(); why != 0 {
		return callarchive.WithRefusal(ctx, why), ""
	}
	c.Inputs = callarchive.MarshalInputs(a.Inputs)
	return callarchive.WithCall(ctx, c), c.ID
}

// stampCallID puts the archive's call id on the llmlog row (none: the row
// stays as it is).
func stampCallID(entry *llmlog.Entry, id string) {
	if id == "" {
		return
	}
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	entry.Metadata["call_id"] = id
}

// variantBlockIDs are the block ids of every rendering a call may send: its
// own and every variant's that carries ids of its own (PromptVariants.
// BlockIDs). The archive's call holds them all, whichever rendering an
// attempt sends: a hard delete of any block a rendering shows takes the
// row.
func variantBlockIDs(body []string, v *PromptVariants) []string {
	if v == nil || len(v.BlockIDs) == 0 {
		return body
	}
	out := append([]string(nil), body...)
	for _, ids := range v.BlockIDs {
		out = append(out, ids...)
	}
	return out
}

// StreamAttempt puts the attempt context of one stream attempt into ctx
// while ctx carries a call context (callarchive.WithCall): the row the
// attempt goes to, its place in the caller's walk and the decode options of
// its stream (whether a reasoning trace may stand in for the answer, the
// thinking stage, the output limit, the caller). The chat harness walks its
// own chain (it fails over only before the first byte reached the client)
// and sets it per attempt, as ChatChainVia does for a chain call. Without a
// call context ctx is returned as it is.
func StreamAttempt(ctx context.Context, b backends.Backend, index int, model string, opts Options) context.Context {
	if callarchive.CallFrom(ctx) == nil {
		return ctx
	}
	return callarchive.WithAttempt(ctx, &callarchive.Attempt{
		Backend: b.Name, Index: index, ProviderClass: b.ProviderClass, Model: model,
		Decode: opts.archiveDecode(""),
	})
}
