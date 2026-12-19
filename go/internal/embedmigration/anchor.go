package embedmigration

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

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

// The lookups read their candidates (id, sensitivity, scope — no text) in
// pages, oldest first: candidatePage at first, each further page
// candidatePageGrowth times larger up to candidatePageMax. The SQL keeps to
// the sensitivities the rows' trust admits before the scope floor; the
// floor is applied to each candidate, and the lookups go on past the ones
// it rejects (review of #644: they stopped after the first 32, and a run of
// old blocks in a floored scope hid every admitted block behind it). The
// first page is the common case; a long run costs a few statements.
const (
	candidatePage       = 32
	candidatePageGrowth = 8
	candidatePageMax    = 16384
)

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
	// Scope is the block's scope, read with its text.
	Scope string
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
	// anchorFit keeps a candidate to the sensitivities the trust admits ($3)
	// and to a text the checks can send (anchorMaxBytes).
	anchorFit = ` AND b.sensitivity = ANY($3) AND octet_length(b.title) + octet_length(b.content) <= ` + strconv.Itoa(anchorMaxBytes)
	// textFits is the same limit on the read of the text: a block that grew
	// after its lookup is passed over.
	textFits = ` AND octet_length(title) + octet_length(content) <= ` + strconv.Itoa(anchorMaxBytes)
)

// firstAdmitted pages through the candidates sql selects — b.id::text,
// b.sensitivity, b.scope, b.created_at of context_blocks b, filtered by its
// WHERE; args are its parameters $1..$n, the page size is $n+1 and the
// keyset ($n+2, $n+3) — oldest first, and returns the id of the first one
// whose sensitivity after floor admit takes; "" when none is.
func firstAdmitted(ctx context.Context, q Querier, sql string, args []any,
	floor func(backends.Sensitivity, string) backends.Sensitivity, admit func(backends.Sensitivity) bool) (string, error) {
	n := len(args)
	first := sql + fmt.Sprintf(` ORDER BY b.created_at, b.id LIMIT $%d`, n+1)
	next := sql + fmt.Sprintf(` AND (b.created_at, b.id) > ($%d::timestamptz, $%d::uuid) ORDER BY b.created_at, b.id LIMIT $%d`, n+2, n+3, n+1)
	var afterAt time.Time
	var afterID string
	for page := candidatePage; ; page = min(page*candidatePageGrowth, candidatePageMax) {
		stmt, pargs := first, append(append([]any{}, args...), page)
		if afterID != "" {
			stmt, pargs = next, append(pargs, afterAt, afterID)
		}
		id, read, err := admittedOnPage(ctx, q, stmt, pargs, floor, admit, &afterAt, &afterID)
		if err != nil || id != "" || read < page {
			return id, err
		}
	}
}

