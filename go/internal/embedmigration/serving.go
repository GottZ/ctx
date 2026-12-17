package embedmigration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The serving pointer and the calibration of a model (migration 202).
//
// context_embed_models.serving names the model whose vectors the serving
// column context_blocks.embedding holds. Only the swap transactions of a
// re-embed migration write it (SwitchServing, from events.runConfirmSwapTx and
// runRollbackSwapTx), in the transaction that renames the columns and flips
// the backends, so the pointer never stands apart from the vectors. Migration
// 202 set it once from the migration rows; an installation that never
// migrated has none (not known).
//
// context_embed_models.calibration holds the cosine values measured for a
// model (Calibration). Every decision on an absolute cosine reads the values
// of the serving model, so a cutover and a rollback change them with the
// vectors, and no value measured on one model is applied to another.

// ErrServingModelNotRegistered refuses a switch of the pointer to a model the
// register does not hold: the swap transaction rolls back.
var ErrServingModelNotRegistered = errors.New("embedmigration: serving: the model is not registered in context_embed_models")

// SwitchServing makes model the serving model, inside the caller's
// transaction (the swap). Two statements: the unique index on the true rows
// is checked row by row, so the old row is cleared first.
func SwitchServing(ctx context.Context, tx pgx.Tx, model string) error {
	if _, err := tx.Exec(ctx, `UPDATE context_embed_models SET serving = false WHERE serving AND model_key <> $1`, model); err != nil {
		return fmt.Errorf("embedmigration: serving: clear: %w", err)
	}
	tag, err := tx.Exec(ctx, `UPDATE context_embed_models SET serving = true WHERE model_key = $1`, model)
	if err != nil {
		return fmt.Errorf("embedmigration: serving: set: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w (%q)", ErrServingModelNotRegistered, model)
	}
	return nil
}

// servingPointerSQL reads the pointer. A schema before migration 202 has no
// column: undefinedColumn tells the caller to derive as before.
const servingPointerSQL = `SELECT model_key FROM context_embed_models WHERE serving`

// servingPointer reads the pointer; ok is false when no row is set or the
// schema predates migration 202 (then the caller derives as before).
func servingPointer(ctx context.Context, q Querier) (model string, ok, column bool, err error) {
	err = q.QueryRow(ctx, servingPointerSQL).Scan(&model)
	var pe *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", false, true, nil
	case errors.As(err, &pe) && pe.Code == "42703":
		return "", false, false, nil
	case err != nil:
		return "", false, true, fmt.Errorf("embedmigration: serving pointer: %w", err)
	}
	return model, true, true, nil
}

// Calibration is the cosine values measured for one embedding model, the
// shape of context_embed_models.calibration. Only Guard is read by ctx today;
// Source names the measurement, for the operator.
type Calibration struct {
	Guard  *GuardCalibration `json:"guard,omitempty"`
	Source string            `json:"source,omitempty"`
}

// GuardCalibration is the duplicate guard's thresholds for the model: the
// default of every type, and per type where it differs.
type GuardCalibration struct {
	ThresholdDuplicate float64                    `json:"threshold_duplicate"`
	ThresholdReview    float64                    `json:"threshold_review"`
	Types              map[string]TypeCalibration `json:"types,omitempty"`
}

// TypeCalibration is one type's thresholds; a field left out takes the
// model's default.
type TypeCalibration struct {
	ThresholdDuplicate *float64 `json:"threshold_duplicate,omitempty"`
	ThresholdReview    *float64 `json:"threshold_review,omitempty"`
}

// ErrCalibrationInvalid refuses a calibration the guard could not use.
var ErrCalibrationInvalid = errors.New("embedmigration: calibration: guard thresholds must lie in (0, 1], with the review threshold at most the duplicate threshold, for the model and for every type")

// Validate checks a calibration before it is written.
func (c *Calibration) Validate() error {
	if c == nil || c.Guard == nil {
		return fmt.Errorf("%w: no guard section", ErrCalibrationInvalid)
	}
	ok := func(v float64) bool { return !math.IsNaN(v) && v > 0 && v <= 1 }
	g := c.Guard
	if !ok(g.ThresholdDuplicate) || !ok(g.ThresholdReview) || g.ThresholdReview > g.ThresholdDuplicate {
		return ErrCalibrationInvalid
	}
	for name, tc := range g.Types {
		dup, rev := g.ThresholdDuplicate, g.ThresholdReview
		if tc.ThresholdDuplicate != nil {
			dup = *tc.ThresholdDuplicate
		}
		if tc.ThresholdReview != nil {
			rev = *tc.ThresholdReview
		}
		if name == "" || !ok(dup) || !ok(rev) || rev > dup {
			return fmt.Errorf("%w (type %q)", ErrCalibrationInvalid, name)
		}
	}
	return nil
}

// SetCalibration writes the calibration of a registered model. It may change
// the serving model's values: the guard reads them at its next batch.
func SetCalibration(ctx context.Context, q Querier, model string, c *Calibration) error {
	if err := c.Validate(); err != nil {
		return err
	}
	body, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("embedmigration: calibration: %w", err)
	}
	tag, err := q.Exec(ctx, `UPDATE context_embed_models SET calibration = $2::jsonb WHERE model_key = $1`, model, string(body))
	if err != nil {
		return fmt.Errorf("embedmigration: calibration: update: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrModelNotRegistered
	}
	return nil
}

// ReadCalibration reads a model's calibration; nil when the model has none.
func ReadCalibration(ctx context.Context, q Querier, model string) (*Calibration, error) {
	var raw []byte
	err := q.QueryRow(ctx, `SELECT calibration FROM context_embed_models WHERE model_key = $1`, model).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrModelNotRegistered
	}
	if err != nil {
		return nil, fmt.Errorf("embedmigration: calibration: read: %w", err)
	}
	if raw == nil {
		return nil, nil
	}
	var c Calibration
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("embedmigration: calibration of %q: %w", model, err)
	}
	return &c, nil
}
