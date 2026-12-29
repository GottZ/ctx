package rrf

import (
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/llm"
)

// judgeInputs are the inputs of buildRerankJudgePromptWith that the call
// archive keeps (#680): the query and each judged document as the builder
// reads it (category, title, the whole content — the builder cuts it at
// RerankContentLimit), with its id and scope for the reader, and the rune
// budget the call's rows gave the prompt's pass (#745; a row from before it,
// without the key, was rendered at the judge's ceiling).
type judgeInputs struct {
	Query  string     `json:"query"`
	Docs   []judgeDoc `json:"docs"`
	Budget int        `json:"budget"`
}

type judgeDoc struct {
	ID       string `json:"id"`
	Scope    string `json:"scope"`
	Category string `json:"category"`
	Title    string `json:"title"`
	Content  string `json:"content"`
}

// judgeArchive is the call archive's part of a rerank judge call over docs;
// nil while the archive does not record (the copy costs a call nothing
// then), and nil when a document's scope is unknown: a row must name the
// scope of every block it shows.
//
// docs are the builder's inputs, also the ones its budget pass leaves out of
// the prompt (#733), so the row names every one of them (BlockIDs): the
// llmlog row names the documents the judge was shown, and a hard delete of a
// left-out document must take the archive row that holds its text too.
func judgeArchive(nonce, query string, docs []SearchResult, budget int) *llm.Archive {
	if !callarchive.Enabled() {
		return nil
	}
	in := judgeInputs{Query: query, Docs: make([]judgeDoc, len(docs)), Budget: budget}
	scopes := make([]string, len(docs))
	ids := make([]string, len(docs))
	for i, d := range docs {
		if d.Scope == "" {
			return nil
		}
		in.Docs[i] = judgeDoc{ID: d.ID, Scope: d.Scope, Category: d.Category, Title: d.Title, Content: d.Content}
		scopes[i], ids[i] = d.Scope, d.ID
	}
	return &llm.Archive{Inputs: in, Nonces: []string{nonce}, Scopes: scopes, BlockIDs: ids}
}
