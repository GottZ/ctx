//go:build integration

// The webhook-secret lifecycle takes the request's gate and the project row
// before the secret row (store.LockProjectForSecret), the order of every
// writer of a project's secret — store.DeleteProject among them. Before, the
// lifecycle took the secret row and then the project row: a rotation or a
// deactivation that met a project delete holding the project row ended in a
// deadlock (40P01, a 500 for the request PostgreSQL rolled back). Now the
// delete that comes first drains the webhook secret with the project, and the
// lifecycle request behind it finds no project (404).
//
// It takes the project tenant's gate as well (issue #619): a server-admin's
// rotation or deactivation met the key step of a tenant delete in a deadlock
// where the foreign keys of a deleted key fire for the secrets first. A
// rotation or deactivation of a project whose tenant is being deleted answers
// 409, and the delete of another tenant, whose key created the project, takes
// the two rows in the lifecycle's order (store.detachKeyRefs).
//
//	go test -tags=integration ./internal/handler/ -run 'TestAWebhookSecretWriteAndA|TestAWebhookSecretWriteOfAnOffboardingTenant' -count=1 -v
package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestAWebhookSecretWriteAndAProjectDeleteEndWithoutADeadlock(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	box := w13Box(t)
	watch := testdb.NewLockWatcher(t, pool)
	holder := testdb.NewProjectHold(t, pool)
	ctx := context.Background()
	for i, method := range []string{http.MethodPost, http.MethodDelete} {
		t.Run(map[string]string{http.MethodPost: "rotation", http.MethodDelete: "deactivation"}[method], func(t *testing.T) {
			p := w13Project(t, pool, []string{"whlockrot", "whlockdel"}[i])
			ar := w13TenantAdmin(p.TenantID, p.Scope)
			w13CreateSecret(t, pool, box, ar, p.ID)

			// The test holds the project row; the delete queues first, the
			// lifecycle request second.
			release := holder.Hold(t, p.ID)
			deleted := make(chan error, 1)
			go func() {
				_, err := store.DeleteProject(ctx, pool, p.ID)
				deleted <- err
			}()
			watch.Wait(t, 1)
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				rec := httptest.NewRecorder()
				w13SecretRouter(pool, box, ar).ServeHTTP(rec, httptest.NewRequest(method, "/api/project/"+p.ID+"/webhook-secret", nil))
				answered <- rec
			}()
			watch.Wait(t, 2)
			release()

			var errDelete error
			var rec *httptest.ResponseRecorder
			select {
			case errDelete = <-deleted:
			case <-time.After(30 * time.Second):
				t.Fatal("the project delete did not finish within 30 s")
			}
			select {
			case rec = <-answered:
			case <-time.After(30 * time.Second):
				t.Fatal("the webhook-secret request did not finish within 30 s")
			}
			var pe *pgconn.PgError
			if errors.As(errDelete, &pe) && pe.Code == "40P01" {
				t.Fatalf("deadlock: project delete %v, webhook-secret %s %d %s", errDelete, method, rec.Code, rec.Body.String())
			}
			if errDelete != nil || rec.Code != http.StatusNotFound {
				t.Errorf("project delete %v, webhook-secret %s %d %s — want the delete done and 404", errDelete, method, rec.Code, rec.Body.String())
			}
			var projects, secrets int
			if err := pool.QueryRow(ctx, `SELECT
				  (SELECT count(*) FROM context_projects WHERE id = $1::uuid),
				  (SELECT count(*) FROM context_secrets WHERE scope = $2 AND name = $3)`,
				p.ID, p.Scope, store.WebhookSecretName(p.ID)).Scan(&projects, &secrets); err != nil {
				t.Fatal(err)
			}
			if projects != 0 || secrets != 0 {
				t.Errorf("after the delete: %d project(s), %d webhook secret(s) — want none", projects, secrets)
			}
		})
	}
}

