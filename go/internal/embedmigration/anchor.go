package embedmigration

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
)

// The space check of the rows that supply a migration's vectors (harrier
// wave 1c, review finding M3 (c)). The endpoint probe tells two models apart
// on one endpoint, but it is judged against the operator's declaration
// (same_weights), which only create and confirm carry, and it says nothing
// about the vectors a row stored before it was probed. What binds every
// stored vector to one space is the space itself: a row may supply the
// migration's vectors once it embeds a block the migration already stored
// (an anchor) like the stored vector — the document under to_model's
// document prefix, as the arm embeds it — at a cosine from
// backends.EmbedEquivalenceThreshold on. A row that answers to_model's name
// with another model, another quantization beyond that threshold or another
// prefix fails it; the arm then pauses, and the confirm refuses.

// AnchorWindow is how many of the oldest blocks the anchor lookups read
// before they look at the whole table: the arm migrates the oldest blocks
// first, so the stored vectors of a running migration lie among them.
const AnchorWindow = 20000

// anchorCandidates bounds the blocks FindAnchor and FindSharedBlock look
// through for one the rows' trust admits after the scope floor (the SQL
// already keeps to the sensitivities the trust admits before the floor).
const anchorCandidates = 32

// anchorMaxBytes bounds the text of a block the checks embed (title and
// content): a few thousand tokens, which every embedding endpoint takes —
// a row with a smaller context than the one that stored the block would
// otherwise fail every check on a long one (harrier wave 1c review).
const anchorMaxBytes = 8192

// trustedSensitivities are the sensitivities every row of rows admits before
// a scope floor (a floor only raises them).
func trustedSensitivities(rows ...*backends.Backend) []string {
	var out []string
	for _, s := range backends.SensitivityLevels {
		ok := true
		for _, b := range rows {
			ok = ok && b.Trust.Allows(s)
		}
		if ok {
			out = append(out, string(s))
		}
	}
	return out
}

// Anchor is a block whose embedding_next holds a vector of to_model — stored
// by the migration's arm (or a reused abort's) — with what the arm embedded.
type Anchor struct {
	BlockID string
	// Required is the block's sensitivity after the scope floor: what the
	// row's trust admitted.
	Required backends.Sensitivity
	// Text is what the arm embedded: title, blank line, content.
	Text string
	Vec  []float32
}

// anchorWindowWhere picks stored vectors of $1 among the AnchorWindow oldest
// blocks; anchorWholeWhere among all, oldest first (it stops at the first
// ones, so it is cheap while anchors exist — whole is for a caller that knows
// they do: the migration counted a stored vector, or it is verified).
var (
	anchorWindowFrom = `(SELECT id FROM context_blocks ORDER BY created_at LIMIT ` + strconv.Itoa(AnchorWindow) + `) w JOIN context_blocks b ON b.id = w.id
		 WHERE b.embedding_next IS NOT NULL AND b.embed_model_next = $1 AND NOT b.is_archived`
	anchorWholeFrom = `context_blocks b
		 WHERE b.embedding_next IS NOT NULL AND b.embed_model_next = $1 AND NOT b.is_archived`
	// anchorFit keeps a candidate to the sensitivities the trust admits ($4)
	// and to a text the checks can send (anchorMaxBytes).
	anchorFit = ` AND b.sensitivity = ANY($4) AND octet_length(b.title) + octet_length(b.content) <= ` + strconv.Itoa(anchorMaxBytes)
)

// AnchorsExist reports whether the migration stored a vector of toModel —
// in the window, and with whole in the whole table. It reads no vector (a
// NULL test reads no TOAST).
func AnchorsExist(ctx context.Context, q Querier, toModel string, whole bool) (bool, error) {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+anchorWindowFrom+`)`, toModel).Scan(&ok); err != nil {
		return false, fmt.Errorf("embedmigration: anchors: %w", err)
	}
	if ok || !whole {
		return ok, nil
	}
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+anchorWholeFrom+`)`, toModel).Scan(&ok); err != nil {
		return false, fmt.Errorf("embedmigration: anchors: %w", err)
	}
	return ok, nil
}

// FindAnchor returns the oldest stored block of toModel whose block row b may
// see — b's trust admits the block's sensitivity after floor (the scope's
// sensitivity floor the arm applies when it sends the block): the space check
// sends a block's text only where the arm would send it. Blocks in exclude
// (the row's own stores before its check: a row is never its own anchor) are
// left out. It looks at the window first, with whole at the whole table when
// the window has none the row admits; it reads the text and the vector of
// that one block only. nil when there is none.
//
// The text is judged by the read that supplies it (review of #644): that
// read takes the block's sensitivity and scope with its text and vector and
// applies the trust check again, so a sensitivity raised or a scope moved
// after the lookup never sends text the row's trust does not admit. A block
// that changed so — or lost its vector — between the lookup and the read is
// passed over, and the lookup runs again; anchorRereads such blocks in a row
// are an error (the check is not made this time).
func FindAnchor(ctx context.Context, q Querier, toModel string, whole bool, b *backends.Backend,
	floor func(backends.Sensitivity, string) backends.Sensitivity, exclude []string) (*Anchor, error) {
	skip := append([]string{}, exclude...)
	notOwn := ` AND NOT (b.id::text = ANY($3))` + anchorFit + ` ORDER BY b.created_at LIMIT $2`
	for range anchorRereads {
		id, err := admittedAnchor(ctx, q, `SELECT b.id::text, b.sensitivity, b.scope FROM `+anchorWindowFrom+notOwn, toModel, skip, b, floor)
		if err != nil || (id == "" && !whole) {
			return nil, err
		}
		if id == "" {
			if id, err = admittedAnchor(ctx, q, `SELECT b.id::text, b.sensitivity, b.scope FROM `+anchorWholeFrom+notOwn, toModel, skip, b, floor); err != nil || id == "" {
				return nil, err
			}
		}
		a, err := readAnchor(ctx, q, id, toModel, b, floor)
		if err != nil || a != nil {
			return a, err
		}
		skip = append(skip, id)
	}
	return nil, fmt.Errorf("embedmigration: anchor: %d blocks changed between their lookup and the read of their text — the check is made at the next look", anchorRereads)
}

