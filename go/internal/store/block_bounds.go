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
	"math"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// BlockBounds is the most bytes the tags and the metadata of a block may take,
// counted on the JSON text PostgreSQL stores (jsonb::text): what every reader
// of the block fetches. The keys ctx writes itself do not count
// (uncountedKey). 0 is no bound.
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
// them whole, and a refusal would only stop the run. What a forge sync takes
// from the forge is not ctx's own: the pull cuts it at the same setting
// (CapForgeMeta).
func WithoutBlockBounds(ctx context.Context) context.Context {
	return WithBlockBounds(ctx, BlockBounds{})
}

// blockBoundsOf is what WithBlockBounds put into ctx, no bound without it.
func blockBoundsOf(ctx context.Context) BlockBounds {
	b, _ := ctx.Value(blockBoundsCtx{}).(BlockBounds)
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

// blockSizes is what the tags and the metadata of a block take of its bounds;
// local is the metadata without the keys the forge pull writes.
type blockSizes struct{ tags, metadata, local int }

func sizesOf(tags []string, metadata map[string]any) blockSizes {
	counted := countedMetadata(metadata)
	n := blockSizes{tags: jsonbTextBytes(tags), metadata: jsonbTextBytes(counted)}
	for _, k := range forgeMetadataKeys {
		delete(counted, k) // countedMetadata made the map
	}
	n.local = jsonbTextBytes(counted)
	return n
}

// check refuses a write that leaves a block (after) with tags or metadata over
// their bound, unless they take no more than they did before it (stored, zero
// for a new block): a block over a bound — stored before it existed, or before
// it was lowered — can be stored again as it is and made smaller step by step.
//
// The metadata over its bound holds the same for its local part: the pull
// writes its keys anew up to the bound (CapForgeMeta), so a local write that
// emptied them and put its own in their place, round after round, grew the
// block without an end, each write no larger than the one before. What the
// keys of a caller take stays within the bound, what the pull's take within
// the bound again.
func (b BlockBounds) check(stored, after blockSizes) error {
	if over(b.TagsBytes, stored.tags, after.tags) {
		return &BlockBoundError{Field: "tags", Setting: "writes.block_tags_max_bytes", Bytes: after.tags, Max: b.TagsBytes}
	}
	if over(b.MetadataBytes, stored.metadata, after.metadata) {
		return &BlockBoundError{Field: "metadata", Setting: "writes.block_metadata_max_bytes", Bytes: after.metadata, Max: b.MetadataBytes}
	}
	if over(b.MetadataBytes, stored.local, after.local) {
		return &BlockBoundError{Field: "metadata", Setting: "writes.block_metadata_max_bytes", Bytes: after.local, Max: b.MetadataBytes}
	}
	return nil
}

func over(most, stored, after int) bool { return most > 0 && after > most && after > stored }

// boundedWrite is what a statement writes into a block's tags and its
// metadata, as the SQL expressions of its SET list over the row it writes;
// "" for a column it does not write.
type boundedWrite struct{ tags, metadata string }

// fitsSQL is check as a condition for the WHERE of a statement that writes w
// over a row of context_blocks, "" when it bounds nothing. The refusal falls
// there and not on what the statement wrote: a write rolled back has cost its
// WAL and its pages, for nothing and past the key's write budget (review of
// PR #804). PostgreSQL evaluates the condition on the row as it locked it, in
// its latest version, so two writers of one block are decided one after the
// other, each on what the one before it left.
func (b BlockBounds) fitsSQL(w boundedWrite) string {
	sql := ""
	if b.TagsBytes > 0 && w.tags != "" {
		after := tagsBytesSQL(w.tags)
		sql += fmt.Sprintf("\n\t\t  AND (%s <= %d OR %s <= %s)", after, b.TagsBytes, after, tagsBytesSQL("context_blocks.tags"))
	}
	if b.MetadataBytes > 0 && w.metadata != "" {
		// Within the bound the local part is, too: only a document over it
		// is counted a second time.
		after, local := metadataBytesSQL(w.metadata, uncountedKeySQL), metadataBytesSQL(w.metadata, uncountedLocalKeySQL)
		sql += fmt.Sprintf("\n\t\t  AND (%s <= %d OR (%s <= %s AND %s <= GREATEST(%d, %s)))", after, b.MetadataBytes,
			after, metadataBytesSQL("context_blocks.metadata", uncountedKeySQL),
			local, b.MetadataBytes, metadataBytesSQL("context_blocks.metadata", uncountedLocalKeySQL))
	}
	return sql
}

// refusal reads what fitsSQL compared, on the row where names (the rest of the
// SELECT, its lock included): the *BlockBoundError of a write that does not
// fit it, nil for one that does, pgx.ErrNoRows without such a row.
func (b BlockBounds) refusal(ctx context.Context, q pgxdb.Rower, w boundedWrite, where string, args ...any) error {
	var stored, after blockSizes
	if w.tags == "" {
		w.tags = "context_blocks.tags"
	}
	if w.metadata == "" {
		w.metadata = "context_blocks.metadata"
	}
	if err := q.QueryRow(ctx, `SELECT `+blockSizesSQL("context_blocks.tags", "context_blocks.metadata")+`,
		       `+blockSizesSQL(w.tags, w.metadata)+`
		  FROM context_blocks WHERE `+where, args...).Scan(&stored.tags, &stored.metadata, &stored.local, &after.tags, &after.metadata, &after.local); err != nil {
		return err //nolint:wrapcheck // the callers test it for pgx.ErrNoRows and label it
	}
	return b.check(stored, after)
}

// blockSizesSQL is sizesOf in SQL, as three columns: the bytes of the JSON text
// of the tags expression and of the metadata document, an empty list or
// object ("[]", "{}") as nothing.
func blockSizesSQL(tags, metadata string) string {
	return tagsBytesSQL(tags) + `, ` + metadataBytesSQL(metadata, uncountedKeySQL) + `, ` + metadataBytesSQL(metadata, uncountedLocalKeySQL)
}

func tagsBytesSQL(tags string) string {
	return `COALESCE(NULLIF(octet_length(to_jsonb(` + tags + `)::text), 2), 0)`
}

// metadataBytesSQL counts doc without the keys k for which uncounted holds.
func metadataBytesSQL(doc, uncounted string) string {
	return `COALESCE((SELECT NULLIF(octet_length((d.m - ARRAY(SELECT k FROM jsonb_object_keys(d.m) AS k WHERE ` + uncounted + `))::text), 2)
		FROM (SELECT ` + doc + ` AS m OFFSET 0) AS d WHERE jsonb_typeof(d.m) = 'object'), 0)`
}

// ownMetadataKeys are the keys ctx itself writes into the metadata of a
// caller's block, beside the guard's: the credentials detector's
// (ApplyWriteDetector, ApplyPatternVerdict), the audit entry of a confirmed
// downgrade (updateMetadataExpr), the number of an issue or a comment
// (nextLocalSeq) and the author of a comment that names none. Each stands
// with the longest value ctx writes there. Such a key does not count while its
// value is no longer than that: the caller did not send it. A longer one is a
// caller's, who may write these keys too, and counts.
//
// The forge pull's keys are not here (forgeMetadataKeys): what it writes counts
// for the local writes after it, and is bounded where it comes from
// (CapForgeMeta).
var ownMetadataKeys = []struct {
	key     string
	longest any
}{
	{"sensitivity_detector", map[string]any{"kind": "secret-assignment", "reason": "high-entropy secret assignment"}},
	{"sensitivity_audit", map[string]any{"by": "00000000-0000-0000-0000-000000000000", "at": "2026-12-22T09:00:00Z",
		"from": "credentials", "to": "credentials"}},
	{localSeqKey, int64(math.MaxInt64)},
	{"author", commentAuthorDefault},
}

// uncountedKeySQL is uncountedKey over the key k of the document d.m.
var uncountedKeySQL = func() string {
	sql := `starts_with(k, '` + guardKeyPrefix + `')`
	for _, o := range ownMetadataKeys {
		sql += fmt.Sprintf(` OR (k = '%s' AND octet_length((d.m->k)::text) <= %d)`, o.key, jsonbTextBytes(o.longest))
	}
	return sql
}()

// uncountedLocalKeySQL is uncountedKeySQL and the keys the forge pull writes.
var uncountedLocalKeySQL = uncountedKeySQL + ` OR k = ANY('{` + strings.Join(forgeMetadataKeys, ",") + `}')`

// uncountedKey says whether the key k of a metadata document, with the value
// v, is ctx's own and does not count: a key of the guard, which no caller can
// write (stripGuardKeys), or one of ownMetadataKeys.
func uncountedKey(k string, v any) bool {
	for _, o := range ownMetadataKeys {
		if k == o.key {
			return jsonbTextBytes(v) <= jsonbTextBytes(o.longest)
		}
	}
	return strings.HasPrefix(k, guardKeyPrefix)
}

func countedMetadata(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if !uncountedKey(k, v) {
			out[k] = v
		}
	}
	return out
}

