// temporal_pass.go — the dates of blocks no write brings up to date (#451)
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
// Source: https://github.com/GottZ/ctx
package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// datePassSQL reads the next $2 blocks after the id $1 with what their date
// stores hold. The generated maps are left out by their type: their rows are
// of their creation time alone (RefreshMapTemporal), and no query reads a block
// of that type by its dates.
const datePassSQL = `SELECT context_blocks.id::text, context_blocks.title, context_blocks.content, context_blocks.created_at,
	       context_blocks.content_times,
	       ARRAY(SELECT DISTINCT ct.source_time FROM context_temporal ct
	              WHERE ct.block_id = context_blocks.id AND ct.dimension NOT IN ('_none', 'link')),
	       COALESCE(r.version = ` + temporalReviewVersionOfRow + `, false), r.version, r.extraction
	  FROM context_blocks
	  LEFT JOIN context_temporal_reviews r ON r.block_id = context_blocks.id
	 WHERE NOT context_blocks.is_archived AND context_blocks.type_name <> 'system-meta'
	   AND context_blocks.id > $1::uuid
	 ORDER BY context_blocks.id LIMIT $2`

// DatedBlock is one block of a date pass (PickDatedBlocks): what it holds, and
// the dates its date stores hold.
type DatedBlock struct {
	ID, Title string

	content   string
	createdAt time.Time
	times     []time.Time // content_times
	rows      []time.Time // the source times of its rows in context_temporal
	// reviewed: the dream's temporal review covers the title and content the
	// block holds; version and extraction are what it recorded.
	reviewed            bool
	version, extraction []byte
}

// PickDatedBlocks reads up to limit live blocks after the id afterID ("" is the
// start) for a date pass, in id order.
func PickDatedBlocks(ctx context.Context, pool *pgxpool.Pool, afterID string, limit int) ([]DatedBlock, error) {
	if afterID == "" {
		afterID = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := pool.Query(ctx, datePassSQL, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: date pass: %w", err)
	}
	defer rows.Close()
	var out []DatedBlock
	for rows.Next() {
		var b DatedBlock
		if err := rows.Scan(&b.ID, &b.Title, &b.content, &b.createdAt, &b.times, &b.rows, &b.reviewed, &b.version, &b.extraction); err != nil {
			return nil, fmt.Errorf("store: date pass: scan: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: date pass: rows: %w", err)
	}
	return out, nil
}

// Stale compares the block's date stores with the extraction in force: times
// when content_times is not what the content yields, rows when the date rows
// are not what a write of the content would leave.
//
// The rows a review wrote are the extraction's and the dates the LLM found,
// which the content does not tell apart. They are stale when one of the
// extraction's is missing, or when the review recorded another extraction; a
// review that recorded none (one before migration 190) is judged by the first
// alone, so a pass does not send every block of that age to the LLM again.
func (b DatedBlock) Stale() (times, rows bool) {
	extracted := temporalExtraction(b.content)
	anchors := temporalAnchors(extracted, b.createdAt)
	times = !sameInstants(b.times, extracted)
	if !b.reviewed {
		return times, !sameInstants(b.rows, anchors)
	}
	held := make(map[int64]bool, len(b.rows))
	for _, t := range b.rows {
		held[t.UnixMicro()] = true
	}
	for _, t := range anchors {
		if !held[t.UnixMicro()] {
			return times, true
		}
	}
	if b.extraction == nil {
		return times, false
	}
	// temporalReviewMarkExtraction: sha256 over the version and the digest.
	recorded := sha256.Sum256(slices.Concat(b.version, temporalExtractionDigest(anchors)))
	return times, !bytes.Equal(b.extraction, recorded[:])
}

// sameInstants reports whether a and b hold the same times, at the database's
// resolution, in any order and repetition.
func sameInstants(a, b []time.Time) bool {
	micros := func(ts []time.Time) []int64 {
		us := make([]int64, 0, len(ts))
		for _, t := range ts {
			us = append(us, t.UnixMicro())
		}
		slices.Sort(us)
		return slices.Compact(us)
	}
	return slices.Equal(micros(a), micros(b))
}

// blockTimesSQL sets content_times ($3) of the block $1 while it holds the
// content of hash $2, and answers whether it does. The hash is a column of the
// answer and no condition, for the reason contentVersionCol gives.
const blockTimesSQL = `UPDATE context_blocks
	   SET content_times = CASE WHEN ` + contentVersionCol + ` THEN $3::timestamptz[] ELSE content_times END
	 WHERE id = $1 RETURNING ` + contentVersionCol

// Redate brings the block's date stores to the extraction in force, by what
// Stale said of them. Rows are written by the afterwork of a content write
// (refreshTemporal): a review of another extraction goes, and the block is due
// for the next; one that covers the extraction by now, written since the block
// was read, stands. content_times is written on its own. Neither changes
// updated_at. applied is false when the block no longer holds the content it
// was read with, or is gone: the write that replaced it left its own dates.
func (b DatedBlock) Redate(ctx context.Context, pool *pgxpool.Pool, times, rows bool) (applied bool, err error) {
	extracted := temporalExtraction(b.content)
	if rows {
		if applied, err = refreshTemporal(ctx, pool, b.ID, b.content, extracted, b.createdAt); err != nil || !applied || !times {
			return applied, err
		}
	}
	res, err := pool.Query(ctx, blockTimesSQL, b.ID, contentHashHex(b.content), extracted)
	if err != nil {
		return false, fmt.Errorf("store: date pass: write content_times: %w", err)
	}
	defer res.Close()
	applied = false
	for res.Next() { // no row: the block is gone
		if err := res.Scan(&applied); err != nil {
			return false, fmt.Errorf("store: date pass: write content_times: %w", err)
		}
	}
	if err := res.Err(); err != nil {
		return false, fmt.Errorf("store: date pass: write content_times: %w", err)
	}
	return applied, nil
}
