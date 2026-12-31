package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// PackExportQuery selects what one export of a pack reads: the live blocks of
// one scope, narrowed by the filters, at or below the ceiling.
type PackExportQuery struct {
	// Scope is the one scope the pack is taken from.
	Scope string
	// Ceiling is the level the export admits, with the floors of the caller's
	// read scopes, as a search takes it (SearchSensitivityCeiling).
	Ceiling SearchSensitivityCeiling
	// Filters; an empty one does not filter. Tags is an overlap, TagsAll a
	// containment.
	Tags, TagsAll []string
	Category      string
	Types         []string
	// UntrustedTypes are the type names the caller's registry marks
	// untrusted; a block of one stays out, as does one re-typed out of one.
	UntrustedTypes []string
	// DerivedTypes and IssueTypes are the type names that stay out unless the
	// export admits them; the caller passes none for a kind it admits. With
	// DerivedTypes set, a block with a provenance stays out as well.
	DerivedTypes, IssueTypes []string
	// TrustJudgedApart are the types whose untrusted mark does not keep a
	// block out, because another rule of the export judges them (the derived
	// types, which have a flag of their own).
	TrustJudgedApart []string
	// OutwardScopes are the scopes in which the other end of a link, or a
	// parent, may lie outside the pack: the caller's read scopes. Such an end
	// is a live block at or below the ceiling. The snapshot hands out every
	// link and parent with such an end and says which they are (Outside,
	// ParentOutside); whether they travel or are counted is the export's.
	OutwardScopes []string
}

// PackExportBlock is one block as a pack carries it.
type PackExportBlock struct {
	ID, Category, Title, Content string
	Type, Sensitivity, Parent    string
	Tags                         []string
	CreatedAt, UpdatedAt         pgtype.Timestamptz
	// Metadata is the column as PostgreSQL writes it, every key included.
	Metadata []byte
	// ParentOutside says that Parent is no block of the pack: a block of the
	// outward scopes.
	ParentOutside bool
}

// PackExportLink is one row of context_dream_links (Dream) or of
// context_structural_links. Confidence and RawConfidence are the columns as
// text, which is their shortest spelling.
type PackExportLink struct {
	Dream                     bool
	Source, Target            string
	Relationship              string
	Confidence, RawConfidence string
	Pinned                    bool
	Rationale                 *string
	DreamVersion              int
	Origin                    string
	Metadata                  []byte
	CreatedAt                 pgtype.Timestamptz
	// Outside says that one end of the link is no block of the pack: a block
	// of the outward scopes.
	Outside bool
}

// PackExportSnapshot is one read-only snapshot of the store that an export
// reads its blocks, its counts and its links from, so that the three agree.
type PackExportSnapshot struct {
	tx   pgx.Tx
	args []any
	// At is the time of the snapshot.
	At time.Time
	// InstanceID is context_instance.instance_id.
	InstanceID string
}

// packSelected is the selection of an export over the row alias a, before the
// ceiling and the kinds that stay out: $1 scope, $3 tags, $4 tags_all,
// $5 category, $6 types.
func packSelected(a string) string {
	return strings.ReplaceAll(`({a}.scope = $1 AND NOT {a}.is_archived
		AND ($3::text[] IS NULL OR {a}.tags && $3::text[])
		AND ($4::text[] IS NULL OR {a}.tags @> $4::text[])
		AND ($5::text = '' OR {a}.category = $5::text)
		AND ($6::text[] IS NULL OR {a}.type_name = ANY($6::text[])))`, "{a}", a)
}

// packLeftOut names why a selected row stays out of the pack, NULL for a row
// that goes in: $2 the admitted levels, $7 untrusted types, $8 derived types,
// $9 issue types, $12 the types the untrusted mark of a type row is not asked
// for. The names are the codes of internal/packexport.
//
// A type is untrusted by the caller's registry ($7) or by a type row of the
// block's own scope, of a scope of the tenant that owns it, or of _global:
// the rule of trg_block_retype (migration 174). The rows are asked as well
// because the caller's registry is the one of its home scope, and a server
// admin exports the scope of another tenant.
func packLeftOut(a string) string {
	return strings.ReplaceAll(`(CASE
		WHEN NOT ({a}.sensitivity = ANY($2::text[])) THEN 'above_ceiling'
		WHEN COALESCE({a}.untrusted_origin, '') <> '' OR {a}.type_name = ANY($7::text[]) OR (
			NOT ({a}.type_name = ANY($12::text[])) AND EXISTS (
				SELECT 1 FROM context_block_types bt
				 WHERE bt.name = {a}.type_name AND bt.config->'retrieval'->'untrusted' = 'true'::jsonb
				   AND (bt.scope IN ('_global', {a}.scope)
				        OR bt.scope IN (SELECT o.scope FROM context_tenant_scopes b
				                          JOIN context_tenant_scopes o ON o.tenant_id = b.tenant_id
				                         WHERE b.scope = {a}.scope)))) THEN 'untrusted_origin'
		WHEN {a}.type_name = ANY($8::text[]) OR (cardinality($8::text[]) > 0 AND COALESCE({a}.metadata, '{}'::jsonb) ? 'provenance') THEN 'derived_block'
		WHEN {a}.type_name = ANY($9::text[]) THEN 'issue_domain'
	END)`, "{a}", a)
}

