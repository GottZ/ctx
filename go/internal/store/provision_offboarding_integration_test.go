//go:build integration

// Issue #593, point 8, on the path `ctx project init` takes (project-provision,
// ProvisionProject): a re-run for a repository whose tenant is being deleted
// answered 200 with the project the delete was about to prune while the
// project was there, and ErrTenantSlugExists ("tenant slug already exists")
// once the delete had drained it — the tenant row, and its slug, stay until
// the delete's last round. Now it is ErrTenantOffboarding through the whole
// delete, and a fresh provision once the delete has ended.
//
//	go test -tags=integration ./internal/store/ -run 'TestProvisionProject(Refuses|Reads)' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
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
			done := make(chan error, 1)
			go func() {
				done <- store.PruneTenant(ctx, pruneHoldPool(t, f.dsn, h), first.Tenant.ID, store.AuditStamp{})
			}()
			waitPruneHeld(t, h, done)

			again, err := store.ProvisionProject(ctx, f.pool, pp)
			close(h.release)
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

	// The re-run stands at its project probe, the first tenant locked.
	h := newPruneHold(func(sql string) bool {
		return strings.Contains(sql, "FROM context_projects WHERE identity = $1") && strings.Contains(sql, "FOR UPDATE")
	})
	type answer struct {
		res *store.ProvisionResult
		err error
	}
	answered := make(chan answer, 1)
	done := make(chan error, 1)
	go func() {
		res, err := store.ProvisionProject(ctx, pruneHoldPool(t, f.dsn, h), pp)
		answered <- answer{res, err}
		done <- err
	}()
	waitPruneHeld(t, h, done)

	if ok, err := store.DeleteProject(ctx, f.pool, first.Project.ID); err != nil || !ok {
		close(h.release)
		t.Fatalf("delete the oldest project: %v %v", ok, err)
	}
	ph := keyStepHold()
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(ctx, pruneHoldPool(t, f.dsn, ph), other.ID, store.AuditStamp{}) }()
	waitPruneHeld(t, ph, pruned)

	close(h.release)
	a := <-answered
	if !errors.Is(a.err, store.ErrTenantOffboarding) {
		provisioned, project := false, ""
		if a.res != nil && a.res.Project != nil {
			provisioned, project = a.res.Provisioned, a.res.Project.TenantID
		}
		t.Errorf("re-run whose project belongs to a tenant being deleted: provisioned=%v project of tenant %q err=%v, want ErrTenantOffboarding", provisioned, project, a.err)
	}
	close(ph.release)
	if perr := waitPruneEnd(t, pruned); perr != nil {
		t.Fatalf("delete of the second tenant: %v", perr)
	}
}
