package events

import (
	"context"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/distillsource"
	"github.com/GottZ/ctx/internal/embed"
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
// the call's nonce.
type distillInputs struct {
	Items []distillsource.Item `json:"items"`
}

// distillItemBlocks are the ctx blocks the items came from ("" for an item
// of a source without blocks is left out).
func distillItemBlocks(items []distillsource.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		if it.Origin.BlockID != "" {
			out = append(out, it.Origin.BlockID)
		}
	}
	return out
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