// anchorRereads bounds how many blocks FindAnchor passes over because they
// changed between its lookup and the read of their text.
const anchorRereads = 3

// readAnchor reads block id's text and vector with the sensitivity and scope
// they are judged by, in one statement; nil when the block no longer carries
// a live vector of toModel or b's trust no longer admits it after floor.
func readAnchor(ctx context.Context, q Querier, id, toModel string, b *backends.Backend,
	floor func(backends.Sensitivity, string) backends.Sensitivity) (*Anchor, error) {
	var sens, scope, title, content string
	var v pgvector.Vector
	err := q.QueryRow(ctx,
		`SELECT sensitivity, scope, title, content, embedding_next FROM context_blocks
		  WHERE id = $1::uuid AND embedding_next IS NOT NULL AND embed_model_next = $2 AND NOT is_archived`, id, toModel,
	).Scan(&sens, &scope, &title, &content, &v)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("embedmigration: anchor %s: %w", id, err)
	}
	s := backends.Sensitivity(sens)
	if floor != nil {
		s = floor(s, scope)
	}
	if !b.Trust.Allows(s) {
		return nil, nil
	}
	return &Anchor{BlockID: id, Required: s, Text: title + "\n\n" + content, Vec: v.Slice()}, nil
}

// admittedAnchor is the first of up to anchorCandidates candidate blocks
// (id, sensitivity, scope) b's trust admits after floor; "" when none.
func admittedAnchor(ctx context.Context, q Querier, sql, toModel string, exclude []string, b *backends.Backend,
	floor func(backends.Sensitivity, string) backends.Sensitivity) (string, error) {
	rows, err := q.Query(ctx, sql, toModel, anchorCandidates, exclude, trustedSensitivities(b))
	if err != nil {
		return "", fmt.Errorf("embedmigration: anchors: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, sens, scope string
		if err := rows.Scan(&id, &sens, &scope); err != nil {
			return "", fmt.Errorf("embedmigration: anchors: %w", err)
		}
		s := backends.Sensitivity(sens)
		if floor != nil {
			s = floor(s, scope)
		}
		if b.Trust.Allows(s) {
			return id, nil
		}
	}
	return "", rows.Err()
}

// SharedBlock is a live block two rows may both see, with what the arm
// embeds of it.
type SharedBlock struct {
	BlockID  string
	Required backends.Sensitivity
	Text     string
}

// FindSharedBlock returns the oldest live block with a vector that both a
// and b may see (each one's trust admits its sensitivity after floor) and
// whose text the checks can send — the block two rows embed to compare their
// spaces when no stored block of another configuration is one the row to
// check may see. It looks at the AnchorWindow oldest blocks first, then at
// the whole table; nil when there is none.
func FindSharedBlock(ctx context.Context, q Querier, a, b *backends.Backend,
	floor func(backends.Sensitivity, string) backends.Sensitivity) (*SharedBlock, error) {
	sens := trustedSensitivities(a, b)
	where := ` WHERE b.embedding IS NOT NULL AND NOT b.is_archived AND b.sensitivity = ANY($2)
		   AND octet_length(b.title) + octet_length(b.content) <= ` + strconv.Itoa(anchorMaxBytes) + ` ORDER BY b.created_at LIMIT $1`
	for _, from := range []string{
		`(SELECT id FROM context_blocks ORDER BY created_at LIMIT ` + strconv.Itoa(AnchorWindow) + `) w JOIN context_blocks b ON b.id = w.id`,
		`context_blocks b`,
	} {
		blk, err := sharedBlock(ctx, q, `SELECT b.id::text, b.sensitivity, b.scope, b.title, b.content FROM `+from+where, sens, a, b, floor)
		if err != nil || blk != nil {
			return blk, err
		}
	}
	return nil, nil
}

func sharedBlock(ctx context.Context, q Querier, sql string, sens []string, a, b *backends.Backend,
	floor func(backends.Sensitivity, string) backends.Sensitivity) (*SharedBlock, error) {
	rows, err := q.Query(ctx, sql, anchorCandidates, sens)
	if err != nil {
		return nil, fmt.Errorf("embedmigration: shared block: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw, scope, title, content string
		if err := rows.Scan(&id, &raw, &scope, &title, &content); err != nil {
			return nil, fmt.Errorf("embedmigration: shared block: %w", err)
		}
		s := backends.Sensitivity(raw)
		if floor != nil {
			s = floor(s, scope)
		}
		if a.Trust.Allows(s) && b.Trust.Allows(s) {
			return &SharedBlock{BlockID: id, Required: s, Text: title + "\n\n" + content}, nil
		}
	}
	return nil, rows.Err()
}

// SpaceCosine is the cosine between a row's vector of an anchor's text and
// the anchor's stored vector.
func SpaceCosine(a *Anchor, vec []float32) float64 {
	if len(vec) != len(a.Vec) {
		return 0
	}
	return cosine(vec, a.Vec)
}

// SameSpace reports whether a cosine of SpaceCosine places the row in the
// stored vectors' space: from backends.EmbedEquivalenceThreshold on, the
// threshold of the equivalence probe (two quantizations of one model measure
// from 0.997 on, two models far below 0.99).
func SameSpace(c float64) bool { return c >= backends.EmbedEquivalenceThreshold }
