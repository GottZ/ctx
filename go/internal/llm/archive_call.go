package llm

import (
	"context"
	"slices"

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
	// BlockIDs are the blocks whose text the inputs hold beyond the ones a
	// rendering shows (the call's BlockIDs and its variants'): a builder
	// whose budget pass can leave a block out of every rendering keeps it
	// in its inputs, so that they render the prompt again. The row names
	// them too, and a hard delete of one takes the row (#716). The llmlog
	// row stays the egress trace and does not name them.
	BlockIDs []string
}

// archiveCall puts the call context of one chain call into ctx while the
// call archive records, and returns its id for the llmlog row's
// metadata.call_id (the bridge from an archive row to it): a fresh id, the
// group of ctx, the prompt identity, a's inputs, nonces and scopes, the
// block ids with a's, the sensitivity the chain resolves at, the caller, and the
// request's owner (its home scope joins the scopes and anchors the call,
// callarchive.Call.Own). Off, or without a, it returns ctx as it is and
// costs one atomic load; ChainCall.Do and Synthesize call it only while the
// archive records, so a call site's cost when off is the small Archive value
// a ChainCall literal builds (a few dozen bytes; the synthesis and the rerank
// judge build theirs only while the archive records).
func archiveCall(ctx context.Context, a *Archive, pipeline string, prompt prompts.Identity,
	blockIDs []string, required backends.Sensitivity, apiKeyID string,
) (context.Context, string) {
	if a == nil || !callarchive.Enabled() {
		return ctx, ""
	}
	// A call made for a caller carries the caller's query or text: without
	// the request's owner it would name only the scopes of the blocks it
	// shows, and the caller's tenant would neither decide nor offboard the
	// row. No owner, no call context.
	if _, ok := callarchive.OwnerFrom(ctx); apiKeyID != "" && !ok {
		return ctx, ""
	}
	c := callarchive.NewCall(pipeline)
	c.Group = callarchive.GroupFrom(ctx)
	c.PromptID, c.PromptVersion, c.PromptVariant = prompt.ID, prompt.Version, prompt.Variant
	c.Inputs = callarchive.MarshalInputs(a.Inputs)
	c.Nonces = callarchive.SortedSet(a.Nonces...)
	c.Scopes = callarchive.SortedSet(a.Scopes...)
	c.BlockIDs = callarchive.SortedSet(append(slices.Clone(blockIDs), a.BlockIDs...)...)
	c.Sensitivity = string(required)
	c.Caller = apiKeyID
	c.Own(ctx)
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
