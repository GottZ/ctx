//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestTypeWriteKeepsTheValuesOfTheModelItRestamps (issue #651, point 2): a
// type row holds one value per (type, scope). Stamped with the model a
// confirm left (0.95 / 0.90), then written under the next model naming only
// the duplicate threshold, the row lost both values of the left model —
// after a rollback that model's defaults applied, and the answer said
// nothing. A _global row's values now move into the left model's
// calibration (types.<name>) when it has none for the type, in the write's
// transaction, and the answer names them; a tenant row's values are named
// only.
func TestTypeWriteKeepsTheValuesOfTheModelItRestamps(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, m := range []string{"dp-left", "dp-next"} {
		if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
			ModelKey: m, Family: "test", NativeDims: 1024, StoredDims: 1024}, nil); err != nil {
			t.Fatal(err)
		}
		if err := embedmigration.SetCalibration(ctx, pool, m, &embedmigration.Calibration{Guard: blocktype.ShippedGuardCalibration()}); err != nil {
			t.Fatal(err)
		}
	}
	serve := func(m string) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return embedmigration.SwitchServing(ctx, tx, m) }); err != nil {
			t.Fatal(err)
		}
	}
	// A key this release does not know, written by hand: it stays (review L2).
	if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET calibration = calibration || '{"note":"by hand"}'::jsonb
		|| jsonb_build_object('guard', calibration->'guard' || '{"measured_at":"2026-12-16"}'::jsonb) WHERE model_key = 'dp-left'`); err != nil {
		t.Fatal(err)
	}
	serve("dp-left")
	ids := map[string]string{}
	for _, c := range []struct{ name, scope string }{{"dp-tuned", store.GlobalScope}, {"dp-tenant-tuned", "dp-tenant"}} {
		bt, err := store.CreateBlockType(ctx, pool, store.BlockTypeWrite{Name: c.name, Scope: c.scope,
			Config:               json.RawMessage(`{"v":1,"guard":{"check":true,"candidate":true,"threshold_duplicate":0.95,"threshold_review":0.9}}`),
			StampGuardThresholds: true}, nil, "")
		if err != nil {
			t.Fatalf("create %s: %v", c.name, err)
		}
		ids[c.name] = bt.ID
	}
	serve("dp-next")
	update := func(name, scope string) *store.BlockTypeRow {
		t.Helper()
		bt, err := store.UpdateBlockType(ctx, pool, ids[name], []string{scope}, store.BlockTypeUpdate{
			Config:               json.RawMessage(`{"v":1,"guard":{"check":true,"candidate":true,"threshold_duplicate":0.997,"threshold_review":0.9}}`),
			GuardThresholdsNamed: store.GuardThresholdNames{Duplicate: true}}, nil, "")
		if err != nil || bt == nil {
			t.Fatalf("update %s: %v, %v", name, bt, err)
		}
		return bt
	}
	f := func(v float64) *float64 { return &v }
	same := func(a, b *float64) bool { return a != nil && b != nil && *a == *b }

	t.Run("a _global row: the left model's values move into its calibration", func(t *testing.T) {
		bt := update("dp-tuned", store.GlobalScope)
		d := bt.DisplacedThresholds
		if d == nil || d.Model != "dp-left" || !same(d.ThresholdDuplicate, f(0.95)) || !same(d.ThresholdReview, f(0.9)) || !d.MovedToCalibration {
			t.Errorf("displaced = %+v, want dp-left's 0.95 / 0.90, moved", d)
		}
		cal, err := embedmigration.ReadCalibration(ctx, pool, "dp-left")
		if err != nil {
			t.Fatal(err)
		}
		tc, ok := cal.Guard.Types["dp-tuned"]
		if !ok || !same(tc.ThresholdDuplicate, f(0.95)) || !same(tc.ThresholdReview, f(0.9)) {
			t.Errorf("dp-left's calibration for dp-tuned = %+v (%v), want 0.95 / 0.90", tc, ok)
		}
		var kept bool
		if err := pool.QueryRow(ctx, `SELECT calibration->>'note' = 'by hand' AND calibration->'guard'->>'measured_at' = '2026-12-16'
			FROM context_embed_models WHERE model_key = 'dp-left'`).Scan(&kept); err != nil || !kept {
			t.Errorf("keys of dp-left's calibration this release does not know after the move: kept %v (%v), want kept", kept, err)
		}
		// Back on dp-left the type decides with them again.
		serve("dp-left")
		reg := blocktype.NewRegistry()
		if err := reg.Reload(ctx, pool); err != nil {
			t.Fatal(err)
		}
		set := reg.Snapshot().BindGuard(blocktype.GuardBinding{Model: "dp-left", Calibration: cal.Guard})
		if dup, rev := set.GuardThresholds("dp-tuned"); dup != 0.95 || rev != 0.9 {
			t.Errorf("dp-tuned after the rollback onto dp-left: %v / %v, want 0.95 / 0.90", dup, rev)
		}
		serve("dp-next")
	})
	t.Run("a tenant's row: the values are named, the calibration stays", func(t *testing.T) {
		bt := update("dp-tenant-tuned", "dp-tenant")
		d := bt.DisplacedThresholds
		if d == nil || d.Model != "dp-left" || !same(d.ThresholdDuplicate, f(0.95)) || d.MovedToCalibration {
			t.Errorf("displaced = %+v, want dp-left's values named, not moved", d)
		}
		cal, err := embedmigration.ReadCalibration(ctx, pool, "dp-left")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := cal.Guard.Types["dp-tenant-tuned"]; ok {
			t.Errorf("a tenant row's values reached dp-left's calibration: %+v", cal.Guard.Types)
		}
	})
}
