//go:build integration

// A run reads as done to its callers (SyncManager.Status) once its row, its
// mark (store.HoldProjectSync) and its concurrency slot are given back, not
// before (issue #619): a caller that saw it done sent the PATCH with
// forge_history, which answered 409 over the mark of that run, and
// TestEveryDeadlineHoldPointLeavesTheSyncWhole counted the mark as a lock the
// run left.
//
//	go test -tags=integration ./internal/forge/ -run TestARunReadsAsDone -count=1 -v
package forge

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestARunReadsAsDoneOnceNothingOfItIsLeft(t *testing.T) {
	e := newHistoryEnv(t, "histend")
	e.m.SetMaxConcurrent(1)
	ctx := context.Background()
	watch := testdb.NewLockWatcher(t, e.pool)
	page := make(chan struct{})
	e.a.holdPage(1, page)
	run, err := e.m.StartSync(ctx, e.row(t), false)
	if err != nil {
		t.Fatal(err)
	}
	// The run's row is held while the run goes on to its end.
	tx, err := testdb.OwnConn(t, e.pool).Begin(ctx) //nolint:forbidigo // the row is held across steps of the test
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM context_project_sync_runs WHERE id = $1::uuid FOR UPDATE`, run.RunID); err != nil {
		t.Fatal(err)
	}
	close(page)
	watch.Wait(t, 1)
	if !e.m.Status(e.proj.ID).Running || len(e.m.sem) != 1 {
		t.Errorf("the run reads as done, or gave its slot back (%d taken), before its row says so", len(e.m.sem))
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if st := waitDone(t, e.m, e.proj.ID); st.LastError != "" || len(e.m.sem) != 0 {
		t.Errorf("the run ended with %q and %d slot(s) taken", st.LastError, len(e.m.sem))
	}
	if _, _, err := store.UpdateProject(ctx, e.pool, e.proj.ID, nil, e.row(t).Forge, store.ForgeHistoryKeep); err != nil {
		t.Errorf("forge_history right after the run: %v", err)
	}
}
