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
	"github.com/GottZ/ctx/internal/instances"
	"github.com/GottZ/ctx/internal/store"
)

// firstSwitchSource names where a model's calibration comes from when the
// first move of the serving pointer writes it (bindFirstSwitch).
const firstSwitchSource = "the guard thresholds in effect before the first re-embed cutover that named a serving model: the values ctx ships, measured on qwen3-embedding-8b — measure and write the model's own (docs/operations.md, migration 202)"

// firstSwitchAudit is the action of the audit rows the stamps of the first
// switch leave (issue #651, point 8): the audit triggers know a changed row
// only as "set" (a setting) or "update" (a type), with the same old and new
// value here, and it read like a write that wrote the value again.
// firstSwitchAuditVia is what they record as the writer (metadata.via).
const (
	firstSwitchAudit    = "stamp"
	firstSwitchAuditVia = string(store.ViaCutover)
)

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
	if _, err := tx.Exec(ctx, `UPDATE context_settings
		   SET metadata = metadata || jsonb_build_object('embed_model', $1::text)
		 WHERE key = ANY($2::text[])
		   AND NOT metadata ? 'embed_model'`, leaving, config.CosineScaleKeys()); err != nil {
		return fmt.Errorf("embed-cutover: stamp the cosine-scale settings of the first switch: %w", err)
	}
	// The audit rows the two statements just left, in this transaction (their
	// created_at is its start) and with an unchanged value, get the kind, the
	// writer and the model of the stamp. No other transaction has seen them:
	// nothing of the history is rewritten.
	if _, err := tx.Exec(ctx, `UPDATE context_settings_audit
		   SET action = $1, metadata = metadata || jsonb_build_object('via', $2::text, 'embed_model', $3::text)
		 WHERE entity_type IN ('setting', 'block_type') AND created_at = now() AND action IN ('set', 'update')
		   AND old_value = new_value`, firstSwitchAudit, firstSwitchAuditVia, leaving); err != nil {
		return fmt.Errorf("embed-cutover: audit the stamps of the first switch: %w", err)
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
// instance (config.CosineEnvOverrides, migration 202) or of another one
// connected to the database (package instances, issue #651, point 5) sets a
// cosine-scale key: an environment value is bound to no model, it would apply
// to the new model's space after the swap.
var ErrConfirmCosineEnv = errors.New("embed-cutover: confirm: an environment variable sets a cosine of the embedding model's space, bound to no model — " +
	"write the value as a setting (ctx settings set <key> <value>: it is bound to the serving model) and remove the variable on every instance, then confirm again")

// ErrConfirmOlderInstance refuses a confirm beside a ctxd of a release that
// does not say what it is (package instances; issue #651, point 7). One from
// before migration 202 decides with the fixed 0.98 / 0.92 on whatever vectors
// the column holds, so after the confirm its guard archives by thresholds
// measured on another model; and none that old stamps, refuses an environment
// value or takes the locks this confirm relies on.
var ErrConfirmOlderInstance = errors.New("embed-cutover: confirm: another ctxd of an older release is connected to this database — " +
	"after the swap its guard may decide the new model's vectors with thresholds measured on another; stop it, then confirm again " +
	"(a session a lost host left behind ends with SELECT pg_terminate_backend(<pid>))")

// confirmOtherInstances refuses a confirm for what the other ctxd processes
// on the database would do after it. The preflight asks, and the swap again
// under its locks: the probes and the wait for the rounds leave time for an
// instance to start.
func confirmOtherInstances(ctx context.Context, q embedmigration.Querier) error {
	o, err := instances.ReadOthers(ctx, q)
	switch {
	case err != nil:
		return fmt.Errorf("embed-cutover: confirm: %w", err)
	case len(o.CosineEnv) > 0:
		return fmt.Errorf("%w (%s)", ErrConfirmCosineEnv, strings.Join(o.CosineEnv, "; "))
	case len(o.Older) > 0:
		return fmt.Errorf("%w (%s)", ErrConfirmOlderInstance, strings.Join(o.Older, "; "))
	case len(o.BeforeReference) > 0:
		return fmt.Errorf("embed-cutover: confirm: %w (%s)", embedmigration.ErrOlderArm, strings.Join(o.BeforeReference, "; "))
	}
	return nil
}

// rollbackInstanceWarnings names what of this instance and of the others
// (package instances) goes on deciding by another model's values after a
// rollback to fromModel (issue #651, points 5 and 7). The confirm refuses for
// it; the way back is not refused, its answer says it.
func rollbackInstanceWarnings(ctx context.Context, q embedmigration.Querier, fromModel string) ([]string, error) {
	var out []string
	o, err := instances.ReadOthers(ctx, q)
	env := o.CosineEnv
	if vars := config.CosineEnvOverrides(); len(vars) > 0 {
		env = append([]string{strings.Join(vars, ", ") + " set on this instance"}, env...)
	}
	if len(env) > 0 {
		out = append(out, fmt.Sprintf("%s: a cosine bound to no model, it applies to %s's space after the rollback — "+
			"write the value as a setting (it is bound to the serving model) and remove the variable on every instance", strings.Join(env, "; "), fromModel))
	}
	if len(o.Older) > 0 {
		out = append(out, fmt.Sprintf("%s: its guard may decide %s's vectors with thresholds measured on another model — stop it", strings.Join(o.Older, "; "), fromModel))
	}
	if err != nil {
		return out, fmt.Errorf("embed-cutover: rollback: %w", err)
	}
	return out, nil
}

// confirmPreflightBinding is the confirm's check of what binds the cosine
// values to the new model (migration 202): to_model's calibration, no
// environment value of a cosine-scale key, and no other instance that would
// decide without either (confirmOtherInstances). The from_model needs no
// calibration: while no model is named its values are bound by the first
// switch (bindFirstSwitch), and once one is named it is the serving model,
// bound already.
func confirmPreflightBinding(ctx context.Context, q embedmigration.Querier, toModel string) error {
	if vars := config.CosineEnvOverrides(); len(vars) > 0 {
		return fmt.Errorf("%w (%s)", ErrConfirmCosineEnv, strings.Join(vars, ", "))
	}
	if err := confirmOtherInstances(ctx, q); err != nil {
		return err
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