func packIn(a string) string {
	return "(" + packSelected(a) + " AND " + packLeftOut(a) + " IS NULL)"
}

// packOutward is a block outside the pack that a link or a parent of the pack
// may name: live, in one of the outward scopes ($10) and at or below the
// ceiling there ($11).
func packOutward(a string) string {
	return strings.ReplaceAll(`({a}.scope = ANY($10::text[]) AND {a}.sensitivity = ANY($11::text[]) AND NOT {a}.is_archived)`, "{a}", a)
}

// WithPackExportSnapshot runs fn over one repeatable-read snapshot for q.
func WithPackExportSnapshot(ctx context.Context, pool *pgxpool.Pool, q PackExportQuery, fn func(*PackExportSnapshot) error) error {
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	return pgxdb.WriteOpts(ctx, pool, opts, pgxdb.Stages{Begin: "store: pack export: begin", Commit: "store: pack export: end of the snapshot"}, func(tx pgx.Tx) error {
		snap := &PackExportSnapshot{tx: tx, args: q.args()}
		if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&snap.At); err != nil {
			return fmt.Errorf("store: pack export: snapshot time: %w", err)
		}
		var err error
		if snap.InstanceID, _, err = LoadInstanceIdentity(ctx, tx); err != nil {
			return err
		}
		return fn(snap)
	})
}

// args are the binds every statement of the snapshot shares. The ceiling is
// two binds per place a block may lie: the levels at or below it, and none of
// them for a scope whose floor is above it.
func (q PackExportQuery) args() []any {
	none := []string{}
	levels, admitted := q.Ceiling.ceilingBinds(append([]string{q.Scope}, q.OutwardScopes...))
	packLevels := none
	if slices.Contains(admitted, q.Scope) {
		packLevels = levels
	}
	outward := none
	for _, s := range q.OutwardScopes {
		if slices.Contains(admitted, s) {
			outward = append(outward, s)
		}
	}
	list := func(v []string) any {
		if len(v) == 0 {
			return nil
		}
		return v
	}
	orNone := func(v []string) []string {
		if v == nil {
			return none
		}
		return v
	}
	return []any{q.Scope, packLevels, list(q.Tags), list(q.TagsAll), q.Category, list(q.Types),
		orNone(q.UntrustedTypes), orNone(q.DerivedTypes), orNone(q.IssueTypes), outward, levels, orNone(q.TrustJudgedApart)}
}

