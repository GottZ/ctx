package rrf

import (
	"context"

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

// archiveCall puts the call context of a cross-encoder call over docs into
// ctx while the archive records (#680 layer 3), and returns its id for the
// query-rerank llmlog row: the body carries the caller's query, so the call
// acts for the caller (callarchive.Site.ForCaller: the request's owner joins
// it and anchors it), and the scope and id of every document it scores.
// Off, or when a document's scope is unknown — a row must name the scope of
// every block it shows —, ctx comes back as it is and "".
func archiveCall(ctx context.Context, query string, docs []SearchResult, required backends.Sensitivity, apiKeyID string) (context.Context, string) {
	if !callarchive.Enabled() {
		return ctx, ""
	}
	in := crossEncoderInputs{Query: query, ContentLimit: RerankCrossEncoderContentLimit, Docs: make([]crossEncoderDoc, len(docs))}
	scopes, ids := make([]string, len(docs)), make([]string, len(docs))
	for i, d := range docs {
		if d.Scope == "" {
			return ctx, ""
		}
		in.Docs[i] = crossEncoderDoc{ID: d.ID, Scope: d.Scope, Title: d.Title, Content: d.Content}
		scopes[i], ids[i] = d.Scope, d.ID
	}
	return callarchive.WithSite(ctx, "query-rerank", callarchive.Site{
		Sensitivity: string(required), Caller: apiKeyID, ForCaller: true,
		Inputs: in, Scopes: scopes, BlockIDs: ids,
	})
}

// crossEncoderAttempt is the context the cross-encoder's wire call runs in:
// runCtx, its lease context, carrying the call context of ctx and the
// attempt's — the row the dispatcher picked, its model, and how the answer's
// scores are read (the row's score domain, rerank.Score). Without a call
// context runCtx as it is.
func crossEncoderAttempt(ctx, runCtx context.Context, b *backends.Backend, model string) context.Context {
	call := callarchive.CallFrom(ctx)
	if call == nil {
		return runCtx
	}
	return callarchive.WithAttempt(callarchive.WithCall(runCtx, call), &callarchive.Attempt{
		Backend: b.Name, ProviderClass: b.ProviderClass, Model: model,
		Decode: map[string]any{"score_domain": b.ScoreDomain()},
	})
}
