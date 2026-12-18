package embedmigration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// The embedding model register (context_embed_models, migrations 114 and
// 200) is the identity of a vector space: a migration names its models there,
// and the instruction prefixes a model is used with live in its row. Every
// ctxd reads the register into its backend pool snapshot (backends.Pool.Reload,
// re-read on the register's NOTIFY); every embed call takes the prefixes of the
// model it calls from there (embed.PrefixFor). RegisterModel is the operator's
// way in (manage embed-migration-register, `ctx admin embed-migration
// register`), ListModels its view.

// Bounds of a register row's text fields. A prefix is an instruction of a few
// dozen to a few hundred bytes (the harrier card's query prefix is 86); the
// bound keeps a pasted document from becoming a prefix that would precede
// every embedded text.
const (
	maxModelKeyBytes = 256
	maxFamilyBytes   = 256
	maxPrefixBytes   = 4096
)

// Register refusals, each a caller error surfaced verbatim (400, the
// duplicate 409).
var (
	ErrModelKeyInvalid        = errors.New("embedmigration: register: model_key is required, without leading or trailing white space, at most 256 bytes — it is the model string the backends send")
	ErrModelFamilyInvalid     = errors.New("embedmigration: register: family is required, at most 256 bytes")
	ErrModelDimsInvalid       = errors.New("embedmigration: register: native_dims and stored_dims must be positive and stored_dims at most native_dims")
	ErrModelPrefixTooLong     = errors.New("embedmigration: register: a prefix is at most 4096 bytes")
	ErrModelAlreadyRegistered = errors.New("embedmigration: register: model_key is already registered — a registered model's prefixes are part of its vector space and are not changed; register the other prefixes under a new model name and migrate to it (create and confirm with same_weights: the endpoint probe then expects one model under both names). " +
		"Its quantization and notes are corrected by a register that names the row's family, dimensions, Matryoshka flag and prefixes as they are (ctx admin embed-migration models shows them)")
	// ErrModelServedWithBuiltinPrefixes refuses prefixes for a model an
	// enabled backend serves today under an embed role: its stored vectors
	// were made with the built-in prefixes, and new ones would be made with
	// the registered ones — one model name, two spaces.
	ErrModelServedWithBuiltinPrefixes = errors.New("embedmigration: register: the model is served under an embed role today, with the built-in prefixes — its stored vectors were made with them; register the prefixes under a new model name and migrate to it with same_weights (or register this one without prefixes)")
	// ErrModelHasStoredVectors refuses a document prefix other than ctx's
	// built-in one for a model whose name stored vectors carry, served by a
	// row today or not (PR #638 review): they were made with the built-in
	// document prefix while the model had no register row, and the next row
	// that serves the model would embed new blocks under the registered one
	// — two spaces under one name, and the backfill leaves the old vectors as
	// they are.
	ErrModelHasStoredVectors = errors.New("embedmigration: register: stored vectors carry this model name — they were made with ctx's built-in document prefix (the model had no register row), and another document prefix would put a second space under the name; " +
		"register the prefixes under a new model name and migrate to it, or register this one with the built-in document prefix (document_prefix absent or null; a query prefix is fine)")
)

// ModelParams is one register row as the operator names it. A nil prefix
// leaves the column NULL: ctx's built-in prefix of that side. An empty
// prefix is no prefix.
type ModelParams struct {
	ModelKey       string
	Family         string
	NativeDims     int
	StoredDims     int
	Matryoshka     bool
	Quantization   *string
	Notes          *string
	QueryPrefix    *string
	DocumentPrefix *string
}

// RegisteredModel is one register row as stored.
type RegisteredModel struct {
	ModelKey       string    `json:"model_key"`
	Family         string    `json:"family"`
	NativeDims     int       `json:"native_dims"`
	StoredDims     int       `json:"stored_dims"`
	Matryoshka     bool      `json:"matryoshka"`
	Quantization   *string   `json:"quantization"`
	Notes          *string   `json:"notes"`
	QueryPrefix    *string   `json:"query_prefix"`
	DocumentPrefix *string   `json:"document_prefix"`
	RegisteredAt   time.Time `json:"registered_at"`
}

