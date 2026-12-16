package embedmigration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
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
	ErrModelAlreadyRegistered = errors.New("embedmigration: register: model_key is already registered — a registered model's prefixes are part of its vector space and are not changed; register the other prefixes under a new model name and migrate to it")
	// ErrModelServedWithBuiltinPrefixes refuses prefixes for a model an
	// enabled backend serves today under an embed role: its stored vectors
	// were made with the built-in prefixes, and new ones would be made with
	// the registered ones — one model name, two spaces.
	ErrModelServedWithBuiltinPrefixes = errors.New("embedmigration: register: the model is served under an embed role today, with the built-in prefixes — its stored vectors were made with them; register the prefixes under a new model name and migrate to it (or register this one without prefixes)")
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