// LeftOut counts by code the selected blocks that stay out of the pack.
func (s *PackExportSnapshot) LeftOut(ctx context.Context) (map[string]int, error) {
	rows, err := s.tx.Query(ctx, `SELECT reason, count(*) FROM (
		SELECT `+packLeftOut("a")+` AS reason FROM context_blocks a WHERE `+packSelected("a")+`
		   AND $10::text[] IS NOT NULL AND $11::text[] IS NOT NULL
	) x WHERE reason IS NOT NULL GROUP BY reason`, s.args...)
	if err != nil {
		return nil, fmt.Errorf("store: pack export: left out: %w", err)
	}
	out := map[string]int{}
	var reason string
	var n int
	_, err = pgx.ForEachRow(rows, []any{&reason, &n}, func() error {
		out[reason] = n
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("store: pack export: left out: %w", err)
	}
	return out, nil
}

// Blocks hands fn the blocks of the pack in the order of their ids. A parent
// is named when it is a block of the pack or one an outward link could name
// (ParentOutside).
func (s *PackExportSnapshot) Blocks(ctx context.Context, fn func(PackExportBlock) error) error {
	rows, err := s.tx.Query(ctx, `SELECT a.id::text, a.category, a.title, a.content, COALESCE(a.type_name, ''), a.sensitivity,
		COALESCE(p.id::text, ''), p.id IS NOT NULL AND NOT `+packIn("p")+`,
		COALESCE(a.tags, '{}'), a.created_at, a.updated_at, COALESCE(a.metadata, '{}')::text
		FROM context_blocks a
		LEFT JOIN context_blocks p ON p.id = a.parent_id AND (`+packIn("p")+` OR `+packOutward("p")+`)
		WHERE `+packIn("a")+` ORDER BY a.id`, s.args...)
	if err != nil {
		return fmt.Errorf("store: pack export: blocks: %w", err)
	}
	var b PackExportBlock
	_, err = pgx.ForEachRow(rows, []any{&b.ID, &b.Category, &b.Title, &b.Content, &b.Type, &b.Sensitivity, &b.Parent, &b.ParentOutside,
		&b.Tags, &b.CreatedAt, &b.UpdatedAt, &b.Metadata}, func() error {
		return fn(b)
	})
	if err != nil {
		return fmt.Errorf("store: pack export: blocks: %w", err)
	}
	return nil
}

// packLinkEnds is the rule of a link's ends over the rows s and t: both in
// the pack, or one in the pack and the other an outward block.
var packLinkEnds = `((` + packIn("s") + ` AND (` + packIn("t") + ` OR ` + packOutward("t") + `))
	OR (` + packIn("t") + ` AND ` + packOutward("s") + `))`

// Links hands fn the links of the pack: the dream links in the order of
// their ends, then the structural links in the order of their ends and
// classes.
func (s *PackExportSnapshot) Links(ctx context.Context, fn func(PackExportLink) error) error {
	dream := PackExportLink{Dream: true}
	rows, err := s.tx.Query(ctx, `SELECT l.source_block_id::text, l.target_block_id::text, l.relationship,
		l.confidence::text, l.raw_confidence::text, l.pinned, l.rationale, l.dream_version,
		COALESCE(l.metadata, '{}')::text, l.created_at, NOT (`+packIn("s")+` AND `+packIn("t")+`)
		FROM context_dream_links l
		JOIN context_blocks s ON s.id = l.source_block_id
		JOIN context_blocks t ON t.id = l.target_block_id
		WHERE `+packLinkEnds+` ORDER BY l.source_block_id, l.target_block_id`, s.args...)
	if err != nil {
		return fmt.Errorf("store: pack export: dream links: %w", err)
	}
	_, err = pgx.ForEachRow(rows, []any{&dream.Source, &dream.Target, &dream.Relationship, &dream.Confidence,
		&dream.RawConfidence, &dream.Pinned, &dream.Rationale, &dream.DreamVersion, &dream.Metadata, &dream.CreatedAt, &dream.Outside}, func() error {
		return fn(dream)
	})
	if err != nil {
		return fmt.Errorf("store: pack export: dream links: %w", err)
	}
	var structural PackExportLink
	rows, err = s.tx.Query(ctx, `SELECT l.source_block_id::text, l.target_block_id::text, l.link_class, l.origin,
		COALESCE(l.metadata, '{}')::text, l.created_at, NOT (`+packIn("s")+` AND `+packIn("t")+`)
		FROM context_structural_links l
		JOIN context_blocks s ON s.id = l.source_block_id
		JOIN context_blocks t ON t.id = l.target_block_id
		WHERE `+packLinkEnds+` ORDER BY l.source_block_id, l.target_block_id, l.link_class`, s.args...)
	if err != nil {
		return fmt.Errorf("store: pack export: structural links: %w", err)
	}
	_, err = pgx.ForEachRow(rows, []any{&structural.Source, &structural.Target, &structural.Relationship,
		&structural.Origin, &structural.Metadata, &structural.CreatedAt, &structural.Outside}, func() error {
		return fn(structural)
	})
	if err != nil {
		return fmt.Errorf("store: pack export: structural links: %w", err)
	}
	return nil
}

// PackExportAction is the context_access_log action of an export. It is the
// action of the read budget (CheckRateLimitByAction), so an export spends of
// the budget it is checked against.
const PackExportAction = "query"

// BookPackExport records that the key started an export, with meta as the
// row's metadata (what was asked for: name, scope, ceiling, flags). It is
// written before the answer, as the row of a graph read is, because the read
// rate limit counts it: the key's next request must find it. One row for an
// export, none for its blocks. A key deleted since it authenticated is
// ErrRequestKeyGone, and nothing is exported for it.
func BookPackExport(ctx context.Context, pool *pgxpool.Pool, apiKeyID string, meta []byte) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), blockReadInsertTimeout)
	defer cancel()
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_access_log (api_key_id, block_id, action, metadata, principal_id)
		 VALUES ($1::uuid, NULL, $2, $3::jsonb,
		         (SELECT k.principal_id FROM context_api_keys k WHERE k.id = $1::uuid))`,
		apiKeyID, PackExportAction, meta,
	); err != nil {
		return fmt.Errorf("store: book pack export: %w", requestKeyGoneOr(err))
	}
	return nil
}
