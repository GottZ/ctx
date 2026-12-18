package embedmigration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/jackc/pgx/v5"
)

// The serving pointer and the calibration of a model (migration 202).
//
// context_embed_models.serving names the model whose vectors the serving
// column context_blocks.embedding holds. The swap transactions of a re-embed
// migration write it (SwitchServing, from events.runConfirmSwapTx and
// runRollbackSwapTx), in the transaction that renames the columns and flips
// the backends, so the pointer never stands apart from the vectors; on a
// store that holds no vector, or whose vectors all carry one model's label,
// the operator names it (NameServing, issues #669 and #702). Migration 202
// set it once from the migration rows; an installation that never migrated
// has none (not known) until a swap or a naming writes it.
//
// context_embed_models.calibration holds the cosine values measured for a
// model (Calibration). Every decision on an absolute cosine reads the values
// of the serving model, so a cutover and a rollback change them with the
// vectors, and no value measured on one model is applied to another.

// ErrCalibrationModelNotRegistered refuses a calibration of a model the
// register does not hold.
var ErrCalibrationModelNotRegistered = errors.New("embedmigration: calibration: model_key is not registered in context_embed_models")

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

// servingColumnsSQL tells whether the register carries the columns of
// migration 202. It answers on every schema: a statement that names a missing
// column fails instead, and inside a transaction that failure aborts it —
// every later statement of the caller would fail with 25P02 (ServingModel
// runs in handler/backends_embed_space.go's write transaction, the guard batch
// reads the binding in its own). So the readers ask the catalog first.
const servingColumnsSQL = `SELECT EXISTS (SELECT 1 FROM pg_attribute
	WHERE attrelid = to_regclass('context_embed_models') AND attname = 'serving' AND NOT attisdropped)`

// servingColumns reports whether the schema has migration 202's columns.
func servingColumns(ctx context.Context, q Querier) (bool, error) {
	var ok bool
	if err := q.QueryRow(ctx, servingColumnsSQL).Scan(&ok); err != nil {
		return false, fmt.Errorf("embedmigration: serving columns: %w", err)
	}
	return ok, nil
}

// servingPointer reads the pointer; ok is false when no row is set or the
// schema predates migration 202 (then the caller derives as before).
func servingPointer(ctx context.Context, q Querier) (model string, ok bool, err error) {
	model, err = ReadServingModel(ctx, q)
	return model, model != "", err
}

// ReadServingModel reads the serving pointer alone: the model whose vectors
// the serving column holds, "" when none is named or the schema predates
// migration 202. The readers that need the name only — the stamps of the type
// and settings writes, the settings override layer, ServingModel — read
// nothing else, so a calibration that does not read cannot fail them.
func ReadServingModel(ctx context.Context, q Querier) (string, error) {
	ok, err := servingColumns(ctx, q)
	if err != nil || !ok {
		return "", err
	}
	var model string
	err = q.QueryRow(ctx, `SELECT model_key FROM context_embed_models WHERE serving`).Scan(&model)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("embedmigration: serving pointer: %w", err)
	}
	return model, nil
}

// Serving is the serving pointer and the calibration of the model it names.
type Serving struct {
	// Model is the serving model; "" = no pointer: no model is named (an
	// installation that never confirmed a migration since 202, or a schema
	// before it).
	Model string
	// Calibration is the model's calibration; nil = it has none, or the
	// stored one does not read (Unreadable).
	Calibration *Calibration
	// Unreadable says why a stored calibration of Model is not used: it does
	// not decode or validate (written past SetCalibration — by SQL, or by a
	// release of another shape). The guard treats the model as uncalibrated.
	Unreadable error
}

// ReadServing reads the pointer and the pointed model's calibration in one
// statement (after the catalog check), so the two come from one snapshot. A
// stored calibration that does not read is no error here: it is reported in
// Unreadable and the model counts as uncalibrated.
func ReadServing(ctx context.Context, q Querier) (Serving, error) {
	ok, err := servingColumns(ctx, q)
	if err != nil || !ok {
		return Serving{}, err
	}
	var s Serving
	var raw []byte
	err = q.QueryRow(ctx, `SELECT model_key, calibration FROM context_embed_models WHERE serving`).Scan(&s.Model, &raw)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Serving{}, nil
	case err != nil:
		return Serving{}, fmt.Errorf("embedmigration: serving pointer: %w", err)
	}
	if s.Calibration, err = decodeCalibration(s.Model, raw); err != nil {
		s.Calibration, s.Unreadable = nil, err
	}
	return s, nil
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
		return fmt.Errorf("%w (%q)", ErrCalibrationModelNotRegistered, model)
	}
	return nil
}

