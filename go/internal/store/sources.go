package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// ErrChunkNotWritable is InsertChunk's no-oracle refusal: the source does not
// exist, belongs to another scope, or the (source_id, chunk_index) slot is
// held by a chunk in another scope. The three cases are one answer on purpose
// — a caller must not learn whether a foreign source id or a foreign chunk
// exists (§9e). A malformed source id collapses into it too.
var ErrChunkNotWritable = errors.New("store: chunk source not found")

// InsertChunk inserts a block with lifecycle_state='chunk', source_id, chunk_index.
// Uses ON CONFLICT on (source_id, chunk_index) WHERE NOT is_archived AND lifecycle_state='chunk'
// for idempotent upsert. Returns the resulting block.
//
// Scope binding (§9e): the unique index is keyed on (source_id, chunk_index)
// alone, so without a predicate a key that knew a source id overwrote that
// source's chunks in any scope (and RETURNING handed back the foreign row's
// id). Two predicates bind the write to the caller's scope, with no schema
// change:
//   - the INSERT only produces a row when the source exists IN scope
//     (context_sources.scope), so a foreign source is indistinguishable from
//     an absent one (previously: FK violation vs. success);
//   - the conflict arm updates only a row already IN scope
//     (DO UPDATE … WHERE context_blocks.scope = EXCLUDED.scope).
//
// Either miss yields zero rows → ErrChunkNotWritable, nothing written.
//
// The conflict arm also leaves a chunk an import holds from a pack as
// untrusted (migration 219) as it is: ErrPackProtected, named apart from the
// miss above because the chunk is the caller's own scope's (chunkSlotHeld).
//
// The G40 credentials detector runs on the chunk content (the same
// ApplyWriteDetector UpsertBlock uses): a hit stamps credentials/'pattern' on
// insert and raises an existing chunk on conflict (strict '>', like
// UpsertBlock's detector arm) — before, a new chunk only got the DDL default by
// accident and an overwritten chunk kept its old, possibly lower, level.
//
// A re-ingest whose conflict branch replaces the slot's title or content with
// a different value invalidates the row's vector (InvalidateEmbeddingTx: kept,
// marked stale, the backfill memo released) in the transaction of the write,
// so the backfill embeds the new text (issue #236); before, the vector of the
// earlier text stayed current-looking and out of the backfill's reach. The
// statement decides (chunkTextChangedCol), as the issue domain's writers do:
// a re-ingest of the same title and content — new tags or metadata only — and
// a fresh insert leave the vector alone. The block row the statement wrote
// comes before the memo row, the order every content writer takes them in.
//
// A tag over MaxTagBytes and a title over MaxTitleBytes refuse the chunk before
// its statement (ErrTagOverCap, ErrTitleOverCap), as on every store write. So do tags or metadata
// over the request's bounds (*BlockBoundError), unless the chunk that holds
// the slot takes as much: both are replaced, never merged, so what is sent
// decides.
func InsertChunk(ctx context.Context, pool *pgxpool.Pool, sourceID string, chunkIndex int, category, title, content string, tags []string, metadata map[string]any, scope string) (*Block, error) {
	if TagOverCap(tags) {
		return nil, ErrTagOverCap
	}
	if len(title) > MaxTitleBytes {
		return nil, ErrTitleOverCap
	}
	if tags == nil {
		tags = []string{}
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	sens, metadata, _ := ApplyWriteDetector(content, SensitivityWrite{}, metadata)
	// The guard's keys are not the caller's (stripGuardKeys, issue #238); a
	// rewrite of the chunk keeps the stored ones (keptGuardKeysSQL).
	metadata = stripGuardKeys(metadata)
	bounds := blockBoundsOf(ctx)
	sent := bounds.check(blockSizes{}, sizesOf(tags, metadata))

	insertCols := "category, tags, title, content, metadata, scope, source_id, chunk_index, lifecycle_state"
	selectVals := "$1::text, $2::text[], $3::text, $4::text, $5::jsonb, $6::text, $7::uuid, $8::int, 'chunk'"
	args := []any{category, tags, title, content, metadata, scope, sourceID, chunkIndex}
	setClauses := []string{
		"category = EXCLUDED.category",
		"tags = EXCLUDED.tags",
		"title = EXCLUDED.title",
		"content = EXCLUDED.content",
		"metadata = " + keptIssueKeysSQL(keptGuardKeysSQL("context_blocks.metadata", "EXCLUDED.metadata"), ""),
		"updated_at = now()",
	}
	if sens.Detector {
		insertCols += ", sensitivity, sensitivity_source"
		selectVals += ", $9::text, 'pattern'"
		args = append(args, string(sens.Value))
		upgrades := fmt.Sprintf("%s > %s", sensRankSQL("EXCLUDED.sensitivity"), sensRankSQL("context_blocks.sensitivity"))
		setClauses = append(setClauses,
			fmt.Sprintf("sensitivity = CASE WHEN %s THEN EXCLUDED.sensitivity ELSE context_blocks.sensitivity END", upgrades),
			fmt.Sprintf("sensitivity_source = CASE WHEN %s THEN 'pattern' ELSE context_blocks.sensitivity_source END", upgrades),
		)
	}

	// content_times from the stored content, in this statement (issue #421,
	// see prepareUpsert).
	insertCols += ", content_times"
	selectVals += fmt.Sprintf(", $%d::timestamptz[]", len(args)+1)
	times := temporalExtraction(content)
	args = append(args, times)
	setClauses = append(setClauses, "content_times = EXCLUDED.content_times")

	query := fmt.Sprintf(`INSERT INTO context_blocks (%s)
		 SELECT %s
		  WHERE EXISTS (SELECT 1 FROM context_sources s WHERE s.id = $7::uuid AND s.scope = $6::text)
		 ON CONFLICT (source_id, chunk_index) WHERE NOT is_archived AND lifecycle_state = 'chunk'
		 DO UPDATE SET
			%s
		  WHERE context_blocks.scope = EXCLUDED.scope
		    AND NOT `+conflictRowPackHeldSQL+`
		 RETURNING id, category, tags, title, content, metadata, scope, sensitivity, sensitivity_source, created_at, updated_at,
		           %s`,
		insertCols, selectVals, strings.Join(setClauses, ",\n\t\t\t"), chunkTextChangedCol)

	var b *Block
	err := pgxdb.Write(ctx, pool, pgxdb.At("store: insert chunk"), func(tx pgx.Tx) error {
		if err := holdRequestKey(ctx, tx, scope); err != nil { // issue #555
			return err
		}
		if sent != nil {
			err := bounds.refusal(ctx, tx, boundedWrite{tags: "$1::text[]", metadata: keptIssueKeysSQL("$2::jsonb", "")},
				`source_id = $3::uuid AND chunk_index = $4 AND scope = $5 AND NOT is_archived AND lifecycle_state = 'chunk' FOR NO KEY UPDATE`,
				tags, metadata, sourceID, chunkIndex, scope)
			if pgxdb.AbsentOrMalformed(err) {
				return sent
			}
			if err != nil {
				// The gate's answer goes before the bound's, as in an upsert
				// (refused). Asked after the bound's own read, which holds
				// the row: a source id that is no UUID has left above with
				// the bound's answer, and is not read a second time in a
				// transaction its first read aborted.
				if chunkSlotHeld(ctx, tx, sourceID, chunkIndex, scope) {
					return ErrPackProtected
				}
				return fmt.Errorf("store: insert chunk: %w", err)
			}
		}
		b = &Block{}
		var textChanged bool
		if err := tx.QueryRow(ctx, query, args...).Scan(
			&b.ID, &b.Category, &b.Tags, &b.Title, &b.Content, &b.Metadata, &b.Scope,
			&b.Sensitivity, &b.SensitivitySource, &b.CreatedAt, &b.UpdatedAt, &textChanged,
		); err != nil {
			if pgxdb.AbsentOrMalformed(err) {
				if chunkSlotHeld(ctx, tx, sourceID, chunkIndex, scope) {
					return ErrPackProtected
				}
				return ErrChunkNotWritable
			}
			// The arbiter is the chunk slot, so a chunk whose (category,
			// title, scope) another active block holds collides on the
			// identity index (issue #275): the caller's input, typed like
			// UpdateBlock's.
			return fmt.Errorf("store: insert chunk: %w", blockIdentityTaken(err))
		}
		if !textChanged {
			return nil
		}
		if err := InvalidateEmbeddingTx(ctx, tx, b.ID); err != nil {
			return fmt.Errorf("store: insert chunk: %w", err)
		}
		dropInvalidatedMarks(b)
		return nil
	})
	if err != nil {
		return nil, err // the begin and the commit carry the label of pgxdb.At
	}
	if b.Content == content { // the afterwork's dates, as in execHeld (issue #434)
		b.written = &writtenDates{content: b.Content, times: times}
	}
	return b, nil
}

// chunkSlotHeld reports whether the live chunk in the slot, in the caller's
// own scope, is held from a pack as untrusted. Read on InsertChunk's refusal
// paths only, so a chunk write that goes through pays no read; a chunk of
// another scope is not looked at, which keeps ErrChunkNotWritable one answer
// for it. It decides the word for the refusal and not the refusal: a read
// fault is the answer the path gave before.
func chunkSlotHeld(ctx context.Context, tx pgx.Tx, sourceID string, chunkIndex int, scope string) bool {
	var held bool
	err := tx.QueryRow(ctx,
		`SELECT `+packHeldSQL+` FROM context_blocks
		  WHERE source_id = $1::uuid AND chunk_index = $2 AND scope = $3
		    AND NOT is_archived AND lifecycle_state = 'chunk'`,
		sourceID, chunkIndex, scope).Scan(&held)
	return err == nil && held
}

// chunkTextChangedCol is InsertChunk's last RETURNING column: whether the
// statement replaced an existing row's title or content by a different value
// (textChangedCol). old.* is the conflicting row before the update and NULL on
// an insert (PostgreSQL 18), so a fresh chunk answers false.
const chunkTextChangedCol = `(old.id IS NOT NULL AND ` + textChangedCol + `)`
