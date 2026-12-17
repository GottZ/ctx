//go:build integration

// The serving pointer and the calibration of a model (migration 202), read
// on every schema the shared read paths meet.
//
//   - On a schema before 202 the readers answer "no pointer, no calibration"
//     without a failed statement: inside a transaction a statement that names
//     a missing column aborts it, and every later statement of the caller
//     would fail with 25P02 (ServingModel runs inside the backend write
//     transaction of handler/backends_embed_space.go, the guard batch reads
//     the binding inside its own).
//   - SetCalibration of a model the register does not hold names the
//     calibration, not another register change.
package embedmigration_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestServingReadersLeaveATransactionUsableOnASchemaBefore202(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDBUpTo(t, 201)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	model, known, err := embedmigration.ServingModel(ctx, tx)
	if err != nil || known || model != "" {
		t.Fatalf("ServingModel on schema 201 = %q, %v, %v — want not known, no error", model, known, err)
	}
	s, err := embedmigration.ReadServing(ctx, tx)
	if err != nil || s.Model != "" || s.Calibration != nil {
		t.Fatalf("ReadServing on schema 201 = %+v, %v — want no pointer, no calibration, no error", s, err)
	}
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Fatalf("the caller's transaction after the readers: %v — want it usable", err)
	}
}

func TestSetCalibrationOfAnUnregisteredModelNamesTheCalibration(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	err := embedmigration.SetCalibration(ctx, pool, "no-such-model", &embedmigration.Calibration{
		Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.99, ThresholdReview: 0.93},
	})
	if !errors.Is(err, embedmigration.ErrCalibrationModelNotRegistered) {
		t.Fatalf("SetCalibration of an unregistered model = %v, want ErrCalibrationModelNotRegistered", err)
	}
	if strings.Contains(err.Error(), "query prefix") {
		t.Errorf("the refusal speaks of the query prefix: %v", err)
	}
	if _, err := embedmigration.ReadCalibration(ctx, pool, "no-such-model"); !errors.Is(err, embedmigration.ErrCalibrationModelNotRegistered) {
		t.Errorf("ReadCalibration of an unregistered model = %v, want ErrCalibrationModelNotRegistered", err)
	}
}