// ReadCalibration reads a model's calibration; nil when the model has none.
func ReadCalibration(ctx context.Context, q Querier, model string) (*Calibration, error) {
	var raw []byte
	err := q.QueryRow(ctx, `SELECT calibration FROM context_embed_models WHERE model_key = $1`, model).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w (%q)", ErrCalibrationModelNotRegistered, model)
	}
	if err != nil {
		return nil, fmt.Errorf("embedmigration: calibration: read: %w", err)
	}
	return decodeCalibration(model, raw)
}

// ErrCalibrationUnreadable marks a stored calibration that does not decode or
// does not validate — written past SetCalibration (by SQL, or by a release of
// another shape). It is never used: no threshold the guard decides by comes
// from it.
var ErrCalibrationUnreadable = errors.New("embedmigration: the stored calibration does not read — write it again (ctx admin embed-migration calibrate)")

// decodeCalibration reads a calibration column; NULL is no calibration, and
// so is an object without a guard section: nothing the guard could use. A
// value that does not decode, or whose thresholds SetCalibration would have
// refused, is ErrCalibrationUnreadable: a threshold of 0.1 written by hand
// must not archive.
func decodeCalibration(model string, raw []byte) (*Calibration, error) {
	if raw == nil {
		return nil, nil
	}
	var c Calibration
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%w (%q: %w)", ErrCalibrationUnreadable, model, err)
	}
	if c.Guard == nil {
		return nil, nil
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%w (%q: %w)", ErrCalibrationUnreadable, model, err)
	}
	return &c, nil
}

// AddTypeCalibrationIfNone adds tc as the values of typeName to model's guard
// calibration when the calibration has none for the type (issue #651, point
// 2), in q's transaction, with the register row locked for the read and the
// write: a calibration an operator writes at the same moment is never lost.
// It adds nothing — added false, no error — when the model is not
// registered, has no calibration (a type's values are no calibration by
// themselves) or one that does not read, already holds values for the type,
// or would not validate with them.
func AddTypeCalibrationIfNone(ctx context.Context, q Querier, model, typeName string, tc TypeCalibration) (added bool, err error) {
	var raw []byte
	err = q.QueryRow(ctx, `SELECT calibration FROM context_embed_models WHERE model_key = $1 FOR UPDATE`, model).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("embedmigration: calibration: read %s: %w", model, err)
	}
	c, derr := decodeCalibration(model, raw)
	// A calibration that does not read is the operator's to rewrite
	// (ReadServing reports it); none, or none for the guard, takes no type
	// values by themselves.
	if usable := derr == nil && c != nil && c.Guard != nil; !usable {
		return false, nil
	}
	if _, has := c.Guard.Types[typeName]; has {
		return false, nil
	}
	if c.Guard.Types == nil {
		c.Guard.Types = map[string]TypeCalibration{}
	}
	c.Guard.Types[typeName] = tc
	if valid := c.Validate() == nil; !valid {
		return false, nil // values the calibration cannot hold stay named in the answer only
	}
	// Written as one entry into the stored document, not as the decoded
	// calibration encoded again: a key this release does not know (written
	// by SQL, or by a later release during a rolling deploy) stays. A types
	// member of JSON null (written by SQL; it decodes as none) is none here
	// too: null || {…} is an array, which no read decodes (issue #660,
	// point 3).
	entry, err := json.Marshal(tc)
	if err != nil {
		return false, fmt.Errorf("embedmigration: calibration: %w", err)
	}
	if _, err := q.Exec(ctx, `UPDATE context_embed_models
		   SET calibration = jsonb_set(calibration, '{guard,types}',
		         COALESCE(NULLIF(calibration->'guard'->'types', 'null'::jsonb), '{}'::jsonb) || jsonb_build_object($2::text, $3::jsonb))
		 WHERE model_key = $1`, model, typeName, string(entry)); err != nil {
		return false, fmt.Errorf("embedmigration: calibration: update %s: %w", model, err)
	}
	return true, nil
}

// SetCalibrationIfNone writes c as model's calibration only where the model
// has none, in one statement — a calibration an operator writes at the same
// moment is never overwritten. written reports whether it wrote.
func SetCalibrationIfNone(ctx context.Context, q Querier, model string, c *Calibration) (written bool, err error) {
	if err := c.Validate(); err != nil {
		return false, err
	}
	body, err := json.Marshal(c)
	if err != nil {
		return false, fmt.Errorf("embedmigration: calibration: %w", err)
	}
	tag, err := q.Exec(ctx, `UPDATE context_embed_models SET calibration = $2::jsonb WHERE model_key = $1 AND calibration IS NULL`, model, string(body))
	if err != nil {
		return false, fmt.Errorf("embedmigration: calibration: update: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