// validate checks the row before any read or write.
func (p ModelParams) validate() error {
	if p.ModelKey == "" || p.ModelKey != strings.TrimSpace(p.ModelKey) || len(p.ModelKey) > maxModelKeyBytes {
		return ErrModelKeyInvalid
	}
	if strings.TrimSpace(p.Family) == "" || len(p.Family) > maxFamilyBytes {
		return ErrModelFamilyInvalid
	}
	if p.NativeDims <= 0 || p.StoredDims <= 0 || p.StoredDims > p.NativeDims {
		return ErrModelDimsInvalid
	}
	for _, pre := range []*string{p.QueryPrefix, p.DocumentPrefix} {
		if pre != nil && len(*pre) > maxPrefixBytes {
			return ErrModelPrefixTooLong
		}
	}
	return nil
}

// RegisterModel inserts one register row. Insert only: a row that exists is
// refused (ErrModelAlreadyRegistered), its prefixes are never changed through
// this path — the vectors stored under the model were made with them. servedBy
// names the backends that serve the model under an embed role today (the
// caller reads them from its pool snapshot); prefixes for such a model are
// refused (ErrModelServedWithBuiltinPrefixes), a row without prefixes is not.
// The row's NOTIFY (migration 200) reloads every ctxd's backend pool; the
// caller reloads its own synchronously.
func RegisterModel(ctx context.Context, q Querier, p ModelParams, servedBy []string) (*RegisteredModel, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	if (p.QueryPrefix != nil || p.DocumentPrefix != nil) && len(servedBy) > 0 {
		return nil, fmt.Errorf("%w (served by %s)", ErrModelServedWithBuiltinPrefixes, strings.Join(servedBy, ", "))
	}
	var m RegisteredModel
	err := q.QueryRow(ctx,
		`INSERT INTO context_embed_models
		     (model_key, family, native_dims, stored_dims, matryoshka, quantization, notes, query_prefix, document_prefix)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 ON CONFLICT (model_key) DO NOTHING
		 RETURNING `+registeredModelCols,
		p.ModelKey, p.Family, p.NativeDims, p.StoredDims, p.Matryoshka, p.Quantization, p.Notes, p.QueryPrefix, p.DocumentPrefix,
	).Scan(m.scanTargets()...)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrModelAlreadyRegistered
		}
		return nil, fmt.Errorf("embedmigration: register: insert: %w", err)
	}
	return &m, nil
}

// CorrectRegisteredModel is register on a model that is registered already
// (issue #666, point 7): when the request names the row's identity — family,
// both dimensions, the Matryoshka flag and both prefixes, NULL for NULL — it
// writes the descriptive fields the request gives (quantization, notes) where
// they differ, and returns the row with corrected true. Nothing it writes
// touches the vector space: ctx reads neither field when it embeds, compares
// or migrates. The register keeps what migration 114 seeded for
// qwen3-embedding-8b (Q4_K_M, the CPU sidecar of the time) until the
// operator corrects it. A request of another identity, or one that changes
// nothing, corrects nothing (false, nil): RegisterModel then refuses it as
// before (ErrModelAlreadyRegistered). The caller runs it in the register's
// transaction, like RegisterModel; invalid params are refused first.
func CorrectRegisteredModel(ctx context.Context, q Querier, p ModelParams) (*RegisteredModel, bool, error) {
	if err := p.validate(); err != nil {
		return nil, false, err
	}
	if p.Quantization == nil && p.Notes == nil {
		return nil, false, nil
	}
	var m RegisteredModel
	err := q.QueryRow(ctx,
		`UPDATE context_embed_models
		    SET quantization = COALESCE($6, quantization), notes = COALESCE($7, notes)
		  WHERE model_key = $1 AND family = $2 AND native_dims = $3 AND stored_dims = $4 AND matryoshka = $5
		    AND query_prefix IS NOT DISTINCT FROM $8 AND document_prefix IS NOT DISTINCT FROM $9
		    AND ((($6)::text IS NOT NULL AND quantization IS DISTINCT FROM $6)
		      OR (($7)::text IS NOT NULL AND notes IS DISTINCT FROM $7))
		 RETURNING `+registeredModelCols,
		p.ModelKey, p.Family, p.NativeDims, p.StoredDims, p.Matryoshka, p.Quantization, p.Notes, p.QueryPrefix, p.DocumentPrefix,
	).Scan(m.scanTargets()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("embedmigration: register: correct: %w", err)
	}
	return &m, true, nil
}

