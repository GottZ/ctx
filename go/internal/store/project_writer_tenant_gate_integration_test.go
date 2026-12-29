//go:build integration

// The writers of a project's secrets — the forge PATCH
// (store.UpdateProject), the token set's lock (store.LockForgeTarget), the
// webhook secret's lock (store.LockProjectForSecret) and the project delete
// (store.DeleteProject) — take the project tenant's gate and read the
// tenant's status after it (holdProjectWriter): a tenant whose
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
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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
	lockForSecret := func(p store.ProjectRow) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if ok, err := store.LockProjectForSecret(ctx, tx, p.ID); err != nil || !ok {
			return fmt.Errorf("project there: %v: %w", ok, err)
		}
		return nil
	}
	writers := func(p store.ProjectRow) map[string]error {
		_, _, errPatch := store.UpdateProject(ctx, pool, p.ID, nil, forgeB, "")
		errLock, errSecret := lockForgeTarget(p), lockForSecret(p)
		_, errDelete := store.DeleteProject(ctx, pool, p.ID)
		return map[string]error{"forge PATCH": errPatch, "token set's lock": errLock, "webhook secret's lock": errSecret, "project delete": errDelete}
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
		for _, name := range []string{"forge PATCH", "webhook secret's lock", "project delete"} {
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

// tripCounter counts the round trips of its pool: one per statement and one
// per batch, once the connection has its statements prepared.
type tripCounter struct{ n atomic.Int64 }

func (c *tripCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}
func (c *tripCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (c *tripCounter) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	c.n.Add(1)
	return ctx
}
func (c *tripCounter) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (c *tripCounter) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

// The two gates of a project writer and the read of the tenant's status take
// one round trip, whoever writes (issue #619): with the project row's lock a
// token set holds everything after two. The tenant's gate had added two trips
// to every such transaction — the project's tenant, then its gate and status.
func TestAProjectWriterTakesItsGatesInOneRoundTrip(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, "gatetrip", "gatetrip")
	if err != nil {
		t.Fatal(err)
	}
	forge := json.RawMessage(`{"kind":"github","owner":"o","repo":"r"}`)
	p, _, err := store.CreateProject(ctx, pool, store.CreateProjectParams{
		TenantID: tn.ID, ScopeName: "gatetrip:repo", Identity: "github:o/gatetrip", Forge: forge})
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := store.CreateApiKey(ctx, pool, "gatetrip-admin", p.Scope, nil, tn.ID)
	if err != nil {
		t.Fatal(err)
	}
	var trips tripCounter
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = &trips
	counted, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(counted.Close)
	for name, wctx := range map[string]context.Context{
		"a request":              store.WithRequestKey(ctx, store.RequestKey{ID: key.ID, HomeScope: p.Scope}),
		"a run without a tenant": ctx,
	} {
		for lock, take := range map[string]func(tx pgx.Tx) error{
			"LockForgeTarget": func(tx pgx.Tx) error { return store.LockForgeTarget(wctx, tx, p.ID, p.Forge) },
			"LockProjectForSecret": func(tx pgx.Tx) error {
				_, err := store.LockProjectForSecret(wctx, tx, p.ID)
				return err
			},
		} {
			tx, err := counted.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			before := trips.n.Load()
			err = take(tx)
			got := trips.n.Load() - before
			_ = tx.Rollback(ctx)
			if err != nil {
				t.Fatalf("%s of %s: %v", lock, name, err)
			}
			if got != 2 {
				t.Errorf("%s of %s: %d round trips, want 2 (the gates, the project row)", lock, name, got)
			}
		}
	}
}