// admittedOnPage reads one page of firstAdmitted: the admitted id, if any,
// and how many candidates it read; the last one read becomes the keyset.
func admittedOnPage(ctx context.Context, q Querier, stmt string, args []any,
	floor func(backends.Sensitivity, string) backends.Sensitivity, admit func(backends.Sensitivity) bool,
	afterAt *time.Time, afterID *string) (string, int, error) {
	rows, err := q.Query(ctx, stmt, args...)
	if err != nil {
		return "", 0, fmt.Errorf("embedmigration: candidate blocks: %w", err)
	}
	defer rows.Close()
	read := 0
	for rows.Next() {
		var id, sens, scope string
		var at time.Time
		if err := rows.Scan(&id, &sens, &scope, &at); err != nil {
			return "", read, fmt.Errorf("embedmigration: candidate blocks: %w", err)
		}
		read++
		*afterAt, *afterID = at, id
		s := backends.Sensitivity(sens)
		if floor != nil {
			s = floor(s, scope)
		}
		if admit(s) {
			return id, read, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", read, fmt.Errorf("embedmigration: candidate blocks: %w", err)
	}
	return "", read, nil
}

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
	notOwn := ` AND NOT (b.id::text = ANY($2))` + anchorFit
	for range anchorRereads {
		id, err := admittedAnchor(ctx, q, anchorWindowFrom+notOwn, toModel, skip, b, floor)
		if err != nil || (id == "" && !whole) {
			return nil, err
		}
		if id == "" {
			if id, err = admittedAnchor(ctx, q, anchorWholeFrom+notOwn, toModel, skip, b, floor); err != nil || id == "" {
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
// a live vector of toModel, its text grew past anchorMaxBytes (issue #650:
// the size the lookup held it to) or b's trust no longer admits it after
// floor.
func readAnchor(ctx context.Context, q Querier, id, toModel string, b *backends.Backend,
	floor func(backends.Sensitivity, string) backends.Sensitivity) (*Anchor, error) {
	var sens, scope, title, content string
	var v pgvector.Vector
	err := q.QueryRow(ctx,
		`SELECT sensitivity, scope, title, content, embedding_next FROM context_blocks
		  WHERE id = $1::uuid AND embedding_next IS NOT NULL AND embed_model_next = $2 AND NOT is_archived`+textFits, id, toModel,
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
	return &Anchor{BlockID: id, Scope: scope, Required: s, Text: title + "\n\n" + content, Vec: v.Slice()}, nil
}

// admittedAnchor is the oldest candidate block of from (stored vectors of
// toModel, not in exclude, of a sensitivity b's trust admits before the
// floor and a size the checks send) b's trust admits after floor; "" when
// none.
func admittedAnchor(ctx context.Context, q Querier, from, toModel string, exclude []string, b *backends.Backend,
	floor func(backends.Sensitivity, string) backends.Sensitivity) (string, error) {
	id, err := firstAdmitted(ctx, q, `SELECT b.id::text, b.sensitivity, b.scope, b.created_at FROM `+from,
		[]any{toModel, exclude, trustedSensitivities(b)}, floor, b.Trust.Allows)
	if err != nil {
		return "", fmt.Errorf("embedmigration: anchors: %w", err)
	}
	return id, nil
}

// SharedBlock is a live block two rows may both see, with what the arm
// embeds of it.
type SharedBlock struct {
	BlockID  string
	Scope    string // the block's scope, read with its text
	Required backends.Sensitivity
	Text     string
}

// FindSharedBlock returns the oldest live block with a vector that both a
// and b may see (each one's trust admits its sensitivity after floor) and
// whose text the checks can send — the block two rows embed to compare their
// spaces when no stored block of another configuration is one the row to
// check may see. It looks at the AnchorWindow oldest blocks first, then at
// the whole table; nil when there is none. Its candidates carry no text; the
// text is read with the sensitivity and scope it is judged by, as
// FindAnchor's.
func FindSharedBlock(ctx context.Context, q Querier, a, b *backends.Backend,
	floor func(backends.Sensitivity, string) backends.Sensitivity) (*SharedBlock, error) {
	both := func(s backends.Sensitivity) bool { return a.Trust.Allows(s) && b.Trust.Allows(s) }
	where := ` WHERE b.embedding IS NOT NULL AND NOT b.is_archived AND b.sensitivity = ANY($1)
		   AND NOT (b.id::text = ANY($2)) AND octet_length(b.title) + octet_length(b.content) <= ` + strconv.Itoa(anchorMaxBytes)
	skip := []string{}
	for range anchorRereads {
		var id string
		for _, from := range []string{
			`(SELECT id FROM context_blocks ORDER BY created_at LIMIT ` + strconv.Itoa(AnchorWindow) + `) w JOIN context_blocks b ON b.id = w.id`,
			`context_blocks b`,
		} {
			var err error
			if id, err = firstAdmitted(ctx, q, `SELECT b.id::text, b.sensitivity, b.scope, b.created_at FROM `+from+where,
				[]any{trustedSensitivities(a, b), skip}, floor, both); err != nil {
				return nil, fmt.Errorf("embedmigration: shared block: %w", err)
			}
			if id != "" {
				break
			}
		}
		if id == "" {
			return nil, nil
		}
		blk, err := readSharedBlock(ctx, q, id, floor, both)
		if err != nil || blk != nil {
			return blk, err
		}
		skip = append(skip, id)
	}
	return nil, fmt.Errorf("embedmigration: shared block: %d blocks changed between their lookup and the read of their text — the check is made at the next look", anchorRereads)
}

// readSharedBlock reads block id's text with the sensitivity and scope it is
// judged by, in one statement; nil when the block lost its vector, its text
// grew past anchorMaxBytes (issue #650: an edit keeps the serving vector
// while the indexes stand) or both no longer admit it after floor.
func readSharedBlock(ctx context.Context, q Querier, id string,
	floor func(backends.Sensitivity, string) backends.Sensitivity, both func(backends.Sensitivity) bool) (*SharedBlock, error) {
	var sens, scope, title, content string
	err := q.QueryRow(ctx,
		`SELECT sensitivity, scope, title, content FROM context_blocks WHERE id = $1::uuid AND embedding IS NOT NULL AND NOT is_archived`+textFits, id,
	).Scan(&sens, &scope, &title, &content)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("embedmigration: shared block %s: %w", id, err)
	}
	s := backends.Sensitivity(sens)
	if floor != nil {
		s = floor(s, scope)
	}
	if !both(s) {
		return nil, nil
	}
	return &SharedBlock{BlockID: id, Scope: scope, Required: s, Text: title + "\n\n" + content}, nil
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
