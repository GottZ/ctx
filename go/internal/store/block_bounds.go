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
	"errors"
	"fmt"
	"maps"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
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
func WithBlockBounds(ctx context.Context, b BlockBounds) context.Context {
	return context.WithValue(ctx, blockBoundsCtx{}, b)
}

// WithoutBlockBounds is ctx for a run of ctx's own that a request started (the
// digest, the daily synthesis, a forge sync), which holds no bound, as the
// scheduler's runs hold none: ctx builds those documents itself and writes
// them whole, and a refusal would only stop the run.
func WithoutBlockBounds(ctx context.Context) context.Context {
	return WithBlockBounds(ctx, BlockBounds{})
}

// blockBoundsOf is what WithBlockBounds put into ctx, no bound without it.
func blockBoundsOf(ctx context.Context) BlockBounds {
	b, _ := ctx.Value(blockBoundsCtx{}).(BlockBounds)
	return b
}

// ofUpdate is b for an update that names the tags or the metadata, no bound
// for one that does not: the audit entry a confirmed downgrade adds is ctx's.
func (b BlockBounds) ofUpdate(d UpdateBlockData) BlockBounds {
	if d.Tags == nil && d.Metadata == nil && d.MetadataMerge == nil {
		return BlockBounds{}
	}
	return b
}

// BlockBoundError is the refusal of a write that would leave a block with tags
// or metadata over their bound and larger than they were; it stores nothing.
type BlockBoundError struct {
	Field   string // "tags" or "metadata"
	Setting string // the bound's settings key
	Bytes   int    // what the block would hold
	Max     int
}

func (e *BlockBoundError) Error() string {
	return fmt.Sprintf("%s: the block would hold %d bytes, at most %d are allowed (%s)", e.Field, e.Bytes, e.Max, e.Setting)
}

// blockHolds is what a block holds of what the bounds count.
type blockHolds struct {
	tags     []string
	metadata map[string]any
}

// check refuses a write that leaves a block (after) with tags or metadata over
// their bound, unless they take no more than they did before it (stored, empty
// for a new block): a block over a bound — stored before it existed, or before
// it was lowered — can be stored again as it is and made smaller step by step.
// The guard's keys are no caller's and do not count.
func (b BlockBounds) check(stored, after blockHolds) error {
	if err := checkBound("tags", "writes.block_tags_max_bytes", b.TagsBytes, stored.tags, after.tags); err != nil {
		return err
	}
	return checkBound("metadata", "writes.block_metadata_max_bytes", b.MetadataBytes,
		stripGuardKeys(stored.metadata), stripGuardKeys(after.metadata))
}

func checkBound[T []string | map[string]any](field, setting string, most int, stored, after T) error {
	if most <= 0 {
		return nil
	}
	n := blockJSONBytes(after)
	if n <= most || n <= blockJSONBytes(stored) {
		return nil
	}
	return &BlockBoundError{Field: field, Setting: setting, Bytes: n, Max: most}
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

// storedCols are the last two RETURNING columns of a statement that writes tags
// or metadata over a row: both as the statement found them (old.*, PostgreSQL
// 18; NULL for a new row), scanned into a blockHolds and compared with what it
// wrote (check). The statement holds the row, so two writers of one block are
// decided one after the other, each on what the one before it left. NULL
// without a bound, and for stored metadata that is no object.
func (b BlockBounds) storedCols() string {
	if b == (BlockBounds{}) {
		return "NULL::text[], NULL::jsonb"
	}
	return "old.tags, CASE WHEN jsonb_typeof(old.metadata) = 'object' THEN old.metadata END"
}

// CheckUpsertBounds is the request's bound check of a store ahead of its write,
// for the gates of every store surface: a card must not promise what the
// confirm would refuse. It reads the stored block only when what the write
// sends is over a bound by itself. What a merge into the metadata of identical
// content adds up to is decided by the write alone.
func CheckUpsertBounds(ctx context.Context, q pgxdb.Rower, category, title, scope string, tags []string, metadata map[string]any) error {
	b, sent := blockBoundsOf(ctx), blockHolds{tags, metadata}
	over := b.check(blockHolds{}, sent)
	if over == nil {
		return nil
	}
	var stored blockHolds
	err := q.QueryRow(ctx,
		`SELECT tags, CASE WHEN jsonb_typeof(metadata) = 'object' THEN metadata END FROM context_blocks
		  WHERE category = $1 AND title = $2 AND scope = $3 AND NOT is_archived`,
		category, title, scope).Scan(&stored.tags, &stored.metadata)
	if errors.Is(err, pgx.ErrNoRows) {
		return over
	}
	if err != nil {
		return fmt.Errorf("store: block bounds: %w", err)
	}
	return b.check(stored, sent)
}

// CheckUpdateBounds is the same check of an update of block, as a stage read
// it: on the tags and the metadata the update would leave, a metadata_merge
// applied as the statement applies it ((stored || set) - removed,
// updateMetadataExpr).
func CheckUpdateBounds(ctx context.Context, block *Block, d UpdateBlockData) error {
	stored := blockHolds{block.Tags, block.Metadata}
	after := stored
	if d.Tags != nil {
		after.tags = d.Tags
	}
	switch {
	case d.Metadata != nil:
		after.metadata = d.Metadata
	case d.MetadataMerge != nil:
		set, drop := splitMetadataMerge(stripGuardKeys(d.MetadataMerge))
		after.metadata = make(map[string]any, len(stored.metadata)+len(set))
		maps.Copy(after.metadata, stored.metadata)
		maps.Copy(after.metadata, set)
		for _, k := range drop {
			delete(after.metadata, k)
		}
	}
	return blockBoundsOf(ctx).ofUpdate(d).check(stored, after)
}