// CheckStoredVectors is register's look at the vectors stored under the
// model's name (PR #638 review): a document prefix other than ctx's built-in
// one is refused while any block carries a vector labeled with the name —
// in the serving column, in embedding_next, or in embedding_old between a
// confirm and its cleanup, archived blocks included (a restored block brings
// its vector back). The query prefix stays free: the stored documents do not
// depend on it. Invalid params are refused as RegisterModel refuses them,
// before any read; a model that is registered already is left to the insert
// (ErrModelAlreadyRegistered).
//
// Cost: one EXISTS over context_blocks without an index on the labels. It
// stops at the first vector under the name; without one it reads the whole
// heap (about 13 GB at 10 million blocks of today's row width). The caller
// runs it before its register transaction, on the pool: inside, it would
// hold context_blocks while the lock on context_backends waits, the opposite
// order of the cutover's swap (deadlock). It runs only for a document prefix
// other than the built-in one. A row that started serving the model after
// this read and stored a vector before the register's lock is seen there by
// the served-by check, unless it was gone again by then.
//
// The look is one read-only transaction that holds context_blocks in ACCESS
// SHARE mode from its first statement on (review of #644): the probe of
// embedding_old and the scan see one set of columns, and a confirm's or a
// rollback's column swap (ACCESS EXCLUSIVE) waits for its end — on the pool,
// a swap that committed between the two statements moved the model's
// vectors to a column the scan did not read. It takes no other lock and
// ends before the register's transaction.
func CheckStoredVectors(ctx context.Context, db pgxdb.Beginner, p ModelParams) error {
	if err := p.validate(); err != nil {
		return err
	}
	if p.DocumentPrefix == nil || *p.DocumentPrefix == embed.PrefixDocument.Builtin() {
		return nil
	}
	return pgxdb.Read(ctx, db, pgxdb.Stages{Begin: "embedmigration: register: begin the look at the stored vectors",
		Commit: "embedmigration: register: end the look at the stored vectors"}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE context_blocks IN ACCESS SHARE MODE`); err != nil {
			return fmt.Errorf("embedmigration: register: hold the columns of context_blocks: %w", err)
		}
		var registered bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_embed_models WHERE model_key = $1)`, p.ModelKey).Scan(&registered); err != nil {
			return fmt.Errorf("embedmigration: register: read the register: %w", err)
		}
		if registered {
			return nil
		}
		stored, err := vectorsStoredUnder(ctx, tx, p.ModelKey)
		if err != nil {
			return err
		}
		if stored {
			return ErrModelHasStoredVectors
		}
		return nil
	})
}

// vectorsStoredUnder reports whether a block carries a vector labeled model
// in the serving column, in embedding_next, or in embedding_old while that
// column exists (between a confirm and its cleanup).
func vectorsStoredUnder(ctx context.Context, q Querier, model string) (bool, error) {
	var hasOld bool
	if err := q.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'context_blocks'::regclass
		   AND attname = 'embed_model_old' AND attnum > 0 AND NOT attisdropped)`).Scan(&hasOld); err != nil {
		return false, fmt.Errorf("embedmigration: register: column probe: %w", err)
	}
	where := `(embedding IS NOT NULL AND embed_model = $1) OR (embedding_next IS NOT NULL AND embed_model_next = $1)`
	if hasOld {
		where += ` OR (embedding_old IS NOT NULL AND embed_model_old = $1)`
	}
	var stored bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_blocks WHERE `+where+`)`, model).Scan(&stored); err != nil {
		return false, fmt.Errorf("embedmigration: register: stored vectors: %w", err)
	}
	return stored, nil
}

