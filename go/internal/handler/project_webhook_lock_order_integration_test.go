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
//	go test -tags=integration ./internal/handler/ -run TestAWebhookSecretWriteAndAProjectDeleteEndWithoutADeadlock -count=1 -v
package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// webhookLockConn is a connection outside the pool the code under test uses.
func webhookLockConn(t *testing.T, pool *pgxpool.Pool) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

// webhookLockWaiters waits, on its own connection and with a deadline on
// every probe, until n sessions of the test's database wait for a lock.
func webhookLockWaiters(t *testing.T, watch *pgx.Conn, n int) {
	t.Helper()
	got := 0
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := watch.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			  WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if got >= n {
			return
		}
	}
	t.Fatalf("%d session(s) wait for a lock, want %d", got, n)
}

func TestAWebhookSecretWriteAndAProjectDeleteEndWithoutADeadlock(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	box := w13Box(t)
	watch := webhookLockConn(t, pool)
	ctx := context.Background()
	for i, method := range []string{http.MethodPost, http.MethodDelete} {
		t.Run(map[string]string{http.MethodPost: "rotation", http.MethodDelete: "deactivation"}[method], func(t *testing.T) {
			p := w13Project(t, pool, []string{"whlockrot", "whlockdel"}[i])
			ar := w13TenantAdmin(p.TenantID, p.Scope)
			w13CreateSecret(t, pool, box, ar, p.ID)

			// The test holds the project row; the delete queues first, the
			// lifecycle request second.
			hold, err := webhookLockConn(t, pool).Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hold.Rollback(ctx) }()
			if _, err := hold.Exec(ctx, `SELECT 1 FROM context_projects WHERE id = $1::uuid FOR UPDATE`, p.ID); err != nil {
				t.Fatal(err)
			}
			deleted := make(chan error, 1)
			go func() {
				_, err := store.DeleteProject(ctx, pool, p.ID)
				deleted <- err
			}()
			webhookLockWaiters(t, watch, 1)
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				rec := httptest.NewRecorder()
				w13SecretRouter(pool, box, ar).ServeHTTP(rec, httptest.NewRequest(method, "/api/project/"+p.ID+"/webhook-secret", nil))
				answered <- rec
			}()
			webhookLockWaiters(t, watch, 2)
			if err := hold.Commit(ctx); err != nil {
				t.Fatal(err)
			}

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
