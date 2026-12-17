//go:build integration

// Issue #651, point 4: a plain CREATE INDEX on graph_cluster_centroid (the
// centroid arm's, overview.EnsureCentroidIndex) holds SHARE on the table
// while it builds. The swap of a confirm and of a rollback emptied the table
// after its column renames, so it waited there holding context_blocks
// exclusively, and every reader of context_blocks waited behind it up to the
// swap's lock timeout. The swap now takes the centroid table's lock at its
// start, beside context_backends: it waits for the build before it holds
// context_blocks, and its lock timeout ends the wait as before.
//
//	go test -tags=integration ./internal/events/ -run TestSwapBesideACentroidIndexBuild -count=1 -v
package events

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestSwapBesideACentroidIndexBuild(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	defer resetCutoverFixture(t, pool)
	migID := seedConfirmReady(t, pool, 0)
	if err := embedmigration.SetCalibration(ctx, pool, migToModel, &embedmigration.Calibration{
		Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.995, ThresholdReview: 0.935}, Source: "test"}); err != nil {
		t.Fatal(err)
	}

	// The centroid arm's plain CREATE INDEX holds SHARE on the table while it
	// builds.
	build, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer build.Rollback(ctx) //nolint:errcheck
	if _, err := build.Exec(ctx, `LOCK TABLE graph_cluster_centroid IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID)
		done <- err
	}()
	waitForStatementWaiting(t, pool, "%graph_cluster_centroid%")

	// A reader of context_blocks while the swap waits for the build.
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	t0 := time.Now()
	var n int
	readErr := pool.QueryRow(rctx, `SELECT count(*)::int FROM context_blocks`).Scan(&n)
	took := time.Since(t0)
	cancel()
	if err := build.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var confirmErr error
	select {
	case confirmErr = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("confirm did not return within 30s")
	}
	if readErr != nil {
		t.Errorf("a reader of context_blocks while the swap waits for a centroid index build: %v after %s; want an answer (the swap waits before it holds context_blocks)", readErr, took)
	}
	if confirmErr != nil {
		t.Errorf("confirm after the build ended: %v", confirmErr)
	}
}