// jsonbTextBytes is octet_length(v::jsonb::text), 0 for an empty list or
// object: the size of a document no statement has met yet. PostgreSQL writes
// a space after each comma and colon, a character Go escapes by its own bytes,
// and a number in full — 1e308 takes 309.
func jsonbTextBytes(v any) int {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return 0 // no JSON document: the statement refuses it
	}
	text := strings.TrimSuffix(buf.String(), "\n")
	if text == "null" || text == "[]" || text == "{}" {
		return 0
	}
	n := 0
	for i := 0; i < len(text); {
		size, stored := 1, 1 // of the token at i: in Go's text, in PostgreSQL's
		switch c := text[i]; {
		case c == '"':
			size, stored = jsonStringBytes(text[i:])
		case c == ',' || c == ':':
			stored = 2
		case c == '-' || c >= '0' && c <= '9':
			for i+size < len(text) && strings.IndexByte("+-.eE0123456789", text[i+size]) >= 0 {
				size++
			}
			stored = numericTextBytes(text[i : i+size])
		}
		i, n = i+size, n+stored
	}
	return n
}

// jsonStringBytes measures the JSON string s begins with: its length in s, and
// in PostgreSQL's text, which escapes what JSON must escape and nothing else.
func jsonStringBytes(s string) (size, stored int) {
	for size = 1; s[size] != '"'; {
		switch {
		case s[size] != '\\':
			size, stored = size+1, stored+1
		case s[size+1] != 'u':
			size, stored = size+2, stored+2
		case s[size+2:size+4] == "00": // a control character
			size, stored = size+6, stored+6
		default: // U+2028, U+2029, U+FFFD
			size, stored = size+6, stored+3
		}
	}
	return size + 1, stored + 2
}

