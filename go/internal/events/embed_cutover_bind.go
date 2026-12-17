package events

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
)

// firstSwitchSource names where a model's calibration comes from when the
// first move of the serving pointer writes it (bindFirstSwitch).
const firstSwitchSource = "the guard thresholds in effect before the first re-embed cutover that named a serving model: the values ctx ships, measured on qwen3-embedding-8b — measure and write the model's own (docs/operations.md, migration 202)"

// bindFirstSwitch binds, inside a swap transaction and before the pointer
// moves (migration 202), the cosine values that were in effect while no
// model was named to the model the swap leaves.
//
// Until the pointer is first set nothing says which model the serving column
// holds, and every value resolves as before 202: a type row's own
// thresholds, stamped or not, else the shipped defaults. The first swap
// names the model those values were in effect for — leaving, the model whose
// vectors the column held until now, whatever its name. It gets the shipped
// thresholds as its calibration when it has none, and every type row that
// sets a threshold without a stamp is stamped with it. A rollback to it
// later restores exactly those values without a write, and the model the
// swap moves to applies its own calibration meanwhile. Once a model is named
// every value is bound already, and this does nothing.
//
// confirm: leaving = from_model; rollback: leaving = to_model.
func bindFirstSwitch(ctx context.Context, tx pgx.Tx, leaving string) error {
	s, err := embedmigration.ReadServing(ctx, tx)
	if err != nil {
		return fmt.Errorf("embed-cutover: bind the values of the first switch: %w", err)
	}
	if s.Model != "" {
		return nil
	}
	cal, err := embedmigration.ReadCalibration(ctx, tx, leaving)
	if err != nil {
		return fmt.Errorf("embed-cutover: bind the values of the first switch: %w", err)
	}
	if cal == nil {
		if err := embedmigration.SetCalibration(ctx, tx, leaving, &embedmigration.Calibration{
			Guard: blocktype.ShippedGuardCalibration(), Source: firstSwitchSource}); err != nil {
			return fmt.Errorf("embed-cutover: bind the values of the first switch: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE context_block_types
		   SET metadata = metadata || jsonb_build_object('embed_model', $1::text)
		 WHERE (config->'guard' ? 'threshold_duplicate' OR config->'guard' ? 'threshold_review')
		   AND NOT metadata ? 'embed_model'`, leaving); err != nil {
		return fmt.Errorf("embed-cutover: stamp the type thresholds of the first switch: %w", err)
	}
	return nil
}
