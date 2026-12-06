//go:build integration

// The owner rules of api-key-update and api-key-delete under a concurrent key
// write (Präambel 9a, case b): both read the target key before they take the
// tenant row lock that serialises every key write of api_keys.go. A decision
// made on that early read can be stale by the time the lock is held — the
// target's scope_narrowing (migration 198), active or role changed under it.
// Each test holds the tenant lock on a second connection, changes the target
// there, starts the store call (which reads the target, then waits for the
// lock), commits, and checks the call decided on the committed target.
//
//	go test -tags=integration -p 1 -count=1 -run 'TestOwnerRulesReadTheTargetUnderTheLock' ./internal/store/
package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// ownerInterleave holds the tenant lock on a second connection, runs change
// there, starts call, waits until call waits for a lock, commits and returns
// call's error.
func ownerInterleave(ctx context.Context, t *testing.T, pool *pgxpool.Pool, tid string, change func(pgx.Tx), call func() error) error {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM context_tenants WHERE id = $1::uuid FOR UPDATE`, tid); err != nil {
		t.Fatal(err)
	}
	change(tx)
	done := make(chan error, 1)
	go func() { done <- call() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock' AND pid <> pg_backend_pid()`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the store call did not wait for the tenant lock: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the store call never waited for the tenant lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return <-done
}

func ownerNarrowing(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var v string
	if err := pool.QueryRow(ctx, `SELECT scope_narrowing FROM context_api_keys WHERE id = $1::uuid`, id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestOwnerRulesReadTheTargetUnderTheLock_Update: owner key A requires
// narrowing; an owner lifts that while a tenant-admin switches A to required.
// Read before the lock, A already "requires" — the switch would look like no
// change and pass the owner guard; read under the lock it strips A's
// administration again, which a tenant-admin may not do (ErrOwnerProtected).
func TestOwnerRulesReadTheTargetUnderTheLock_Update(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ilv-upd")
	a := seedKeyRole(t, pool, "ilv-upd-a", tid, "owner", true)
	seedKeyRole(t, pool, "ilv-upd-b", tid, "owner", true)
	required := "required"
	if _, _, err := store.UpdateApiKey(ctx, pool, a, tid, false, true, nil, nil, nil, &required, store.AuditStamp{}); err != nil {
		t.Fatalf("fixture: the owner switches key A to required: %v", err)
	}

	err := ownerInterleave(ctx, t, pool, tid,
		func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `UPDATE context_api_keys SET scope_narrowing = 'optional' WHERE id = $1::uuid`, a); err != nil {
				t.Fatal(err)
			}
		},
		func() error {
			_, _, err := store.UpdateApiKey(ctx, pool, a, tid, false, false /*tenant-admin*/, nil, nil, nil, &required, store.AuditStamp{})
			return err
		})
	if !errors.Is(err, store.ErrOwnerProtected) {
		t.Errorf("a tenant-admin switches owner key A to required behind a committed lift: err %v, want ErrOwnerProtected", err)
	}
	if got := ownerNarrowing(ctx, t, pool, a); got != "optional" {
		t.Errorf("owner key A reads %q, want optional (the lift stands)", got)
	}
}

// TestOwnerRulesReadTheTargetUnderTheLock_Delete: owner key A requires
// narrowing, owner key B does not. Concurrently the requirement moves from A
// to B. Read before the lock, A administers nothing and revoking it needs no
// count; read under the lock A is the tenant's last owner that administers,
// and revoking it is refused (ErrLastOwner).
func TestOwnerRulesReadTheTargetUnderTheLock_Delete(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ilv-del")
	a := seedKeyRole(t, pool, "ilv-del-a", tid, "owner", true)
	b := seedKeyRole(t, pool, "ilv-del-b", tid, "owner", true)
	required := "required"
	if _, _, err := store.UpdateApiKey(ctx, pool, a, tid, false, true, nil, nil, nil, &required, store.AuditStamp{}); err != nil {
		t.Fatalf("fixture: the owner switches key A to required: %v", err)
	}

	err := ownerInterleave(ctx, t, pool, tid,
		func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `UPDATE context_api_keys SET scope_narrowing = 'optional' WHERE id = $1::uuid`, a); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `UPDATE context_api_keys SET scope_narrowing = 'required' WHERE id = $1::uuid`, b); err != nil {
				t.Fatal(err)
			}
		},
		func() error {
			_, err := store.DeleteApiKey(ctx, pool, a, tid, false, true /*owner caller*/, store.AuditStamp{})
			return err
		})
	if !errors.Is(err, store.ErrLastOwner) {
		t.Errorf("an owner revokes key A, after the commit the last owner that administers: err %v, want ErrLastOwner", err)
	}
	var active bool
	if err := pool.QueryRow(ctx, `SELECT active FROM context_api_keys WHERE id = $1::uuid`, a).Scan(&active); err != nil || !active {
		t.Errorf("owner key A active %v (err %v), want it kept", active, err)
	}
}
