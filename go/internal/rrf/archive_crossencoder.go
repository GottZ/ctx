package rrf

import (
	"context"
	"encoding/json"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
)

// crossEncoderInputs are the inputs of buildCrossEncoderDocs and the rerank
// body that the call archive keeps (#680 layer 3): the query and each
// document as the builder reads it — the title and the whole content, which
// the builder cuts at ContentLimit runes — with its id and scope for the
// reader.
type crossEncoderInputs struct {
	Query        string            `json:"query"`
	ContentLimit int               `json:"content_limit"`
	Docs         []crossEncoderDoc `json:"docs"`
}

type crossEncoderDoc struct {
	ID      string `json:"id"`
	Scope   string `json:"scope"`
	Title   string `json:"title"`
	Content string `json:"content"`
}

// crossEncoderView is the call's crossEncoderInputs before they are read:
// the query and the documents as the call holds them. The archive marshals
// it only for a call it admits (callarchive.WithSite), so a call it refuses
// copies and marshals nothing of its documents.
type crossEncoderView struct {
	query string
	docs  []SearchResult
}

// MarshalJSON is the JSON of the view's crossEncoderInputs.
func (v crossEncoderView) MarshalJSON() ([]byte, error) {
	in := crossEncoderInputs{Query: v.query, ContentLimit: RerankCrossEncoderContentLimit, Docs: make([]crossEncoderDoc, len(v.docs))}
	for i, d := range v.docs {
		in.Docs[i] = crossEncoderDoc{ID: d.ID, Scope: d.Scope, Title: d.Title, Content: d.Content}
	}
	return json.Marshal(in)
}

// archiveCall puts the call context of a cross-encoder call over docs into
// ctx while the archive records (#680 layer 3), and returns its id for the
// query-rerank llmlog row: the body carries the caller's query, so the call
// acts for the caller (callarchive.Site.ForCaller: the request's owner joins
// it and anchors it), and the scope and id of every document it scores.
// Off, or when a document's scope is unknown — a row must name the scope of
// every block it shows —, ctx comes back as it is and "". A call the archive
// refuses (callarchive.WithSite) comes back with its refusal and "": its
// documents are neither copied nor marshalled.
func archiveCall(ctx context.Context, query string, docs []SearchResult, required backends.Sensitivity, apiKeyID string) (context.Context, string) {
	if !callarchive.Enabled() {
		return ctx, ""
	}
	scopes, ids := make([]string, len(docs)), make([]string, len(docs))
	for i, d := range docs {
		if d.Scope == "" {
			return ctx, ""
		}
		scopes[i], ids[i] = d.Scope, d.ID
	}
	return callarchive.WithSite(ctx, "query-rerank", callarchive.Site{
		Sensitivity: string(required), Caller: apiKeyID, ForCaller: true,
		Inputs: crossEncoderView{query: query, docs: docs}, Scopes: scopes, BlockIDs: ids,
	})
}

// crossEncoderAttempt is the context the cross-encoder's wire call runs in:
// runCtx, its lease context, carrying the call context of ctx and the
// attempt's — the row the dispatcher picked, its model, and how the answer's
// scores are read (the row's score domain, rerank.Score). A refusal in place
// of a call context rides along (the recorder counts the attempt under its
// reason); without either runCtx as it is.
func crossEncoderAttempt(ctx, runCtx context.Context, b *backends.Backend, model string) context.Context {
	callCtx, call := callarchive.Onto(runCtx, ctx)
	if call == nil {
		return callCtx
	}
	return callarchive.WithAttempt(callCtx, &callarchive.Attempt{
		Backend: b.Name, ProviderClass: b.ProviderClass, Model: model,
		Decode: map[string]any{"score_domain": b.ScoreDomain()},
	})
}
