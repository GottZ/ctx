//go:build integration

// Issue #593, point 8, on the path `ctx project init` takes (project-provision,
// ProvisionProject): a re-run for a repository whose tenant is being deleted
// answered 200 with the project the delete was about to prune while the
// project was there, and ErrTenantSlugExists ("tenant slug already exists")
// once the delete had drained it — the tenant row, and its slug, stay until
// the delete's last round. Now it is ErrTenantOffboarding through the whole
// delete, and a fresh provision once the delete has ended.
//
//	go test -tags=integration ./internal/store/ -run 'TestProvisionProject' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// afterStatementHold stops a prune at the first statement after the first one
// that contains after.
func afterStatementHold(after string) *pruneHold {
	var seen atomic.Bool
	return newPruneHold(func(sql string) bool {
		if seen.Load() {
			return true
		}
		if strings.Contains(sql, after) {
			seen.Store(true)
		}
		return false
	})
}

func waitPruneEnd(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(60 * time.Second):
		t.Fatal("the delete did not end")
		return nil
	}
}

// releaseOnCleanup returns the release of h — it closes h.release once, however
// often it is called — and registers it as a cleanup, so a fatal assertion
// before the test's own release does not leave the held connection waiting
// until -timeout. Call it after pruneHoldPool for h: cleanups run last-in
// first-out, and the held pool's Close waits for the held connection.
func releaseOnCleanup(t *testing.T, h *pruneHold) func() {
	t.Helper()
	var released atomic.Bool
	release := func() {
		if released.CompareAndSwap(false, true) {
			close(h.release)
		}
	}
	t.Cleanup(release)
	return release
}

func TestProvisionProjectRefusesATenantWhoseDeleteHasBegun(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	for _, c := range []struct {
		name, slug string
		hold       func() *pruneHold
	}{
		// Marked, before the key step: the project is there.
		{"before the project drain", "provoff-a", keyStepHold},
		// The projects drained, the tenant row (and its slug) not yet deleted.
		{"after the project drain", "provoff-b", func() *pruneHold {
			return afterStatementHold("DELETE FROM context_projects WHERE tenant_id")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pp := store.ProvisionParams{Slug: c.slug, DisplayName: c.slug, Scope: c.slug + ":main", Identity: "manual:" + c.slug}
			first, err := store.ProvisionProject(ctx, f.pool, pp)
			if err != nil || !first.Provisioned {
				t.Fatalf("provision: %+v %v", first, err)
			}
			h := c.hold()
			held := pruneHoldPool(t, f.dsn, h)
			release := releaseOnCleanup(t, h)
			done := make(chan error, 1)
			go func() {
				done <- store.PruneTenant(ctx, held, first.Tenant.ID, store.AuditStamp{})
			}()
			waitPruneHeld(t, h, done)

			// Bounded: a re-run that waited for the held delete would wait for
			// the release below.
			rctx, cancel := context.WithTimeout(ctx, testdb.CommitHoldBound)
			again, err := store.ProvisionProject(rctx, f.pool, pp)
			late := rctx.Err() != nil
			cancel()
			release()
			if late {
				t.Errorf("the re-run did not answer within %s beside the held delete", testdb.CommitHoldBound)
			}
			if !errors.Is(err, store.ErrTenantOffboarding) {
				provisioned, project := false, false
				if again != nil {
					provisioned, project = again.Provisioned, again.Project != nil
				}
				t.Errorf("re-run during the delete: provisioned=%v project=%v err=%v, want ErrTenantOffboarding", provisioned, project, err)
			}
			if perr := waitPruneEnd(t, done); perr != nil {
				t.Fatalf("delete: %v", perr)
			}

			// The delete has ended: the identity and the slug are free.
			fresh, err := store.ProvisionProject(ctx, f.pool, pp)
			if err != nil || !fresh.Provisioned || fresh.Tenant.ID == first.Tenant.ID {
				t.Fatalf("provision after the delete: %+v %v, want a fresh tenant", fresh, err)
			}
		})
	}
}

