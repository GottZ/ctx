//go:build integration

// Migration 202: the guard batch decides with the thresholds of the serving
// embedding model.
//
//   - no model named (no pointer): the thresholds of before 202 — a type's
//     own, else 0.98 / 0.92;
//   - a model named: its calibration, and a type's own thresholds only when
//     the row was stamped with that model (a write that names them stamps
//     the row with the serving model; one that leaves them out keeps the
//     stamp);
//   - a model without calibration: the batch decides nothing, its blocks wait
//     and are decided once a calibration is written.
//
// Fixtures on the production writers: the type rows through
// store.CreateBlockType / UpdateBlockType, the register rows through
// embedmigration.RegisterModel and SetCalibration, the pointer through
// embedmigration.SwitchServing (the call of the swap transactions; the swap
// itself: events, embed_cutover_bind_integration_test.go).
//
//	go test -tags=integration ./internal/guard/ -run TestGuardBatchDecidesByTheServingModel -count=1 -v
package guard_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func servingRegister(t *testing.T, pool *pgxpool.Pool, model string, cal *embedmigration.Calibration) {
	t.Helper()
	ctx := context.Background()
	if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
		ModelKey: model, Family: "test", NativeDims: 1024, StoredDims: 1024}, nil); err != nil {
		t.Fatalf("register %s: %v", model, err)
	}
	if cal != nil {
		if err := embedmigration.SetCalibration(ctx, pool, model, cal); err != nil {
			t.Fatalf("calibrate %s: %v", model, err)
		}
	}
}

