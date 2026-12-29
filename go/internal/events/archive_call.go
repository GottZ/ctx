package events

import (
	"context"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/distillsource"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/llm"
)

// archiveGroup opens a group in the call archive (#680) for the calls made
// under the returned context while the archive records: the two audit
// questions about one block. Off, ctx comes back as it is.
func archiveGroup(ctx context.Context) context.Context {
	if !callarchive.Enabled() {
		return ctx
	}
	return callarchive.WithGroup(ctx, callarchive.NewID())
}

// distillInputs are the inputs of distillBuildPromptWith that the call
// archive keeps (#680): the items of the call, rendered over the body the
// row's prompt identity names (or the variant an attempt's row picked) with
// the call's nonce, and the rune budget of its pass (#745; a row from before
// it, without the key, was rendered at promptguard.BudgetDistill).
type distillInputs struct {
	Items  []distillsource.Item `json:"items"`
	Budget int                  `json:"budget"`
}

// distillArchive is the call archive's part of a distill call over the items
// of scope: the items themselves and every ctx block they came from, which
// anchors the row. nil, and no row, when an item came from no block (a
// source outside ctx; none exists today): the row would hold the item's text
// under the tenants of the blocks beside it, and no delete of theirs would
// be about that text (#698 point N). Such a source gives its items an anchor
// of their own first.
func distillArchive(items []distillsource.Item, scope, nonce string, budget int) *llm.Archive {
	ids := make([]string, len(items))
	for i, it := range items {
		if it.Origin.BlockID == "" {
			return nil
		}
		ids[i] = it.Origin.BlockID
	}
	return &llm.Archive{Inputs: distillInputs{Items: items, Budget: budget}, Nonces: []string{nonce}, Scopes: []string{scope}, BlockIDs: ids}
}

// documentEmbedSite is the call archive's part of an embed call over blocks
// (#680 layer 3: the backfill and the embedding migration): the texts are the
// blocks', so their scopes and ids name and anchor the row, and the call is
// a background one (no caller). texts, ids and scopes are in the same order.
func documentEmbedSite(required backends.Sensitivity, texts, ids, scopes []string) callarchive.Site {
	return callarchive.Site{
		Sensitivity: string(required), Scopes: scopes, BlockIDs: ids,
		Inputs: embed.ArchiveInputs{Side: embed.PrefixDocument.Name(), Texts: texts, BlockIDs: ids},
	}
}
