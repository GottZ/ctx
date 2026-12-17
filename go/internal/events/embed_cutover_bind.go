package events

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
)

// firstSwitchSource names where a model's calibration comes from when the
// first move of the serving pointer writes it (bindFirstSwitch).
const firstSwitchSource = "the guard thresholds in effect before the first re-embed cutover that named a serving model: the values ctx ships, measured on qwen3-embedding-8b — measure and write the model's own (docs/operations.md, migration 202)"

// firstSwitchAuditVia is what the settings audit records as the writer of
// the stamps the first switch puts on the cosine-scale rows (metadata.via):
// the row's value does not change, the audit trigger still writes a "set"
// row with the same old and new value (issue #651, point 8), and without it
// that row read like a write by SQL.
const firstSwitchAuditVia = string(store.ViaCutover)

// bindFirstSwitch binds, inside a swap transaction and before the pointer
// moves (migration 202), the cosine values that were in effect while no
// model was named to the model the swap leaves. It runs before the swap
// touches context_blocks (issue #651, point 3): it writes type rows, and a
// type delete holds its row while it reads context_blocks.
//
// Until the pointer is first set nothing says which model the serving column
// holds, and every value resolves as before 202: a type row's own
// thresholds, stamped or not, else the shipped defaults. The first swap
// names the model those values were in effect for — leaving, the model whose
// vectors the column held until now, whatever its name. It gets the shipped
// thresholds as its calibration when it has none, and every type row that
// sets a threshold without a stamp is stamped with it, and so is every
// settings row of a cosine-scale key (config.CosineScaleKeys) without one, in
// every scope. A rollback to it
// later restores exactly those values without a write, and the model the
// swap moves to applies its own calibration meanwhile. Once a model is named
// every value is bound already, and this does nothing.
//
// confirm: leaving = from_model; rollback: leaving = to_model.
func bindFirstSwitch(ctx context.Context, tx pgx.Tx, leaving string) error {
	model, err := embedmigration.ReadServingModel(ctx, tx)
	if err != nil {
		return fmt.Errorf("embed-cutover: bind the values of the first switch: %w", err)
	}
	if model != "" {
		return nil
	}
	if _, err := embedmigration.SetCalibrationIfNone(ctx, tx, leaving, &embedmigration.Calibration{
		Guard: blocktype.ShippedGuardCalibration(), Source: firstSwitchSource}); err != nil {
		return fmt.Errorf("embed-cutover: bind the values of the first switch: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE context_block_types
		   SET metadata = metadata || jsonb_build_object('embed_model', $1::text)
		 WHERE (config->'guard' ? 'threshold_duplicate' OR config->'guard' ? 'threshold_review')
		   AND NOT metadata ? 'embed_model'`, leaving); err != nil {
		return fmt.Errorf("embed-cutover: stamp the type thresholds of the first switch: %w", err)
	}
	// The audit trigger writes a "set" row per stamped settings row, with the
	// same old and new value; the via marks it as this stamp (point 8), and
	// the transaction's own via is put back after it.
	var via string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(current_setting('ctx.audit_via', true), ''), set_config('ctx.audit_via', $1, true)`,
		firstSwitchAuditVia).Scan(&via, new(string)); err != nil {
		return fmt.Errorf("embed-cutover: audit via of the first switch: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE context_settings
		   SET metadata = metadata || jsonb_build_object('embed_model', $1::text)
		 WHERE key = ANY($2::text[])
		   AND NOT metadata ? 'embed_model'`, leaving, config.CosineScaleKeys()); err != nil {
		return fmt.Errorf("embed-cutover: stamp the cosine-scale settings of the first switch: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('ctx.audit_via', $1, true)`, via); err != nil {
		return fmt.Errorf("embed-cutover: audit via of the first switch: %w", err)
	}
	return nil
}

// ErrConfirmModelNotCalibrated refuses a confirm onto a model without
// calibration (migration 202): after the swap every cosine value ctx decides
// on would have to come from another model's space. The guard would decide
// nothing until one is written; the confirm asks for it before.
var ErrConfirmModelNotCalibrated = errors.New("embed-cutover: confirm: to_model has no calibration — the guard thresholds of the new space have not been measured and written; " +
	"write them first (ctx admin embed-migration calibrate <model> --file <calibration.json>, or manage embed-migration-calibrate; docs/operations.md, migration 202), then confirm again")

// ErrConfirmCosineEnv refuses a confirm while an environment variable of this
// instance sets a cosine-scale key (config.CosineEnvOverrides, migration
// 202): an environment value is bound to no model, it would apply to the new
// model's space after the swap.
var ErrConfirmCosineEnv = errors.New("embed-cutover: confirm: an environment variable sets a cosine of the embedding model's space, bound to no model — " +
	"write the value as a setting (ctx settings set <key> <value>: it is bound to the serving model) and remove the variable on every instance, then confirm again")

// confirmPreflightBinding is the confirm's check of what binds the cosine
// values to the new model (migration 202): to_model's calibration, and no
// environment value of a cosine-scale key. The from_model needs no
// calibration: while no model is named its values are bound by the first
// switch (bindFirstSwitch), and once one is named it is the serving model,
// bound already.
func confirmPreflightBinding(ctx context.Context, q embedmigration.Querier, toModel string) error {
	if vars := config.CosineEnvOverrides(); len(vars) > 0 {
		return fmt.Errorf("%w (%s)", ErrConfirmCosineEnv, strings.Join(vars, ", "))
	}
	cal, err := embedmigration.ReadCalibration(ctx, q, toModel)
	if errors.Is(err, embedmigration.ErrCalibrationUnreadable) {
		return fmt.Errorf("%w: %w", ErrConfirmModelNotCalibrated, err)
	}
	if err != nil {
		return fmt.Errorf("embed-cutover: confirm: calibration of to_model: %w", err)
	}
	if cal == nil {
		return fmt.Errorf("%w (to_model %q)", ErrConfirmModelNotCalibrated, toModel)
	}
	return nil
}
