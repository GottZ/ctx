// block_bounds.go — how much the tags and the metadata of one block may take
// (issue #569, section 2). A write replaces a block's tags and, with other
// content, its metadata, so one request bounds them; but a store of the
// content a block already holds MERGES its metadata into the stored document
// (identicalMetadataSQL, issue #64), and so do the metadata_merge of an update
// and the metadata of an issue update. No writer of ctx appends to a value
// there: what grows is the set of keys callers name, one request's worth per
// write, and every reader of the block pays for all of it.
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
)

// BlockBounds is the most bytes the tags and the metadata of a block may take,
// counted as the JSON text ctx answers them with, without the escapes its
// answers add to <, > and & (blockJSONBytes). 0 is no bound.
type BlockBounds struct {
	TagsBytes     int // writes.block_tags_max_bytes
	MetadataBytes int // writes.block_metadata_max_bytes
}

// blockBoundsCtx is the context key of the request's bounds (WithBlockBounds).
type blockBoundsCtx struct{}

// WithBlockBounds returns ctx carrying the bounds the request's block writes
// hold to. The router puts the instance's settings into every request
// (handler.BlockBounds), so a write holds them on whatever surface it came in.
// The scheduler's runs (digest, dream, distill, forge sync) carry none: ctx
// builds their documents itself and writes them whole, a source list that
// grows with the corpus among them, and a refusal would only stop the run.
func WithBlockBounds(ctx context.Context, b BlockBounds) context.Context {
	return context.WithValue(ctx, blockBoundsCtx{}, b)
}

// blockBoundsOf is what WithBlockBounds put into ctx, no bound without it.
func blockBoundsOf(ctx context.Context) BlockBounds {
	b, _ := ctx.Value(blockBoundsCtx{}).(BlockBounds)
	return b
}

// BlockBoundError is the refusal of a write that would leave a block with tags
// or metadata over its bound; the write stores nothing.
type BlockBoundError struct {
	Field   string // "tags" or "metadata"
	Setting string // the bound's settings key
	Bytes   int    // what the block would hold
	Max     int
}

func (e *BlockBoundError) Error() string {
	return fmt.Sprintf("%s: the block would hold %d bytes, at most %d are allowed (%s)", e.Field, e.Bytes, e.Max, e.Setting)
}

// blockJSONBytes is the length of v's JSON text; an empty list or object takes
// nothing. The text is the one ctx answers with, less the HTML escapes: a <
// counts one byte here and six in an answer, so an answer carries at most six
// times this.
func blockJSONBytes[T []string | map[string]any](v T) int {
	if len(v) == 0 {
		return 0
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return 0 // no JSON document: the statement refuses it
	}
	return buf.Len() - 1 // Encode ends the text with a newline
}

// check refuses tags or a whole metadata document over their bound. The
// guard's keys are not the caller's and are not stored from its document
// (stripGuardKeys), so they do not count.
func (b BlockBounds) check(tags []string, metadata map[string]any) error {
	if n := blockJSONBytes(tags); b.TagsBytes > 0 && n > b.TagsBytes {
		return &BlockBoundError{Field: "tags", Setting: "writes.block_tags_max_bytes", Bytes: n, Max: b.TagsBytes}
	}
	return b.checkMerged(nil, metadata)
}

// checkMerged refuses a merged document over the bound that takes more than
// the stored one it was merged into. One that does not grow passes over the
// bound too: a block stored before the bound, or before it was lowered, can
// still lose keys one at a time and take a write that adds none.
func (b BlockBounds) checkMerged(stored, merged map[string]any) error {
	if b.MetadataBytes <= 0 {
		return nil
	}
	n := blockJSONBytes(stripGuardKeys(merged))
	if n <= b.MetadataBytes || n <= blockJSONBytes(stripGuardKeys(stored)) {
		return nil
	}
	return &BlockBoundError{Field: "metadata", Setting: "writes.block_metadata_max_bytes", Bytes: n, Max: b.MetadataBytes}
}

// ofMerge is b for a write that merges metadata, no bound for one that sends
// none: it merges nothing, and its statement returns no document to compare.
func (b BlockBounds) ofMerge(metadata map[string]any) BlockBounds {
	if metadata == nil {
		return BlockBounds{}
	}
	return b
}

// mergedFromCol is the RETURNING column of a statement that merged metadata
// into the stored document: that document as the statement found it (old.*,
// PostgreSQL 18), read by checkMerged once the statement holds the row — so
// two merges of one block are decided one after the other, each on what the
// one before it left. when limits it to the rows that were merged ("" = every
// row). NULL without a bound, and for a stored value that is no object.
func (b BlockBounds) mergedFromCol(when string) string {
	if b.MetadataBytes <= 0 {
		return "NULL::jsonb"
	}
	return "CASE WHEN " + when + "jsonb_typeof(old.metadata) = 'object' THEN old.metadata END"
}

// CheckBlockBounds is the request's bound check of a write that sends tags and
// metadata whole, for a surface that stages the write instead of making it:
// a card must not promise what the confirm would refuse. The store functions
// check again.
func CheckBlockBounds(ctx context.Context, tags []string, metadata map[string]any) error {
	return blockBoundsOf(ctx).check(tags, metadata)
}

// CheckUpdateBounds is CheckBlockBounds for an update of a block whose stored
// metadata the stage read: a metadata_merge is decided on the document it
// would leave ((stored || set) - removed, updateMetadataExpr).
func CheckUpdateBounds(ctx context.Context, stored map[string]any, d UpdateBlockData) error {
	b := blockBoundsOf(ctx)
	if err := b.check(d.Tags, d.Metadata); err != nil || d.MetadataMerge == nil {
		return err
	}
	set, drop := splitMetadataMerge(stripGuardKeys(d.MetadataMerge))
	merged := make(map[string]any, len(stored)+len(set))
	maps.Copy(merged, stored)
	maps.Copy(merged, set)
	for _, k := range drop {
		delete(merged, k)
	}
	return b.checkMerged(stored, merged)
}
