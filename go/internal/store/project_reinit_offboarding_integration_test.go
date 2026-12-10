//go:build integration

// Issue #593, point 8: a re-init of an existing project returned the project
// through the idempotent exit before the tenant status was read, so a tenant
// whose delete had begun got 200 naming a project the delete is about to
// prune. CreateProject reads the status under the tenant row lock first: a
// re-init answers ErrTenantOffboarding like a new create, and one that starts
// while the delete's mark is not yet committed waits for it.
//
//	go test -tags=integration ./internal/store/ -run TestCreateProjectReinit -count=1 -v
package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestCreateProjectReinitRefusesAnOffboardingTenant(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	tn, err := store.CreateTenant(ctx, pool, "reinitoff", "reinit offboarding")
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	params := store.CreateProjectParams{TenantID: tn.ID, ScopeName: tn.Slug + ":repo", Identity: "github:a/reinitoff"}
	first, created, err := store.CreateProject(ctx, pool, params)
	if err != nil || !created {
		t.Fatalf("create project: created=%v err=%v", created, err)
	}
	// An active tenant: the re-init is the idempotent exit, as before.
	again, created, err := store.CreateProject(ctx, pool, params)
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("re-init of an active tenant: created=%v err=%v id=%v, want the existing project", created, err, again)
	}

	// The delete marks the tenant offboarding in a transaction of its own; a
	// re-init that starts before that mark commits waits for the row lock and
	// reads the status the delete acts on.
	mark, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin mark: %v", err)
	}
	defer func() { _ = mark.Rollback(ctx) }()
	if _, err := mark.Exec(ctx, `UPDATE context_tenants SET status = 'offboarding' WHERE id = $1::uuid`, tn.ID); err != nil {
		t.Fatalf("mark offboarding: %v", err)
	}
	type answer struct {
		row     *store.ProjectRow
		created bool
		err     error
	}
	done := make(chan answer, 1)
	go func() {
		row, created, err := store.CreateProject(ctx, pool, params)
		done <- answer{row, created, err}
	}()
	// The re-init is seen waiting on the mark's lock before the mark commits
	// — observed, not assumed from a quiet interval: an answer first fails.
	markPID := mark.Conn().PgConn().PID()
	deadline := time.Now().Add(testdb.CommitHoldBound)
	for waiting := false; !waiting; {
		select {
		case a := <-done:
			t.Fatalf("re-init answered while the mark was uncommitted (created=%v err=%v); expected it to wait for the mark", a.created, a.err)
		default:
		}
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, int64(markPID)).Scan(&waiting); err != nil {
			t.Fatalf("poll lock wait: %v", err)
		}
		if !waiting {
			if time.Now().After(deadline) {
				t.Fatalf("the re-init did not wait on the mark within %s", testdb.CommitHoldBound)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	if err := mark.Commit(ctx); err != nil {
		t.Fatalf("commit mark: %v", err)
	}
	var a answer
	select {
	case a = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("re-init did not answer after the mark committed")
	}
	if !errors.Is(a.err, store.ErrTenantOffboarding) {
		t.Errorf("re-init of a tenant whose delete has begun: created=%v row=%v err=%v, want ErrTenantOffboarding", a.created, a.row != nil, a.err)
	}
	// Once marked: refused at once, and so is a new identity.
	if _, _, err := store.CreateProject(ctx, pool, params); !errors.Is(err, store.ErrTenantOffboarding) {
		t.Errorf("re-init after the mark: %v, want ErrTenantOffboarding", err)
	}
	fresh := store.CreateProjectParams{TenantID: tn.ID, ScopeName: tn.Slug + ":other", Identity: "github:a/reinitoff-other"}
	if _, _, err := store.CreateProject(ctx, pool, fresh); !errors.Is(err, store.ErrTenantOffboarding) {
		t.Errorf("new project after the mark: %v, want ErrTenantOffboarding", err)
	}
	// An unknown tenant stays ErrTenantNotFound.
	unknown := store.CreateProjectParams{TenantID: "00000000-0000-0000-0000-000000000000", ScopeName: "nobody:repo", Identity: "github:a/nobody"}
	if _, _, err := store.CreateProject(ctx, pool, unknown); !errors.Is(err, store.ErrTenantNotFound) {
		t.Errorf("unknown tenant: %v, want ErrTenantNotFound", err)
	}
}
