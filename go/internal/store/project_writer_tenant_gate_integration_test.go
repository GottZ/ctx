//go:build integration

// The writers of a project's forge token — the forge PATCH
// (store.UpdateProject), the token set's lock (store.LockForgeTarget) and
// the project delete (store.DeleteProject) — take the project tenant's gate
// and read the tenant's status after it (holdProjectTenant): a tenant whose
// delete has begun refuses them with ErrTenantOffboarding and nothing is
// written; a suspended tenant does not (its server-admin still administers
// its projects). The status is set as the delete's first step sets it
// (markTenantOffboarding), and with UpdateTenant for the suspension.
//
//	go test -tags=integration ./internal/store/ -run TestAProjectWriterOfAnOffboardingTenant -count=1 -v
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestAProjectWriterOfAnOffboardingTenantIsRefusedAndOfASuspendedOneIsNot(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	forgeA := json.RawMessage(`{"kind":"github","owner":"o","repo":"r","api_base":"https://forge-a.example.com/api/v3"}`)
	forgeB := json.RawMessage(`{"kind":"github","owner":"o","repo":"r","api_base":"https://forge-b.example.com/api/v3"}`)
	project := func(t *testing.T, slug string) store.ProjectRow {
		t.Helper()
		tn, err := store.CreateTenant(ctx, pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		p, _, err := store.CreateProject(ctx, pool, store.CreateProjectParams{
			TenantID: tn.ID, ScopeName: slug + ":repo", Identity: "github:o/" + slug, Forge: forgeA,
		})
		if err != nil {
			t.Fatal(err)
		}
		return *p
	}
	lockForgeTarget := func(p store.ProjectRow) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		return store.LockForgeTarget(ctx, tx, p.ID, p.Forge)
	}
	writers := func(p store.ProjectRow) map[string]error {
		_, _, errPatch := store.UpdateProject(ctx, pool, p.ID, nil, forgeB)
		errLock := lockForgeTarget(p)
		_, errDelete := store.DeleteProject(ctx, pool, p.ID)
		return map[string]error{"forge PATCH": errPatch, "token set's lock": errLock, "project delete": errDelete}
	}

	t.Run("offboarding", func(t *testing.T) {
		p := project(t, "gateoff")
		if _, err := pool.Exec(ctx, `UPDATE context_tenants SET status = 'offboarding', updated_at = now() WHERE id = $1::uuid`, p.TenantID); err != nil {
			t.Fatal(err)
		}
		for name, err := range writers(p) {
			if !errors.Is(err, store.ErrTenantOffboarding) {
				t.Errorf("%s of a project whose tenant's delete has begun: %v, want ErrTenantOffboarding", name, err)
			}
		}
		got, err := store.GetProjectByID(ctx, pool, p.ID)
		if err != nil || got == nil || !store.SameForgeTarget(got.Forge, forgeA) {
			t.Errorf("project after the refused writes: %+v %v, want it there with forge A", got, err)
		}
	})

	t.Run("suspended", func(t *testing.T) {
		p := project(t, "gatesus")
		if _, err := store.UpdateTenant(ctx, pool, p.TenantID, "suspended", ""); err != nil {
			t.Fatal(err)
		}
		errs := writers(p)
		for _, name := range []string{"forge PATCH", "project delete"} {
			if errs[name] != nil {
				t.Errorf("%s of a project of a suspended tenant: %v, want it done", name, errs[name])
			}
		}
		// The token set's lock read forge A after the PATCH wrote B: the
		// target changed, not the tenant refused.
		if !errors.Is(errs["token set's lock"], store.ErrForgeTargetChanged) {
			t.Errorf("token set's lock of a project of a suspended tenant: %v, want ErrForgeTargetChanged", errs["token set's lock"])
		}
		if got, err := store.GetProjectByID(ctx, pool, p.ID); err != nil || got != nil {
			t.Errorf("project of a suspended tenant after its delete: %+v %v, want none", got, err)
		}
	})
}