// The project a re-run returns is the oldest of its identity, read after the
// tenant lock. When it changed in between — here the oldest is deleted and the
// next belongs to a tenant whose delete has begun — the status of that
// project's tenant is read too.
func TestProvisionProjectReadsTheTenantOfTheProjectItReturns(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	pp := store.ProvisionParams{Slug: "provtwo", DisplayName: "provtwo", Scope: "provtwo:main", Identity: "manual:provtwo"}
	first, err := store.ProvisionProject(ctx, f.pool, pp)
	if err != nil || !first.Provisioned {
		t.Fatalf("provision: %+v %v", first, err)
	}
	other, err := store.CreateTenant(ctx, f.pool, "provtwo-b", "provtwo b")
	if err != nil {
		t.Fatalf("second tenant: %v", err)
	}
	if _, created, err := store.CreateProject(ctx, f.pool, store.CreateProjectParams{
		TenantID: other.ID, ScopeName: other.Slug + ":repo", Identity: pp.Identity}); err != nil || !created {
		t.Fatalf("the identity in the second tenant: created=%v err=%v", created, err)
	}

	// The re-run stands at its project probe, the first tenant locked; the
	// delete of the second tenant stands at its key step. Both pools exist
	// before either release is registered, so every way out of the test
	// releases both holds before it closes a pool.
	h := newPruneHold(func(sql string) bool {
		return strings.Contains(sql, "FROM context_projects WHERE identity = $1") && strings.Contains(sql, "FOR UPDATE")
	})
	ph := keyStepHold()
	held, prunePool := pruneHoldPool(t, f.dsn, h), pruneHoldPool(t, f.dsn, ph)
	release, releasePrune := releaseOnCleanup(t, h), releaseOnCleanup(t, ph)
	// A re-run that does not answer is cancelled before the pools close: a
	// pool's Close waits for its connections.
	rctx, cancelRerun := context.WithCancel(ctx)
	t.Cleanup(cancelRerun)
	answered := make(chan provisionAnswer, 1)
	done := make(chan error, 1)
	go func() {
		res, err := store.ProvisionProject(rctx, held, pp)
		answered <- provisionAnswer{res, err}
		done <- err
	}()
	waitPruneHeld(t, h, done)

	if ok, err := store.DeleteProject(ctx, f.pool, first.Project.ID); err != nil || !ok {
		t.Fatalf("delete the oldest project: %v %v", ok, err)
	}
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(ctx, prunePool, other.ID, store.AuditStamp{}) }()
	waitPruneHeld(t, ph, pruned)

	release()
	a := waitProvisionAnswer(t, answered, "its project probe was released")
	if !errors.Is(a.err, store.ErrTenantOffboarding) {
		provisioned, project := false, ""
		if a.res != nil && a.res.Project != nil {
			provisioned, project = a.res.Provisioned, a.res.Project.TenantID
		}
		t.Errorf("re-run whose project belongs to a tenant being deleted: provisioned=%v project of tenant %q err=%v, want ErrTenantOffboarding", provisioned, project, a.err)
	}
	releasePrune()
	if perr := waitPruneEnd(t, pruned); perr != nil {
		t.Fatalf("delete of the second tenant: %v", perr)
	}
}

// provisionAnswer is what one ProvisionProject call returned.
type provisionAnswer struct {
	res *store.ProvisionResult
	err error
}

func (a provisionAnswer) String() string {
	if a.err != nil || a.res == nil {
		return fmt.Sprintf("err=%v", a.err)
	}
	tenant := ""
	if a.res.Tenant != nil {
		tenant = a.res.Tenant.ID
	} else if a.res.Project != nil {
		tenant = a.res.Project.TenantID
	}
	return fmt.Sprintf("provisioned=%v tenant=%s", a.res.Provisioned, tenant)
}

// waitProvisionAnswer receives the re-run's answer, or fails the test when
// none comes within testdb.CommitHoldBound after what it waited for.
func waitProvisionAnswer(t *testing.T, answered <-chan provisionAnswer, after string) provisionAnswer {
	t.Helper()
	select {
	case a := <-answered:
		return a
	case <-time.After(testdb.CommitHoldBound):
		t.Fatalf("the re-run did not answer within %s after %s", testdb.CommitHoldBound, after)
		return provisionAnswer{}
	}
}

// provisionBeside runs ProvisionProject on a pool of its own and delivers the
// answer on the channel it returns.
func provisionBeside(t *testing.T, dsn string, pp store.ProvisionParams) <-chan provisionAnswer {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	answered := make(chan provisionAnswer, 1)
	go func() {
		res, err := store.ProvisionProject(context.Background(), pool, pp)
		answered <- provisionAnswer{res, err}
	}()
	return answered
}