func servingSwitch(t *testing.T, pool *pgxpool.Pool, model string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := embedmigration.SwitchServing(ctx, tx, model); err != nil {
		t.Fatalf("switch to %s: %v", model, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func rowStamp(t *testing.T, pool *pgxpool.Pool, name string) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(),
		`SELECT COALESCE(metadata->>'embed_model', '') FROM context_block_types WHERE name = $1 AND scope = '_global'`, name).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// servingPair inserts an older anchor, checked already, and a newer block at
// cosine 0.99 to it on two fresh axes, both of typ, their vectors labelled
// with the model serving now (as the store's vector write labels them;
// issue #651 point 1: with a pointer set the guard compares only vectors of
// the serving model); returns the newer block's id, the one the batch checks.
func servingPair(t *testing.T, pool *pgxpool.Pool, typ string, axis int, at time.Time) string {
	t.Helper()
	ctx := context.Background()
	anchor := fmt.Sprintf("019f3000-0000-7000-9000-%012d", 2*axis)
	block := fmt.Sprintf("019f3000-0000-7000-9000-%012d", 2*axis+1)
	t7Insert(t, pool, anchor, anchor, typ, "learnings", "private", unitVec1024(axis, 1), at)
	if _, err := pool.Exec(ctx,
		`UPDATE context_blocks SET guard_status = 'clean', metadata = metadata || '{"guard_status":"clean","guard_checked_at":"2026-12-01T00:00:00Z"}'
		  WHERE id = $1::uuid`, anchor); err != nil {
		t.Fatal(err)
	}
	t7Insert(t, pool, block, block, typ, "learnings", "private",
		blendedVec1024(axis, axis+1, 0.99, float32(math.Sqrt(1-0.99*0.99))), at.Add(time.Minute))
	model, err := embedmigration.ReadServingModel(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embed_model = NULLIF($1, '') WHERE id = ANY($2::uuid[])`,
		model, []string{anchor, block}); err != nil {
		t.Fatal(err)
	}
	return block
}

// servingOutcome is a block's verdict and the thresholds its audit row
// records (the archive branch does not persist them on the block).
type servingOutcome struct {
	checked  bool
	archived bool
	status   string
	dup, rev float64
}

func servingRead(t *testing.T, pool *pgxpool.Pool, id string) servingOutcome {
	t.Helper()
	var o servingOutcome
	if err := pool.QueryRow(context.Background(),
		`SELECT b.metadata ? 'guard_checked_at', b.is_archived, COALESCE(b.metadata->>'guard_status', ''),
		        COALESCE((w.metadata->>'threshold_duplicate')::float8, 0), COALESCE((w.metadata->>'threshold_review')::float8, 0)
		   FROM context_blocks b
		   LEFT JOIN LATERAL (SELECT metadata FROM context_write_log WHERE block_id = b.id ORDER BY created_at DESC, id DESC LIMIT 1) w ON true
		  WHERE b.id = $1::uuid`, id).Scan(&o.checked, &o.archived, &o.status, &o.dup, &o.rev); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestGuardBatchDecidesByTheServingModel(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	f := func(v float64) *float64 { return &v }
	servingRegister(t, pool, "bind-eight", &embedmigration.Calibration{Guard: blocktype.ShippedGuardCalibration(), Source: "test"})
	servingRegister(t, pool, "bind-next", &embedmigration.Calibration{Guard: &embedmigration.GuardCalibration{
		ThresholdDuplicate: 0.995, ThresholdReview: 0.935,
		Types: map[string]embedmigration.TypeCalibration{"issue": {ThresholdDuplicate: f(0.99), ThresholdReview: f(0.925)}},
	}, Source: "test"})
	servingRegister(t, pool, "bind-bare", nil)

	// A type with its own thresholds, written before any model is named.
	if _, err := store.CreateBlockType(ctx, pool, store.BlockTypeWrite{Name: "bind-tuned", Scope: store.GlobalScope,
		Config:               json.RawMessage(`{"v":1,"guard":{"check":true,"candidate":true,"threshold_duplicate":0.985,"threshold_review":0.95}}`),
		StampGuardThresholds: true}, nil, ""); err != nil {
		t.Fatalf("create bind-tuned: %v", err)
	}
	if s := rowStamp(t, pool, "bind-tuned"); s != "" {
		t.Fatalf("bind-tuned written without a pointer: stamp %q, want none", s)
	}

	reg := blocktype.NewRegistry()
	axis := 0
	t0 := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	// round inserts a 0.99 pair of each type and runs one batch.
	round := func(t *testing.T) (knowledge, tuned string, processed int, waiting int64) {
		t.Helper()
		knowledge = servingPair(t, pool, "knowledge", axis, t0.Add(time.Duration(axis)*time.Hour))
		tuned = servingPair(t, pool, "bind-tuned", axis+2, t0.Add(time.Duration(axis+2)*time.Hour))
		axis += 4
		if err := reg.Reload(ctx, pool); err != nil {
			t.Fatal(err)
		}
		var err error
		processed, waiting, err = guard.RunGuardBatchDeferring(ctx, pool, reg.Snapshot(), 50, guard.SearchIndexForTest)
		if err != nil {
			t.Fatalf("guard batch: %v", err)
		}
		return knowledge, tuned, processed, waiting
	}
	want := func(t *testing.T, id string, archived bool, status string, dup, rev float64) {
		t.Helper()
		o := servingRead(t, pool, id)
		if !o.checked || o.archived != archived || o.status != status || o.dup != dup || o.rev != rev {
			t.Errorf("block %s: %+v, want checked, archived %v, status %q, thresholds %v / %v", id, o, archived, status, dup, rev)
		}
	}

	t.Run("no model named: the thresholds of before 202", func(t *testing.T) {
		k, tu, _, _ := round(t)
		want(t, k, true, "near_duplicate", 0.98, 0.92)
		want(t, tu, true, "near_duplicate", 0.985, 0.95)
	})

	servingSwitch(t, pool, "bind-next")
	// A write that leaves the thresholds out keeps the row's stamp.
	if _, err := store.UpdateBlockType(ctx, pool, rowID(t, pool, "bind-tuned"), []string{store.GlobalScope},
		store.BlockTypeUpdate{DisplayName: ptr("Tuned")}, nil, ""); err != nil {
		t.Fatal(err)
	}
	if s := rowStamp(t, pool, "bind-tuned"); s != "" {
		t.Fatalf("a write without thresholds stamped the row %q", s)
	}
	t.Run("the next model: its calibration, a threshold set before does not count", func(t *testing.T) {
		k, tu, _, _ := round(t)
		want(t, k, false, "needs_review", 0.995, 0.935)
		want(t, tu, false, "needs_review", 0.995, 0.935)
	})

	// A write that names one threshold under the next model stamps the row
	// with it, and the other, set before any model was named, leaves the
	// row: carried over, the old 0.985 would archive a 0.99 pair of the
	// next model's space (review B1). The handlers merge the request over
	// the stored config; this is that merge.
	cfg := json.RawMessage(`{"v":1,"guard":{"check":true,"candidate":true,"threshold_duplicate":0.985,"threshold_review":0.96}}`)
	if _, err := store.UpdateBlockType(ctx, pool, rowID(t, pool, "bind-tuned"), []string{store.GlobalScope},
		store.BlockTypeUpdate{Config: cfg, GuardThresholdsNamed: store.GuardThresholdNames{Review: true}}, nil, ""); err != nil {
		t.Fatal(err)
	}
	if s := rowStamp(t, pool, "bind-tuned"); s != "bind-next" {
		t.Fatalf("stamp after a threshold write under bind-next = %q", s)
	}
	var stored string
	if err := pool.QueryRow(ctx, `SELECT config->'guard'::text FROM context_block_types WHERE name = 'bind-tuned' AND scope = '_global'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "threshold_duplicate") || !strings.Contains(stored, `"threshold_review": 0.96`) {
		t.Errorf("guard config after a review write under a new model = %s, want the review only (the duplicate threshold was set under another model)", stored)
	}
	t.Run("the next model: a type's own threshold set under it, the other from the calibration", func(t *testing.T) {
		k, tu, _, _ := round(t)
		want(t, k, false, "needs_review", 0.995, 0.935)
		want(t, tu, false, "needs_review", 0.995, 0.96)
	})
	// A second write under the same model keeps what it does not name.
	cfg = json.RawMessage(`{"v":1,"guard":{"check":true,"candidate":true,"threshold_duplicate":0.989,"threshold_review":0.96}}`)
	if _, err := store.UpdateBlockType(ctx, pool, rowID(t, pool, "bind-tuned"), []string{store.GlobalScope},
		store.BlockTypeUpdate{Config: cfg, GuardThresholdsNamed: store.GuardThresholdNames{Duplicate: true}}, nil, ""); err != nil {
		t.Fatal(err)
	}
	t.Run("the next model: both thresholds of the type set under it", func(t *testing.T) {
		k, tu, _, _ := round(t)
		want(t, k, false, "needs_review", 0.995, 0.935)
		want(t, tu, true, "near_duplicate", 0.989, 0.96)
	})

	servingSwitch(t, pool, "bind-eight")
	t.Run("back on the first model: its own values, the row of the next does not count", func(t *testing.T) {
		k, tu, _, _ := round(t)
		want(t, k, true, "near_duplicate", 0.98, 0.92)
		want(t, tu, true, "near_duplicate", 0.98, 0.92)
	})

	servingSwitch(t, pool, "bind-bare")
	var k, tu string
	t.Run("a model without calibration: nothing is decided, the blocks wait", func(t *testing.T) {
		var processed int
		var waiting int64
		k, tu, processed, waiting = round(t)
		if processed != 0 || waiting == 0 {
			t.Errorf("batch on an uncalibrated model: processed %d, waiting %d; want 0 and the picked blocks", processed, waiting)
		}
		for _, id := range []string{k, tu} {
			if o := servingRead(t, pool, id); o.checked || o.archived {
				t.Errorf("block %s decided on an uncalibrated model: %+v", id, o)
			}
		}
	})
	t.Run("a calibration that does not read: nothing is decided, no error", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET calibration = '{"guard":{"threshold_duplicate":0.1,"threshold_review":0.9}}'::jsonb
			WHERE model_key = 'bind-bare'`); err != nil {
			t.Fatal(err)
		}
		processed, waiting, err := guard.RunGuardBatchDeferring(ctx, pool, reg.Snapshot(), 50, guard.SearchIndexForTest)
		if err != nil || processed != 0 || waiting == 0 {
			t.Errorf("batch on a hand-written calibration: processed %d, waiting %d, err %v; want nothing decided, no error", processed, waiting, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET calibration = NULL WHERE model_key = 'bind-bare'`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the calibration written: the waiting blocks are decided with it", func(t *testing.T) {
		if err := embedmigration.SetCalibration(ctx, pool, "bind-bare", &embedmigration.Calibration{
			Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.999, ThresholdReview: 0.97}}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			if _, _, err := guard.RunGuardBatchDeferring(ctx, pool, reg.Snapshot(), 50, guard.SearchIndexForTest); err != nil {
				t.Fatal(err)
			}
		}
		want(t, k, false, "needs_review", 0.999, 0.97)
		want(t, tu, false, "needs_review", 0.999, 0.97)
	})
}

func rowID(t *testing.T, pool *pgxpool.Pool, name string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(),
		`SELECT id::text FROM context_block_types WHERE name = $1 AND scope = '_global'`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func ptr[T any](v T) *T { return &v }
