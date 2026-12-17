//go:build integration

package events

import (
	"context"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestRollbackNamesAnUncalibratedDestination (issue #651, point 15): a
// rollback is the way back and is not refused, but onto a from_model without
// calibration — 202 installed while a cutover from before it was still
// rollbackable gave only the pointed model one — the guard batch and the
// verdict pass decide nothing afterwards. The rollback says so in its
// answer.
func TestRollbackNamesAnUncalibratedDestination(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	defer resetCutoverFixture(t, pool)
	migID := seedConfirmReady(t, pool, 0)
	if err := embedmigration.SetCalibration(ctx, pool, migToModel, &embedmigration.Calibration{
		Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.995, ThresholdReview: 0.935}, Source: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	// The state of a cutover confirmed before 202: from_model without values.
	if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET calibration = NULL WHERE model_key = $1`, migFromModel); err != nil {
		t.Fatal(err)
	}
	res, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "uncalibrated destination test")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], migFromModel) || !strings.Contains(res.Warnings[0], "calibrat") {
		t.Errorf("rollback onto %s without calibration: warnings %q, want one naming the model and its missing calibration", migFromModel, res.Warnings)
	}
}
