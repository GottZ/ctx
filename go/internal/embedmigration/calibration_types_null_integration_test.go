//go:build integration

package embedmigration_test

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestAddTypeCalibrationTakesATypesMemberOfNullAsNone (issue #660, point 3):
// a calibration written by SQL can carry "types": null. It reads (a nil map,
// no per-type values), so a type write that restamps a _global row moves the
// row's values into it — and the merge took the JSON null as a value:
// null || {"<type>": …} is the array [null, {…}], and the next read of the
// calibration failed as unreadable, the guard paused for the serving model.
// A member of null counts as none, like a missing one.
func TestAddTypeCalibrationTakesATypesMemberOfNullAsNone(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	const model = "null-types"
	if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
		ModelKey: model, Family: "test", NativeDims: 1024, StoredDims: 1024}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_models
		   SET calibration = '{"guard":{"threshold_duplicate":0.98,"threshold_review":0.92,"types":null},"source":"by hand"}'::jsonb
		 WHERE model_key = $1`, model); err != nil {
		t.Fatal(err)
	}
	if c, err := embedmigration.ReadCalibration(ctx, pool, model); err != nil || c == nil || c.Guard == nil {
		t.Fatalf("fixture: the calibration with types null reads as %+v, %v; want it readable", c, err)
	}

	dup, rev := 0.95, 0.9
	added, err := embedmigration.AddTypeCalibrationIfNone(ctx, pool, model, "tuned",
		embedmigration.TypeCalibration{ThresholdDuplicate: &dup, ThresholdReview: &rev})
	if err != nil || !added {
		t.Fatalf("AddTypeCalibrationIfNone = %v, %v; want added", added, err)
	}
	c, err := embedmigration.ReadCalibration(ctx, pool, model)
	if err != nil {
		var raw string
		_ = pool.QueryRow(ctx, `SELECT calibration::text FROM context_embed_models WHERE model_key = $1`, model).Scan(&raw)
		t.Fatalf("the calibration after the type's values were added does not read: %v\nstored: %s", err, raw)
	}
	tc, ok := c.Guard.Types["tuned"]
	if !ok || tc.ThresholdDuplicate == nil || *tc.ThresholdDuplicate != dup || tc.ThresholdReview == nil || *tc.ThresholdReview != rev {
		t.Errorf("types.tuned = %+v (present %v), want 0.95 / 0.9", tc, ok)
	}
	if c.Source != "by hand" || c.Guard.ThresholdDuplicate != 0.98 || c.Guard.ThresholdReview != 0.92 {
		t.Errorf("the rest of the calibration changed: %+v / %+v", c, c.Guard)
	}
}