// webhookServerAdmin is the bootstrap key of the database, a key of the
// default tenant with the admin bit, as the authentication hands it on: the
// auth result and the request's key.
func webhookServerAdmin(t *testing.T, pool *pgxpool.Pool) (*auth.AuthResult, store.RequestKey) {
	t.Helper()
	ctx := context.Background()
	const plain = "webhook-lock-server-admin-key"
	if _, _, err := store.BootstrapAdminKey(ctx, pool, plain, "whlock-server-admin"); err != nil {
		t.Fatal(err)
	}
	ar, err := auth.Authenticate(ctx, pool, plain)
	if err != nil || !ar.IsServerAdmin() {
		t.Fatalf("the bootstrap key does not authenticate as a server-admin: %+v %v", ar, err)
	}
	return ar, store.RequestKey{ID: ar.ApiKeyID, HomeScope: ar.HomeScope, AllowedScopes: ar.AllowedScopes, WriteScopes: ar.WriteScopes}
}

func TestAWebhookSecretWriteAndATenantDeleteEndWithoutADeadlock(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	rounds := 1
	if n, err := strconv.Atoi(os.Getenv("CTX_LOCK_ROUNDS")); err == nil && n > 0 {
		rounds = n
	}
	box := w13Box(t)
	ctx := context.Background()
	for _, first := range []string{"secrets", "projects"} {
		t.Run(first+" first", func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			testdb.KeyDeleteFiresFirst(t, pool, first)
			watch := testdb.NewLockWatcher(t, pool)
			holder := testdb.NewProjectHold(t, pool)
			sa, saKey := webhookServerAdmin(t, pool)
			for ci, creator := range []string{"the project's tenant", "another tenant"} {
				for mi, method := range []string{http.MethodPost, http.MethodDelete} {
					t.Run("creator of "+creator+"/"+map[string]string{http.MethodPost: "rotation", http.MethodDelete: "deactivation"}[method], func(t *testing.T) {
						deadlocks := 0
						for r := range rounds {
							slug := fmt.Sprintf("whten%c%d%d%d", first[0], ci, mi, r)
							p := w13Project(t, pool, slug)
							deleted, creatorScope := p.TenantID, p.Scope
							if creator == "another tenant" {
								other := w13Project(t, pool, slug+"x")
								deleted, creatorScope = other.TenantID, other.Scope
							}
							key, _, err := store.CreateApiKey(ctx, pool, slug+"-creator", creatorScope, nil, deleted)
							if err != nil {
								t.Fatal(err)
							}
							if _, err := pool.Exec(ctx, `UPDATE context_projects SET created_by = $2::uuid WHERE id = $1::uuid`, p.ID, key.ID); err != nil {
								t.Fatal(err)
							}
							// The creator set the webhook secret: its row names that key.
							creatorAR := w13TenantAdmin(p.TenantID, p.Scope)
							creatorAR.ApiKeyID = key.ID
							w13CreateSecret(t, pool, box, creatorAR, p.ID)

							release := holder.Hold(t, p.ID)
							answered := make(chan *httptest.ResponseRecorder, 1)
							go func() {
								rec := httptest.NewRecorder()
								req := httptest.NewRequest(method, "/api/project/"+p.ID+"/webhook-secret", nil)
								w13SecretRouter(pool, box, sa).ServeHTTP(rec, req.WithContext(store.WithRequestKey(req.Context(), saKey)))
								answered <- rec
							}()
							watch.Wait(t, 1)
							pruned := make(chan error, 1)
							watch.StartDelete(t, func() { pruned <- store.PruneTenant(ctx, pool, deleted, store.APIStamp("", "whlock")) })
							release()
							var rec *httptest.ResponseRecorder
							var errPrune error
							for range 2 {
								select {
								case rec = <-answered:
								case errPrune = <-pruned:
								case <-time.After(30 * time.Second):
									t.Fatal("the webhook-secret request and the tenant delete did not both finish within 30 s")
								}
							}
							var pe *pgconn.PgError
							if (errors.As(errPrune, &pe) && pe.Code == "40P01") || rec.Code == http.StatusInternalServerError {
								deadlocks++
								t.Errorf("round %d: deadlock — tenant delete %v, webhook-secret %s %d %s", r, errPrune, method, rec.Code, rec.Body.String())
								continue
							}
							if errPrune != nil || rec.Code != http.StatusOK {
								t.Errorf("round %d: tenant delete %v, webhook-secret %s %d %s — want both done", r, errPrune, method, rec.Code, rec.Body.String())
							}
							var projects, secrets, named, tenants int
							if err := pool.QueryRow(ctx, `SELECT
								  (SELECT count(*) FROM context_projects WHERE id = $1::uuid),
								  (SELECT count(*) FROM context_secrets WHERE scope = $2),
								  (SELECT count(*) FROM context_projects WHERE id = $1::uuid AND created_by IS NOT NULL)
								  + (SELECT count(*) FROM context_secrets WHERE scope = $2 AND (created_by IS NOT NULL OR rotated_by IS DISTINCT FROM $4::uuid)),
								  (SELECT count(*) FROM context_tenants WHERE id = $3::uuid)`,
								p.ID, p.Scope, deleted, saKey.ID).Scan(&projects, &secrets, &named, &tenants); err != nil {
								t.Fatal(err)
							}
							wantProjects, wantSecrets := 0, 0
							if creator == "another tenant" {
								wantProjects = 1
								if method == http.MethodPost {
									wantSecrets = 1
								}
							}
							if projects != wantProjects || secrets != wantSecrets || named != 0 || tenants != 0 {
								t.Errorf("round %d, after the tenant delete: %d project(s), %d webhook secret(s), %d of them naming another key than the server-admin's, %d row(s) of the deleted tenant — want %d, %d, 0, 0",
									r, projects, secrets, named, tenants, wantProjects, wantSecrets)
							}
						}
						t.Logf("creator of %s, %s, %s first: %d round(s), %d deadlock(s) (40P01)", creator, method, first, rounds, deadlocks)
					})
				}
			}
		})
	}
}