// ListModels reads the whole register, ordered by model_key. The register
// holds one row per model, never one per block.
func ListModels(ctx context.Context, q Querier) ([]RegisteredModel, error) {
	rows, err := q.Query(ctx, `SELECT `+registeredModelCols+` FROM context_embed_models ORDER BY model_key`)
	if err != nil {
		return nil, fmt.Errorf("embedmigration: list models: %w", err)
	}
	defer rows.Close()
	out := []RegisteredModel{}
	for rows.Next() {
		var m RegisteredModel
		if err := rows.Scan(m.scanTargets()...); err != nil {
			return nil, fmt.Errorf("embedmigration: list models: scan: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embedmigration: list models: %w", err)
	}
	return out, nil
}

const registeredModelCols = `model_key, family, native_dims, stored_dims, matryoshka, quantization, notes, query_prefix, document_prefix, registered_at`

func (m *RegisteredModel) scanTargets() []any {
	return []any{&m.ModelKey, &m.Family, &m.NativeDims, &m.StoredDims, &m.Matryoshka,
		&m.Quantization, &m.Notes, &m.QueryPrefix, &m.DocumentPrefix, &m.RegisteredAt}
}

// ServingModel is the model the serving vector column holds: the register's
// serving pointer (migration 202, written by the swap transactions and, on a
// store whose vectors, if any, all carry the model's label, by NameServing).
// Without a pointer — an installation
// that never confirmed a migration since 202 nor named its model, or a schema
// before it — the latest migration row as
// before: its to_model once it is done, its from_model in every other status
// (pending to verifying: the swap has not happened; aborted, rolled_back: it
// did not stay). ok is false when neither says: the column's model is then
// whatever the embed rows name, and nothing here knows it.
func ServingModel(ctx context.Context, q Querier) (string, bool, error) {
	if model, ok, err := servingPointer(ctx, q); err != nil || ok {
		return model, ok, err
	}
	var status, from, to string
	err := q.QueryRow(ctx,
		`SELECT status, from_model, to_model FROM context_embed_migrations ORDER BY created_at DESC LIMIT 1`,
	).Scan(&status, &from, &to)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("embedmigration: serving model: %w", err)
	}
	if Status(status) == StatusDone {
		return to, true, nil
	}
	return from, true, nil
}

// ErrModelNotRegistered refuses a register change of a model without a row.
var ErrModelNotRegistered = errors.New("embedmigration: query prefix: model_key is not registered")

// ErrModelQueryPrefixServed refuses a query prefix change of a model a backend
// row serves under an embed role: from the cutover on, the model embeds the
// queries of a live corpus, and the query side changes with the operator's
// next request; the change is meant for the time before the cutover (or
// after a rollback), when no row serves it yet.
var ErrModelQueryPrefixServed = errors.New("embedmigration: query prefix: the model serves queries under an embed role — its query prefix is changed only before the cutover, while no row serves it")

// SetQueryPrefix changes the query prefix of a registered model that no row
// serves under an embed or dream-embed role (servedBy, read by the caller
// from its pool snapshot): nil sets the column back to NULL (the built-in
// prefix), "" is no prefix. Only the query side may change: the stored
// documents of the model (embedding_next during a migration) do not depend on
// it, and the embed cache keys on the prefix text (embedcache.HashKey), so no
// cached vector of the old prefix answers under the new one. The document
// prefix stays as registered — a change of it would mix two spaces in the
// stored vectors. The row's NOTIFY reloads every ctxd's pool.
func SetQueryPrefix(ctx context.Context, q Querier, model string, prefix *string, servedBy []string) (*RegisteredModel, error) {
	if prefix != nil && len(*prefix) > maxPrefixBytes {
		return nil, ErrModelPrefixTooLong
	}
	if len(servedBy) > 0 {
		return nil, fmt.Errorf("%w (served by %s)", ErrModelQueryPrefixServed, strings.Join(servedBy, ", "))
	}
	var m RegisteredModel
	err := q.QueryRow(ctx,
		`UPDATE context_embed_models SET query_prefix = $2 WHERE model_key = $1 RETURNING `+registeredModelCols,
		model, prefix,
	).Scan(m.scanTargets()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrModelNotRegistered
	}
	if err != nil {
		return nil, fmt.Errorf("embedmigration: query prefix: update: %w", err)
	}
	return &m, nil
}

// PrefixWarnings names what looks like a quoting mistake in a prefix: a
// backslash followed by n where a line break was meant (a shell's single
// quotes keep it two characters; the CLI shows it as \\n).
func PrefixWarnings(query, document *string) []string {
	var out []string
	for _, p := range []struct {
		side string
		v    *string
	}{{"query_prefix", query}, {"document_prefix", document}} {
		if p.v != nil && strings.Contains(*p.v, `\n`) {
			out = append(out, p.side+` holds a backslash followed by n, not a line break — if a line break was meant, pass it as one ($'…' in bash and zsh, \n inside JSON)`)
		}
	}
	return out
}
