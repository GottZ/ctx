// Block-type registry CRUD (WF T10, design/01 §5.1(c)/§5.4/§7-T10) against
// context_block_types (migration 072). Every MUTATION runs in ONE explicit
// transaction stamped with setTxActor + SetTxRequestID — the 072 audit
// trigger (audit_block_type_write) reads those GUCs; a plain pool.Exec would
// record via='sql' with api_key_id NULL on exactly the writes that switch
// visibility policy (provenance loss, §3.2 R1). Config validation does NOT
// live here: blocktype.DecodePolicy is the single authority and runs in the
// handler BEFORE these writes (422 with field path); this layer only owns
// row identity, the builtin/in-use delete guards and the audit attribution.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BlockTypeRow is one context_block_types row (wire shape of the manage
// type-* family; config stays raw JSON — the decoded Policy is a Go-internal
// resolution artifact, the API always shows what the row stores).
type BlockTypeRow struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Scope       string          `json:"scope"`
	DisplayName string          `json:"display_name"`
	Description string          `json:"description"`
	Builtin     bool            `json:"builtin"`
	IsDefault   bool            `json:"is_default"`
	Config      json.RawMessage `json:"config"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	UpdatedBy   *string         `json:"updated_by,omitempty"`
	// DisplacedThresholds is set by a write that restamped the row (issue
	// #651, point 2): the thresholds the row held for the model it was
	// stamped with before, which the write took off the row.
	DisplacedThresholds *DisplacedThresholds `json:"displaced_thresholds,omitempty"`
}

// DisplacedThresholds are the guard thresholds a type write took off its row
// when it stamped the row with another model (UpdateBlockType): they were
// cosines of Model's space. A _global row's values move into Model's
// calibration (types.<name>) when it has none for the type there
// (MovedToCalibration), so a rollback to Model decides with them again; a
// tenant's row's values do not — a calibration counts for every scope — and
// the answer is where they stand.
type DisplacedThresholds struct {
	// Model is the model the values were set under; "" = none was named.
	Model              string   `json:"model"`
	ThresholdDuplicate *float64 `json:"threshold_duplicate,omitempty"`
	ThresholdReview    *float64 `json:"threshold_review,omitempty"`
	MovedToCalibration bool     `json:"moved_to_calibration"`
}

// Sentinel errors the handler maps onto HTTP statuses.
var (
	// ErrBlockTypeExists — UNIQUE(name, scope) hit on create (409).
	ErrBlockTypeExists = errors.New("block type already exists")
	// ErrBlockTypeDefaultExists — the partial unique index uq_block_types_default
	// rejected a second is_default row per scope (409).
	ErrBlockTypeDefaultExists = errors.New("scope already has a default block type")
	// ErrBlockTypeBuiltin — delete guard: builtin rows are undeletable, always
	// (§5.1(c); their CONFIG is editable, that is the point of the registry).
	ErrBlockTypeBuiltin = errors.New("builtin block types cannot be deleted")
	// ErrBlockTypeConfigChanged — an update whose config was merged over the
	// row's stored config (BlockTypeUpdate.ExpectConfig) met another config:
	// a concurrent write changed the row after the merge read it (409).
	ErrBlockTypeConfigChanged = errors.New("block type config changed while this update was applied — read the type again and resend")
)

// BlockTypeInUseError — delete guard: blocks still reference the type. The
// count spans ALL rows (active + archived, §5.1(c) R1): an archived reference
// surviving the delete would resurface as an inexplicable orphan on unarchive.
type BlockTypeInUseError struct {
	Active   int
	Archived int
}

func (e *BlockTypeInUseError) Error() string {
	return fmt.Sprintf("block type is referenced by %d active and %d archived blocks", e.Active, e.Archived)
}

// RetrievalExcludedTypePredicate is the shared SQL fragment both embed-backfill
// pick queries (query.go Pfad A `backfillPending`, scheduler.go Pfad B
// `backfillOneEmbedding` — peek AND pick) AND-in, so a block whose TYPE carries
// retrieval policy 'excluded' never consumes an embed slot. Such a vector has
// NO consumer at all: every ranked path filters against the registry's
// visible-type allowlist (`ctx_rrf` p_types_visible, fed by
// blocktype.Set.VisibleTypes — 'excluded' is the one policy that is not in it),
// so the embedding is written once and then read by nobody.
//
// Vorfall 2026-07-25 (the wave trigger, three independent sightings): 33 Hermes
// "Compaction source" parts (type=checkpoint, ~36.5 kB each) saturated the CPU
// embed backend for hours, and the digest rebuild rewrites topic-map-private
// (type=system-meta, 73.7 kB ≈ ~32k real tokens) on EVERY boot → the
// content-change invalidation (then ClearEmbedding, today InvalidateEmbeddingTx)
// → ~60 min of CPU embed for a dead vector, recurring.
//
// The rule is the SQL function ctx_block_type_never_embedded(name, scope)
// (migration 176, issue #213; migration 175, issue #291, before it),
// deliberately conservative in the fail-safe direction — skipping an
// embedding is the destructive move (an unembedded block is FTS-only), so a
// block is skipped only when no reader whose registry decides about it could
// rank it. The registry rows it reads are R: the name's '_global' row, the
// row of the block's own scope and the rows of every scope of the tenant
// that owns the block's scope (context_tenant_scopes) — the set
// trg_block_retype (migration 174) reads. The block is never embedded when
// the name has at least one row in R and every row in R carries `excluded`:
//
//   - '_global' is the base every tenant inherits and stands for every reader
//     of another tenant without its own row of the name; only `= 'excluded'`
//     skips. Absent `retrieval.policy` decodes to full-pass
//     (blocktype.DecodePolicy), and 'damped'/'aggregate-to-parent' are
//     visible types (Set.VisibleTypes) — all of them stay embeddable.
//   - The owning tenant's rows: its keys resolve types by their home scope,
//     one of its scopes ("Overlay gewinnt", design/01 §5.4 / D6). A tenant-own
//     type (no '_global' row) that is excluded there is never embedded; an
//     overlay of the tenant that lifts a '_global' exclusion keeps the type
//     embeddable for that tenant's blocks.
//   - Rows of ANOTHER tenant are not read: a tenant's registry never decides
//     about another tenant's blocks (no write across the tenant boundary by
//     the reconcile, no oracle on another tenant's registry). A reader of
//     another tenant that may read the scope and holds its own visible row of
//     the same name ranks such blocks by full text only
//     (docs/multi-tenancy.md).
//   - A name without a row in R stays embeddable.
//
// The same function sets context_blocks.embed_excluded (trigger
// trg_block_embed_excluded, and the reconcile ReconcileEmbedExcluded after a
// registry change or a scope assignment), which keeps such blocks out of the
// pick indexes altogether (PendingPickSQL). This predicate stays the
// authority over the rows a pick reads: a block whose marker is not yet set
// (a change the reconcile has not reached) is filtered here row by row.
//
// Defined ONCE (design/04 §3.3 "je einmal definiert in Go-Konstanten") and
// interpolated into the call sites, exactly like its EmbedFailureExcludedPredicate
// sibling; it carries no bind parameters and references context_blocks.type_name
// and context_blocks.scope, so it composes into any query whose outer FROM is
// the bare (unaliased) context_blocks table.
//
// NOT covered on purpose (own waves): the re-embed migration worker
// (embed_cutover.go) keeps its own predicate.
const RetrievalExcludedTypePredicate = `
	AND NOT ctx_block_type_never_embedded(context_blocks.type_name, context_blocks.scope)`

const blockTypeCols = `id, name, scope, display_name, description, builtin, is_default, config, created_at, updated_at, updated_by`

func scanBlockType(row pgx.Row) (*BlockTypeRow, error) {
	bt := &BlockTypeRow{}
	err := row.Scan(&bt.ID, &bt.Name, &bt.Scope, &bt.DisplayName, &bt.Description,
		&bt.Builtin, &bt.IsDefault, &bt.Config, &bt.CreatedAt, &bt.UpdatedAt, &bt.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: scan block type: %w", err)
	}
	return bt, nil
}

// ListBlockTypes returns the registry rows visible to the caller's namespace
// set (K-T1: the tierOpen list/get gate admits, the HANDLER scopes — it
// passes ['_global'] ∪ own tenant namespace, never a caller-chosen scope).
func ListBlockTypes(ctx context.Context, pool *pgxpool.Pool, scopes []string) ([]BlockTypeRow, error) {
	rows, err := pool.Query(ctx,
		`SELECT `+blockTypeCols+` FROM context_block_types
		  WHERE scope = ANY($1::text[])
		  ORDER BY scope, name`, scopes)
	if err != nil {
		return nil, fmt.Errorf("store: list block types: %w", err)
	}
	defer rows.Close()

	out := make([]BlockTypeRow, 0)
	for rows.Next() {
		bt := BlockTypeRow{}
		if err := rows.Scan(&bt.ID, &bt.Name, &bt.Scope, &bt.DisplayName, &bt.Description,
			&bt.Builtin, &bt.IsDefault, &bt.Config, &bt.CreatedAt, &bt.UpdatedAt, &bt.UpdatedBy); err != nil {
			return nil, fmt.Errorf("store: list block types scan: %w", err)
		}
		out = append(out, bt)
	}
	return out, rows.Err()
}

// GetBlockType resolves one row by UUID or by name, constrained to the
// caller-visible namespace set (same 404-no-oracle shape as the T24 key
// paths: a foreign-scope row reads as "not found"). A name present in
// several visible scopes prefers the non-'_global' row (tier-2 shadowing
// order, inert while only _global rows exist).
func GetBlockType(ctx context.Context, pool *pgxpool.Pool, idOrName string, scopes []string) (*BlockTypeRow, error) {
	if IsFullUUID(idOrName) {
		return scanBlockType(pool.QueryRow(ctx,
			`SELECT `+blockTypeCols+` FROM context_block_types
			  WHERE id = $1::uuid AND scope = ANY($2::text[])`, idOrName, scopes))
	}
	return scanBlockType(pool.QueryRow(ctx,
		`SELECT `+blockTypeCols+` FROM context_block_types
		  WHERE name = $1 AND scope = ANY($2::text[])
		  ORDER BY (scope = '_global') LIMIT 1`, idOrName, scopes))
}

// BlockTypeWrite carries one create/update mutation. Config is the RAW JSONB
// envelope — already validated through blocktype.DecodePolicy by the caller.
type BlockTypeWrite struct {
	Name        string
	Scope       string
	DisplayName string
	Description string
	IsDefault   bool
	Config      json.RawMessage
	// StampGuardThresholds marks a write whose request names the guard
	// thresholds (blocktype.NamesGuardThresholds): the row is stamped with
	// the serving embedding model (stampThresholdsModel).
	StampGuardThresholds bool
}

// stampThresholdsModel reads, inside a type write's transaction, the model a
// write that names the guard thresholds stamps its row with (migration 202):
// the serving model, whose space the thresholds are cosines of. "" = no
// model is named (no pointer, or a schema before 202): the row carries no
// stamp, and its thresholds count while no model is named — as before 202.
// The stamp lives in the row's metadata, not in its config: an older binary
// decodes config strictly (blocktype.DecodePolicy) and would refuse the key.
// The model read is the one that serves at the commit: the write holds the
// stamp gate (embedmigration.ServingModelForStamp, issue #651, point 10),
// taken before it locks the row it writes.
func stampThresholdsModel(ctx context.Context, tx pgx.Tx) (string, error) {
	model, err := embedmigration.ServingModelForStamp(ctx, tx)
	if err != nil {
		return "", fmt.Errorf("store: block type: serving model for the thresholds stamp: %w", err)
	}
	return model, nil
}

// CreateBlockType inserts a non-builtin registry row inside an attributed
// transaction (audit via='api'). Unique violations map onto the sentinel
// errors above.
func CreateBlockType(ctx context.Context, pool *pgxpool.Pool, in BlockTypeWrite, by *string, requestID string) (*BlockTypeRow, error) {
	var bt *BlockTypeRow
	if err := pgxdb.Write(ctx, pool,
		pgxdb.Stages{Begin: "store: create block type begin", Commit: "store: create block type commit"},
		func(tx pgx.Tx) error {
			// The request's key first (issue #555, holdRequestKey): the row names a scope.
			if err := holdRequestKey(ctx, tx, in.Scope); err != nil {
				return err
			}
			if err := stampBlockTypeTx(ctx, tx, by, requestID); err != nil {
				return err
			}
			stamp := ""
			if in.StampGuardThresholds {
				var err error
				if stamp, err = stampThresholdsModel(ctx, tx); err != nil {
					return err
				}
			}
			var err error
			bt, err = scanBlockType(tx.QueryRow(ctx,
				`INSERT INTO context_block_types
				    (name, scope, display_name, description, builtin, is_default, config, updated_by, metadata)
				 VALUES ($1, $2, $3, $4, false, $5, $6::jsonb, $7::uuid,
				         CASE WHEN $8::text = '' THEN '{}'::jsonb ELSE jsonb_build_object('embed_model', $8::text) END)
				 RETURNING `+blockTypeCols,
				in.Name, in.Scope, in.DisplayName, in.Description, in.IsDefault, string(in.Config), by, stamp))
			if err != nil {
				return mapBlockTypeUnique(err)
			}
			return nil
		}); err != nil {
		return nil, err
	}
	return bt, nil
}

// BlockTypeUpdate carries the PATCH fields of type-update. nil = keep.
// Name/scope/builtin/is_default are deliberately NOT patchable in tier 1:
// name+scope are the row identity (builtin: immutable by doc §3.2), and an
// is_default swap is a two-row transaction that ships with a real consumer.
type BlockTypeUpdate struct {
	DisplayName *string
	Description *string
	Config      json.RawMessage // nil = keep
	// ExpectConfig is the stored config Config was computed from (issue #565:
	// the handlers merge the request's config over it). The update writes only
	// while the row still holds it — compared as jsonb in the UPDATE's own
	// WHERE, which READ COMMITTED re-checks against the newest row version
	// after a lock wait — and answers ErrBlockTypeConfigChanged otherwise, so
	// two merges of one row never lose one another's fields. nil = no
	// precondition.
	ExpectConfig json.RawMessage
	// GuardThresholdsNamed says which of the two guard thresholds the
	// request names (blocktype.GuardThresholdNames — the request's own part,
	// not the merged config). A write that names one binds the row's
	// thresholds to the serving model: the row is stamped with it
	// (stampThresholdsModel), and when that changes the stamp, a threshold
	// the request does not name is removed from the written config — it was
	// set under the other model (or under none) and would otherwise count
	// for this one; removed, the serving model's calibration answers for it.
	// While no model serves nothing is stamped and nothing removed. A write
	// that names neither keeps stamp and thresholds: changing a damping
	// factor after a cutover carries nothing over.
	GuardThresholdsNamed GuardThresholdNames
}

// GuardThresholdNames is which guard thresholds a type write names.
type GuardThresholdNames struct {
	Duplicate, Review bool
}

// anyNamed reports whether the write names at least one.
func (n GuardThresholdNames) anyNamed() bool { return n.Duplicate || n.Review }

// UpdateBlockType patches one row by id inside an attributed transaction.
// nil result = no row with that id in the given scopes (404-no-oracle).
func UpdateBlockType(ctx context.Context, pool *pgxpool.Pool, id string, scopes []string, in BlockTypeUpdate, by *string, requestID string) (*BlockTypeRow, error) {
	var bt *BlockTypeRow
	if err := pgxdb.Write(ctx, pool,
		pgxdb.Stages{Begin: "store: update block type begin", Commit: "store: update block type commit"},
		func(tx pgx.Tx) error {
			if err := stampBlockTypeTx(ctx, tx, by, requestID); err != nil {
				return err
			}

			set := []string{"updated_at = now()", "updated_by = $1::uuid"}
			args := []any{by}
			idx := 2
			if in.DisplayName != nil {
				set = append(set, fmt.Sprintf("display_name = $%d", idx))
				args = append(args, *in.DisplayName)
				idx++
			}
			if in.Description != nil {
				set = append(set, fmt.Sprintf("description = $%d", idx))
				args = append(args, *in.Description)
				idx++
			}
			named := in.GuardThresholdsNamed
			if in.Config == nil {
				named = GuardThresholdNames{} // nothing written, nothing bound
			}
			if in.Config != nil && !named.anyNamed() {
				set = append(set, fmt.Sprintf("config = $%d::jsonb", idx))
				args = append(args, string(in.Config))
				idx++
			}
			var prior *priorThresholds
			if named.anyNamed() {
				stamp, err := stampThresholdsModel(ctx, tx)
				if err != nil {
					return err
				}
				if stamp != "" {
					if prior, err = readPriorThresholds(ctx, tx, id, scopes, stamp); err != nil {
						return err
					}
				}
				// The row's old stamp is read in the UPDATE itself (the
				// right-hand side sees the row before it), under the row
				// lock the UPDATE takes. Without a serving model nothing is
				// stamped or removed: a first confirm that waited for this
				// write stamps the row, and one that a write of an older
				// release did not wait for has, and the row keeps its stamp.
				cfgIdx, stampIdx := idx, idx+1
				kept := fmt.Sprintf("$%d::jsonb", cfgIdx)
				bound := kept
				if !named.Duplicate {
					bound = "(" + bound + ") #- '{guard,threshold_duplicate}'"
				}
				if !named.Review {
					bound = "(" + bound + ") #- '{guard,threshold_review}'"
				}
				same := fmt.Sprintf("($%d::text = '' OR COALESCE(metadata->>'embed_model', '') = $%d::text)", stampIdx, stampIdx)
				set = append(set,
					fmt.Sprintf("config = CASE WHEN %s THEN %s ELSE %s END", same, kept, bound),
					fmt.Sprintf("metadata = CASE WHEN $%d::text = '' THEN metadata ELSE metadata || jsonb_build_object('embed_model', $%d::text) END", stampIdx, stampIdx))
				args = append(args, string(in.Config), stamp)
				idx += 2
			}
			args = append(args, id)
			idIdx := idx
			args = append(args, scopes)
			expect := ""
			if in.ExpectConfig != nil {
				expect = fmt.Sprintf(" AND config = $%d::jsonb", idIdx+2)
				args = append(args, string(in.ExpectConfig))
			}

			var err error
			bt, err = scanBlockType(tx.QueryRow(ctx, fmt.Sprintf(
				`UPDATE context_block_types SET %s
				  WHERE id = $%d::uuid AND scope = ANY($%d::text[])%s
				  RETURNING `+blockTypeCols,
				strings.Join(set, ", "), idIdx, idIdx+1, expect), args...))
			if err != nil {
				return err
			}
			if bt == nil && in.ExpectConfig != nil {
				// The row is there but holds another config: changed since the
				// merge read it. A row that is gone stays a 404.
				var exists bool
				if err := tx.QueryRow(ctx,
					`SELECT EXISTS (SELECT 1 FROM context_block_types WHERE id = $1::uuid AND scope = ANY($2::text[]))`,
					id, scopes).Scan(&exists); err != nil {
					return fmt.Errorf("store: update block type recheck: %w", err)
				}
				if exists {
					return ErrBlockTypeConfigChanged
				}
			}
			if bt == nil {
				return pgxdb.ErrRollback // not found — no audit row, rollback is a no-op
			}
			if prior != nil {
				if bt.DisplacedThresholds, err = displaceThresholds(ctx, tx, bt.Name, bt.Scope, prior); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
		if errors.Is(err, pgxdb.ErrRollback) {
			return nil, nil
		}
		return nil, err
	}
	return bt, nil
}

// priorThresholds are a type row's guard thresholds and stamp before a write
// that restamps it.
type priorThresholds struct {
	model    string
	dup, rev *float64
}

// readPriorThresholds locks the row the write updates (the UPDATE takes the
// same lock right after) and returns its thresholds and stamp when the write
// will restamp it with stamp and it holds a threshold — the values the write
// takes off the row (issue #651, point 2); nil otherwise.
func readPriorThresholds(ctx context.Context, tx pgx.Tx, id string, scopes []string, stamp string) (*priorThresholds, error) {
	p := &priorThresholds{}
	err := tx.QueryRow(ctx, `SELECT COALESCE(metadata->>'embed_model', ''),
		       CASE WHEN jsonb_typeof(config->'guard'->'threshold_duplicate') = 'number' THEN (config->'guard'->>'threshold_duplicate')::float8 END,
		       CASE WHEN jsonb_typeof(config->'guard'->'threshold_review') = 'number' THEN (config->'guard'->>'threshold_review')::float8 END
		  FROM context_block_types WHERE id = $1::uuid AND scope = ANY($2::text[]) FOR UPDATE`, id, scopes).Scan(&p.model, &p.dup, &p.rev)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: update block type: prior thresholds: %w", err)
	}
	if p.model == stamp || (p.dup == nil && p.rev == nil) {
		return nil, nil
	}
	return p, nil
}

// displaceThresholds records the thresholds a restamping write took off the
// row (issue #651, point 2): a value a row held for one model is gone from
// the row once it is written under another, and nothing said so. A _global
// row's values move into the calibration of the model they were set under
// (embedmigration.AddTypeCalibrationIfNone: when it has a calibration and no
// values of its own for the type), in the write's transaction — a rollback to
// that model decides with them again. A tenant's row's values stay out of it:
// a calibration counts for every scope. The answer names them either way.
func displaceThresholds(ctx context.Context, tx pgx.Tx, name, scope string, p *priorThresholds) (*DisplacedThresholds, error) {
	d := &DisplacedThresholds{Model: p.model, ThresholdDuplicate: p.dup, ThresholdReview: p.rev}
	if scope != GlobalScope || p.model == "" {
		return d, nil
	}
	moved, err := embedmigration.AddTypeCalibrationIfNone(ctx, tx, p.model, name,
		embedmigration.TypeCalibration{ThresholdDuplicate: p.dup, ThresholdReview: p.rev})
	if err != nil {
		return nil, fmt.Errorf("store: update block type: %w", err)
	}
	d.MovedToCalibration = moved
	return d, nil
}

// DeleteBlockType removes one row by id inside an attributed transaction.
// Guards (§5.1(c)), both checked in the SAME transaction as the delete:
// builtin ⇒ ErrBlockTypeBuiltin (always); referencing blocks — archived
// included — ⇒ *BlockTypeInUseError naming the split. A '_global' row counts
// the blocks of every scope; a tenant row only those of the scopes a block
// typed by it can live in (typeRefScopeFilter). found=false ⇒ no row with that
// id in the given scopes.
func DeleteBlockType(ctx context.Context, pool *pgxpool.Pool, id string, scopes []string, by *string, requestID string) (found bool, err error) {
	if err = pgxdb.Write(ctx, pool,
		pgxdb.Stages{Begin: "store: delete block type begin", Commit: "store: delete block type commit"},
		func(tx pgx.Tx) error {
			if err := stampBlockTypeTx(ctx, tx, by, requestID); err != nil {
				return err
			}

			var name, scope string
			var builtin bool
			err := tx.QueryRow(ctx,
				`SELECT name, scope, builtin FROM context_block_types
				  WHERE id = $1::uuid AND scope = ANY($2::text[]) FOR UPDATE`,
				id, scopes).Scan(&name, &scope, &builtin)
			if errors.Is(err, pgx.ErrNoRows) {
				// (false, nil) before the commit in the straight-line form —
				// pgxdb.ErrRollback keeps that a rollback instead of a commit.
				return pgxdb.ErrRollback
			}
			if err != nil {
				return fmt.Errorf("store: delete block type lookup: %w", err)
			}
			if builtin {
				found = true
				return ErrBlockTypeBuiltin
			}

			refSQL := `SELECT count(*) FILTER (WHERE NOT is_archived)::int,
			                  count(*) FILTER (WHERE is_archived)::int
			             FROM context_blocks WHERE type_name = $1`
			refArgs := []any{name}
			if scope != GlobalScope {
				refSQL += typeRefScopeFilter
				refArgs = append(refArgs, scope)
			}
			var active, archived int
			if err := tx.QueryRow(ctx, refSQL, refArgs...).Scan(&active, &archived); err != nil {
				return fmt.Errorf("store: delete block type ref count: %w", err)
			}
			if active > 0 || archived > 0 {
				found = true
				return &BlockTypeInUseError{Active: active, Archived: archived}
			}

			if _, err := tx.Exec(ctx, `DELETE FROM context_block_types WHERE id = $1::uuid`, id); err != nil {
				return fmt.Errorf("store: delete block type: %w", err)
			}
			return nil
		}); err != nil {
		if errors.Is(err, pgxdb.ErrRollback) {
			return false, nil
		}
		return found, err
	}
	return true, nil
}

// typeRefScopeFilter narrows the delete guard's reference count for a TENANT
// row ($2 = its scope) to the scopes a block typed by that row can live in. A
// tenant type is resolved by the HomeScope of the writing key (#112), so such a
// block lies in a scope some key homed in $2 may write — the
// writableBlockScopes set (handler/context_store.go) over every key with
// home_scope = $2: the home scope itself, 'shared' when the key holds it, and
// each write_scope the key may also read. Inactive keys count too, their
// blocks outlive them. A tenant-minted key stays inside its tenant (T22), but
// an operator-minted key can bridge into another tenant's scope, and a block
// it writes there references this row just the same — so that scope is
// counted. On top: every scope the row's tenant owns (context_tenant_scopes),
// and the row's own scope, which also covers a scope that is not registered.
// Everything outside the set is left out: a block in another tenant's scope
// that no key of this home scope can write carries a same-named type of its
// OWN tenant, and counting it would refuse a tenant the delete of its own
// unused type and answer it with a foreign block count (a cross-tenant
// existence and size oracle). Inside a bridged scope that exposure remains, and
// only an operator can open such a bridge. A '_global' row keeps the unfiltered
// count: every tenant's blocks resolve through it.
const typeRefScopeFilter = `
			    AND (scope = $2
			      OR scope IN (
			        SELECT o.scope FROM context_tenant_scopes t
			          JOIN context_tenant_scopes o ON o.tenant_id = t.tenant_id
			         WHERE t.scope = $2)
			      OR scope IN (
			        SELECT w.scope FROM context_api_keys k
			          CROSS JOIN LATERAL unnest(k.write_scopes) AS w(scope)
			         WHERE k.home_scope = $2 AND w.scope = ANY(k.allowed_scopes))
			      OR (scope = 'shared' AND EXISTS (
			        SELECT 1 FROM context_api_keys k
			         WHERE k.home_scope = $2 AND 'shared' = ANY(k.allowed_scopes))))`

// stampBlockTypeTx applies the audit attribution GUCs (settings.go:249-270
// pattern; third user after settings and backends).
func stampBlockTypeTx(ctx context.Context, tx pgx.Tx, by *string, requestID string) error {
	if err := setTxActor(ctx, tx, by); err != nil {
		return err
	}
	return SetTxRequestID(ctx, tx, requestID)
}

// mapBlockTypeUnique translates the two 23505 shapes onto sentinel errors.
func mapBlockTypeUnique(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		if pgErr.ConstraintName == "uq_block_types_default" {
			return ErrBlockTypeDefaultExists
		}
		return ErrBlockTypeExists
	}
	return err
}