// A rotation or deactivation of a project whose tenant's delete has begun is
// refused with the 409 of PATCH and DELETE /api/project/{id}, and writes
// nothing; a suspended tenant's server-admin still administers its projects.
func TestAWebhookSecretWriteOfAnOffboardingTenantIsRefusedAndOfASuspendedOneIsNot(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	box := w13Box(t)
	ctx := context.Background()
	sa, saKey := webhookServerAdmin(t, pool)
	call := func(method, id string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/project/"+id+"/webhook-secret", nil)
		w13SecretRouter(pool, box, sa).ServeHTTP(rec, req.WithContext(store.WithRequestKey(req.Context(), saKey)))
		return rec
	}
	sealed := func(p *store.ProjectRow) (nonce []byte, ref *string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT s.nonce, p.webhook_secret_ref FROM context_projects p
			  LEFT JOIN context_secrets s ON s.scope = p.scope AND s.name = $2 WHERE p.id = $1::uuid`,
			p.ID, store.WebhookSecretName(p.ID)).Scan(&nonce, &ref); err != nil {
			t.Fatal(err)
		}
		return nonce, ref
	}

	off := w13Project(t, pool, "whoff")
	if rec := call(http.MethodPost, off.ID); rec.Code != http.StatusOK {
		t.Fatalf("rotation of an active tenant's project: %d %s", rec.Code, rec.Body.String())
	}
	nonce, ref := sealed(off)
	// As the delete's first step sets it (markTenantOffboarding).
	if _, err := pool.Exec(ctx, `UPDATE context_tenants SET status = 'offboarding', updated_at = now() WHERE id = $1::uuid`, off.TenantID); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		if rec := call(method, off.ID); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), tenantOffboardingMsg) {
			t.Errorf("%s of a project whose tenant's delete has begun: %d %s, want 409 %q", method, rec.Code, rec.Body.String(), tenantOffboardingMsg)
		}
	}
	if n, now := sealed(off); !bytes.Equal(n, nonce) || now == nil || *now != *ref {
		t.Errorf("the refused writes changed the secret or its ref")
	}

	sus := w13Project(t, pool, "whsus")
	if _, err := store.UpdateTenant(ctx, pool, sus.TenantID, "suspended", ""); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		if rec := call(method, sus.ID); rec.Code != http.StatusOK {
			t.Errorf("%s of a suspended tenant's project: %d %s, want 200", method, rec.Code, rec.Body.String())
		}
	}
}
