//go:build integration

// #751 point 4: a clear of the call archive waits for the transactions that
// hold the archive gate of a tenant of its scopes (waitArchiveTenants). It
// read them from pg_locks without pg_locks.database, and pg_locks shows the
// advisory locks of every database of the cluster: a transaction of another
// database that held a lock with the same two keys made the clear wait for
// it until it ended. The keys hash a tenant id, so another database holds
// such a lock for a tenant with the same id (a copy of this database in the
// same cluster) or on a hash collision. The cost was waiting, never a wrong
// answer.
//
// The control holds the same gate in the clear's own database: the clear
// waits for it, so the keys of the probe are the writer's.
//
// RED before the change (origin/root c47afc33): other_database (the clear
// waits until its context ends). The control passes before and after.
//
//	go test -tags=integration ./internal/store/ -run TestClearCallArchiveWaitsForItsOwnDatabaseOnly -count=1 -v
package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// holdArchiveGate begins a transaction on pool that takes the archive gate of
// tenant as the writer does (store.QueueArchiveTenantGates) and holds it
// until the returned release.
func holdArchiveGate(t *testing.T, pool *pgxpool.Pool, tenant string) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b := &pgx.Batch{}
	store.QueueArchiveTenantGates(b, []string{tenant})
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	released := false
	release = func() {
		if !released {
			released = true
			_ = tx.Rollback(ctx)
		}
	}
	t.Cleanup(release)
	return release
}

func TestClearCallArchiveWaitsForItsOwnDatabaseOnly(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	// A second database of the same cluster (testdb: one container per test
	// binary, one database per call).
	other := testdb.SetupTestDB(t)
	tn, err := store.CreateTenant(ctx, pool, "arch-db", "arch-db")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, pool, tn.ID, "arch-db-s", nil); err != nil {
		t.Fatal(err)
	}
	scopes := []string{"arch-db-s"}

	t.Run("other_database", func(t *testing.T) {
		release := holdArchiveGate(t, other, tn.ID)
		defer release()
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		start := time.Now()
		if _, err := store.ClearCallArchive(cctx, pool, store.ArchiveClear{TenantID: tn.ID, Scopes: scopes}); err != nil {
			t.Errorf("clear beside the gate of its tenant held in another database: %v after %s; want no wait for that database",
				err, time.Since(start).Round(time.Millisecond))
		}
	})

	t.Run("own_database_control", func(t *testing.T) {
		release := holdArchiveGate(t, pool, tn.ID)
		defer release()
		cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		if _, err := store.ClearCallArchive(cctx, pool, store.ArchiveClear{TenantID: tn.ID, Scopes: scopes}); err == nil {
			t.Error("premise: a clear beside the gate of its tenant held in its own database returned without waiting for it")
		}
	})
}
