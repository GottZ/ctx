package events

import (
	"context"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/distillsource"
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