// waitBlockedRerun polls until a backend of this database waits on a lock —
// on the one pid holds, or (pid 0) on the tenant row lock of
// lockAssignableTenant — and fails on an answer of the re-run that comes first.
func waitBlockedRerun(t *testing.T, f *p547Fixture, pid uint32, answered <-chan provisionAnswer) {
	t.Helper()
	cond, args := `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, []any{int64(pid)}
	if pid == 0 {
		cond, args = `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
		    AND cardinality(pg_blocking_pids(pid)) > 0 AND query LIKE '%FROM context_tenants WHERE id = $1::uuid FOR UPDATE%')`, nil
	}
	deadline := time.Now().Add(testdb.CommitHoldBound)
	for {
		select {
		case a := <-answered:
			t.Fatalf("the re-run answered before it waited on the lock (%s)", a)
		default:
		}
		var waiting bool
		if err := f.pool.QueryRow(context.Background(), cond, args...).Scan(&waiting); err != nil {
			t.Fatalf("poll lock wait: %v", err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the re-run did not wait on the lock within %s", testdb.CommitHoldBound)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// The tenant lock of step 0a waits for an uncommitted mark of the delete and
// reads the status the delete acts on (lockProvisionTenant: "the lock waits
// for an uncommitted mark").
func TestProvisionProjectWaitsForAnUncommittedMark(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	pp := store.ProvisionParams{Slug: "provmark", DisplayName: "provmark", Scope: "provmark:main", Identity: "manual:provmark"}
	first, err := store.ProvisionProject(ctx, f.pool, pp)
	if err != nil || !first.Provisioned {
		t.Fatalf("provision: %+v %v", first, err)
	}
	mark, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin mark: %v", err)
	}
	defer func() { _ = mark.Rollback(ctx) }()
	if _, err := mark.Exec(ctx, `UPDATE context_tenants SET status = 'offboarding' WHERE id = $1::uuid`, first.Tenant.ID); err != nil {
		t.Fatalf("mark offboarding: %v", err)
	}
	answered := provisionBeside(t, f.dsn, pp)
	waitBlockedRerun(t, f, mark.Conn().PgConn().PID(), answered)
	if err := mark.Commit(ctx); err != nil {
		t.Fatalf("commit mark: %v", err)
	}
	if a := waitProvisionAnswer(t, answered, "the mark committed"); !errors.Is(a.err, store.ErrTenantOffboarding) {
		t.Errorf("re-run after the mark committed: %s, want ErrTenantOffboarding", a)
	}
}

// A re-run beside the delete's last round: the round holds the tenant row and
// stands right before the row's delete; the re-run (the projects drained, it
// finds the tenant by its slug) waits on that row, and once the round has
// deleted it, provisions afresh — the tenant gone meanwhile is no error.
func TestProvisionProjectBesideTheClosingRoundProvisionsAfresh(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	pp := store.ProvisionParams{Slug: "provlast", DisplayName: "provlast", Scope: "provlast:main", Identity: "manual:provlast"}
	first, err := store.ProvisionProject(ctx, f.pool, pp)
	if err != nil || !first.Provisioned {
		t.Fatalf("provision: %+v %v", first, err)
	}
	h := newPruneHold(func(sql string) bool { return strings.Contains(sql, "DELETE FROM context_tenants WHERE id") })
	done := make(chan error, 1)
	go func() { done <- store.PruneTenant(ctx, pruneHoldPool(t, f.dsn, h), first.Tenant.ID, store.AuditStamp{}) }()
	waitPruneHeld(t, h, done)
	answered := provisionBeside(t, f.dsn, pp)
	// Released on every way out of the test, before the pools close
	// (cleanups run last-in first-out): the held pool's Close waits for the
	// held connection, the re-run pool's for the re-run that waits on it.
	var released atomic.Bool
	release := func() {
		if released.CompareAndSwap(false, true) {
			close(h.release)
		}
	}
	t.Cleanup(release)

	waitBlockedRerun(t, f, 0, answered)
	release()
	if perr := waitPruneEnd(t, done); perr != nil {
		t.Errorf("delete: %v", perr)
	}
	if a := waitProvisionAnswer(t, answered, "the last round"); a.err != nil || !a.res.Provisioned || a.res.Tenant.ID == first.Tenant.ID {
		t.Errorf("re-run beside the last round: %s, want a fresh provision (old tenant %s)", a, first.Tenant.ID)
	}
}