// numericTextBytes is the length of the JSON number num as a PostgreSQL
// numeric prints: no exponent, every digit written out.
func numericTextBytes(num string) int {
	unsigned := strings.TrimPrefix(num, "-")
	mantissa, exponent, _ := strings.Cut(strings.ToLower(unsigned), "e")
	exp, _ := strconv.Atoi(exponent)
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	n := max(len(digits)-len(fraction)+exp, 1)
	if scale := len(fraction) - exp; scale > 0 {
		n += 1 + scale
	}
	if digits != "" {
		n += len(num) - len(unsigned)
	}
	return n
}

// CheckUpsertBounds is the request's bound check of a store ahead of its write,
// for the gates of every store surface: a card must not promise what the
// confirm would refuse. It reads the stored block only when what the write
// sends is over a bound by itself. What a merge into the metadata of identical
// content adds up to, or the keys of ctx an issue keeps (keptIssueKeysSQL), is
// decided by the write alone.
func CheckUpsertBounds(ctx context.Context, q pgxdb.Rower, category, title, scope, typeName string, tags []string, metadata map[string]any) error {
	b := blockBoundsOf(ctx)
	if isIssueDomain(typeName) {
		metadata = stripIssueKeys(metadata) // as prepareUpsert does
	}
	sent := b.check(blockSizes{}, sizesOf(tags, metadata))
	if sent == nil {
		return nil
	}
	err := b.refusal(ctx, q, boundedWrite{tags: "$4::text[]", metadata: keptIssueKeysSQL("$5::jsonb", typeName)},
		`category = $1 AND title = $2 AND scope = $3 AND NOT is_archived`, category, title, scope, tags, metadata)
	if errors.Is(err, pgx.ErrNoRows) {
		return sent
	}
	var bound *BlockBoundError
	if err != nil && !errors.As(err, &bound) {
		return fmt.Errorf("store: block bounds: %w", err)
	}
	return err
}

// CheckUpdateBounds is the same check of an update of block, as a stage read
// it: on the tags and the metadata the update would leave, a metadata_merge
// applied as the statement applies it ((stored || set) - removed,
// updateMetadataExpr).
func CheckUpdateBounds(ctx context.Context, block *Block, d UpdateBlockData) error {
	stored := sizesOf(block.Tags, block.Metadata)
	after := stored
	if d.Tags != nil {
		after.tags = jsonbTextBytes(d.Tags)
	}
	switch {
	case d.Metadata != nil:
		after.metadata = jsonbTextBytes(countedMetadata(keptIssueKeys(block, d.Metadata, d.typeName())))
	case d.MetadataMerge != nil:
		set, drop := splitMetadataMerge(stripGuardKeys(d.MetadataMerge))
		merged := make(map[string]any, len(block.Metadata)+len(set))
		maps.Copy(merged, block.Metadata)
		maps.Copy(merged, set)
		for _, k := range drop {
			delete(merged, k)
		}
		after.metadata = jsonbTextBytes(countedMetadata(keptIssueKeys(block, merged, d.typeName())))
	}
	return blockBoundsOf(ctx).check(stored, after)
}
