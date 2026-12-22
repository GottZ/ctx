//go:build integration

// The writers of a project's forge token take their locks in one order —
// the request's gate, the project row, then the token's secret row: the
// token set (SyncManager.SetToken), the PATCH that drops a token
// (store.UpdateProject) and the project delete (store.DeleteProject).
// Before, the token set and the delete took the secret row first and the
// PATCH locked the secret row only when it was visible: a PATCH that met two
// token sets of a project's first token ended in a deadlock (40P01, a 500 for
// the request PostgreSQL rolled back), a PATCH that met a token rotation did
// so as soon as its secret lock went, and a delete that waited behind a first
// token set left that token's sealed secret behind with no project naming it.
//
// Each test holds the project row in a transaction of its own while the
// writers queue up behind it in a known order, then lets them go.
//
//	go test -tags=integration ./internal/forge/ -run 'TestTwoTokenSetsAndAPatch|TestATokenRotationAndAPatch|TestADeleteBehindATokenSet|TestATenantDeleteWaits' -count=1 -v
package forge

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	lockOrderA = "https://forge-a.example.com/api/v3"
	lockOrderB = "https://forge-b.example.com/api/v3"
)

func lockOrderForge(base string) json.RawMessage {
	return json.RawMessage(`{"kind":"github","owner":"o","repo":"r","api_base":"` + base + `"}`)
}

// lockOrderEnv is a sync manager with a sealbox over a fresh database.
func lockOrderEnv(t *testing.T) (*pgxpool.Pool, *SyncManager) {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	box, err := sealbox.New(hex.EncodeToString([]byte(strings.Repeat("o", 32))), "")
	if err != nil {
		t.Fatal(err)
	}
	m := mgr(pool, okTenant, okPolicy, nil, nil)
	m.openBox = func() (*sealbox.Box, error) { return box, nil }
	return pool, m
}

// lockOrderProject is a project against forge A, as its row reads.
func lockOrderProject(t *testing.T, pool *pgxpool.Pool, slug string) store.ProjectRow {
	t.Helper()
	ctx := context.Background()
	p := seedIFProject(t, pool, slug)
	if _, _, err := store.UpdateProject(ctx, pool, p.ID, nil, lockOrderForge(lockOrderA)); err != nil {
		t.Fatal(err)
	}
	row, err := store.GetProjectByID(ctx, pool, p.ID)
	if err != nil || row == nil {
		t.Fatalf("project row: %v", err)
	}
	return *row
}

// dedicatedConn is a connection outside the pool the code under test uses:
// the pool holds max(4, NumCPU) connections, and the writers of a test take
// up to three of them — a holder or an observer from the same pool would wait
// for a fifth on a runner with four CPUs and never reach its deadline.
func dedicatedConn(t *testing.T, pool *pgxpool.Pool) *pgx.Conn {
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

// holdProject locks the project row in a transaction on a connection of the
// test's own; the returned func lets it go.
func holdProject(t *testing.T, pool *pgxpool.Pool, id string) func() {
	t.Helper()
	ctx := context.Background()
	tx, err := dedicatedConn(t, pool).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM context_projects WHERE id = $1::uuid FOR UPDATE`, id); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			_ = tx.Rollback(ctx)
		}
	})
	return func() {
		released = true
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// lockWatcher counts the sessions of the test's database that wait for a
// lock, on a connection of its own.
type lockWatcher struct{ conn *pgx.Conn }

func newLockWatcher(t *testing.T, pool *pgxpool.Pool) lockWatcher {
	t.Helper()
	return lockWatcher{dedicatedConn(t, pool)}
}

// wait waits until n sessions wait for a lock; every probe has a deadline.
func (w lockWatcher) wait(t *testing.T, n int) {
	t.Helper()
	got := 0
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := w.conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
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

// startDelete starts del, a delete of a tenant, and waits until it stands
// behind a writer: it waits for a lock beside the one that does already, or
// it has marked its tenant and looks again and again for the writers that
// hold the tenant's gate (store.PruneTenant waits for them without queueing
// for the gate). A delete that finds no holder looks once and goes on.
func (w lockWatcher) startDelete(t *testing.T, del func()) {
	t.Helper()
	ctx := context.Background()
	var since time.Time
	if err := w.conn.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&since); err != nil {
		t.Fatal(err)
	}
	go del()
	looks := map[time.Time]bool{}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var waiting int
		var look *time.Time
		if err := w.conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE wait_event_type = 'Lock')::int,
			  max(query_start) FILTER (WHERE query LIKE '%pg_locks l%ctx:run-tenant%' AND pid <> pg_backend_pid() AND query_start > $1)
			  FROM pg_stat_activity WHERE datname = current_database()`, since).Scan(&waiting, &look); err != nil {
			t.Fatal(err)
		}
		if look != nil {
			looks[*look] = true
		}
		if waiting >= 2 || len(looks) >= 2 {
			return
		}
	}
	t.Fatal("the tenant delete does not wait for the writer")
}

// within receives from c, or fails the test after 30 s.
func within[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not finish within 30 s", what)
		panic("unreachable")
	}
}

func isDeadlock(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "40P01"
}

// tokenState is the project's token ref and the count of its sealed secrets.
func tokenState(t *testing.T, pool *pgxpool.Pool, p store.ProjectRow) (ref *string, secrets int) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `SELECT
		  (SELECT token_secret FROM context_projects WHERE id = $1::uuid),
		  (SELECT count(*) FROM context_secrets WHERE scope = $2 AND name = $3)`,
		p.ID, p.Scope, "forge.token."+p.ID).Scan(&ref, &secrets)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	return ref, secrets
}

type patchResult struct {
	dropped bool
	err     error
}

// patchToB is what PATCH /api/project/{id} writes after validateForge.
func patchToB(pool *pgxpool.Pool, id string) <-chan patchResult {
	done := make(chan patchResult, 1)
	go func() {
		_, dropped, err := store.UpdateProject(context.Background(), pool, id, nil, lockOrderForge(lockOrderB))
		done <- patchResult{dropped, err}
	}()
	return done
}

func setToken(m *SyncManager, p store.ProjectRow, token string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.SetToken(context.Background(), p, token) }()
	return done
}

// A PATCH to another target between two token sets of a project's first
// token: the first token set commits, the PATCH drops its token, the second
// token set finds the target changed. No deadlock, nothing left behind.
func TestTwoTokenSetsAndAPatchOfOneProjectEndWithoutADeadlock(t *testing.T) {
	pool, m := lockOrderEnv(t)
	w := newLockWatcher(t, pool)
	for i := 0; i < 5; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			p := lockOrderProject(t, pool, fmt.Sprintf("lotwo%d", i))
			release := holdProject(t, pool, p.ID)
			first := setToken(m, p, "first-token-for-a")
			w.wait(t, 1)
			patch := patchToB(pool, p.ID)
			w.wait(t, 2)
			second := setToken(m, p, "second-token-for-a")
			w.wait(t, 3)
			release()
			errFirst, pr, errSecond := within(t, "first token set", first), within(t, "PATCH", patch), within(t, "second token set", second)
			if isDeadlock(errFirst) || isDeadlock(pr.err) || isDeadlock(errSecond) {
				t.Fatalf("deadlock: first token set %v, PATCH %v, second token set %v", errFirst, pr.err, errSecond)
			}
			if errFirst != nil || pr.err != nil || !pr.dropped || !errors.Is(errSecond, store.ErrForgeTargetChanged) {
				t.Errorf("first token set %v, PATCH dropped %v (%v), second token set %v — want nil, a dropped token, ErrForgeTargetChanged",
					errFirst, pr.dropped, pr.err, errSecond)
			}
			if ref, n := tokenState(t, pool, p); ref != nil || n != 0 {
				t.Errorf("after the three writes: token ref %v, %d sealed secret(s) — want none", ref, n)
			}
		})
	}
}

// A token rotation that queues behind a PATCH to another target: the PATCH
// drops the old token, the rotation finds the target changed. Before the
// order was one, the PATCH held the project row and waited for the secret
// row the rotation held while it waited for the project row (40P01) unless
// the PATCH had locked the secret row first.
func TestATokenRotationAndAPatchEndWithoutADeadlock(t *testing.T) {
	pool, m := lockOrderEnv(t)
	w := newLockWatcher(t, pool)
	for i := 0; i < 5; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			p := lockOrderProject(t, pool, fmt.Sprintf("lorot%d", i))
			if err := m.SetToken(context.Background(), p, "old-token-for-a"); err != nil {
				t.Fatal(err)
			}
			release := holdProject(t, pool, p.ID)
			patch := patchToB(pool, p.ID)
			w.wait(t, 1)
			rotation := setToken(m, p, "rotated-token-for-a")
			w.wait(t, 2)
			release()
			pr, errRotation := within(t, "PATCH", patch), within(t, "rotation", rotation)
			if isDeadlock(pr.err) || isDeadlock(errRotation) {
				t.Fatalf("deadlock: PATCH %v, rotation %v", pr.err, errRotation)
			}
			if pr.err != nil || !pr.dropped || !errors.Is(errRotation, store.ErrForgeTargetChanged) {
				t.Errorf("PATCH dropped %v (%v), rotation %v — want a dropped token and ErrForgeTargetChanged", pr.dropped, pr.err, errRotation)
			}
			if ref, n := tokenState(t, pool, p); ref != nil || n != 0 {
				t.Errorf("after the PATCH and the rotation: token ref %v, %d sealed secret(s) — want none", ref, n)
			}
		})
	}
}

// A project delete that queues behind the token set of the project's first
// token drains that token's sealed secret with the project.
func TestADeleteBehindATokenSetLeavesNoSecret(t *testing.T) {
	pool, m := lockOrderEnv(t)
	w := newLockWatcher(t, pool)
	p := lockOrderProject(t, pool, "lodel")
	release := holdProject(t, pool, p.ID)
	set := setToken(m, p, "token-for-a")
	w.wait(t, 1)
	deleted := make(chan error, 1)
	go func() {
		_, err := store.DeleteProject(context.Background(), pool, p.ID)
		deleted <- err
	}()
	w.wait(t, 2)
	release()
	errSet, errDelete := within(t, "token set", set), within(t, "delete", (<-chan error)(deleted))
	if errSet != nil || errDelete != nil {
		t.Fatalf("token set %v, delete %v — want both done", errSet, errDelete)
	}
	got, err := store.GetProjectByID(context.Background(), pool, p.ID)
	if err != nil || got != nil {
		t.Fatalf("project after the delete: %v %v, want none", got, err)
	}
	if _, n := tokenState(t, pool, p); n != 0 {
		t.Errorf("sealed secrets of the deleted project: %d, want 0", n)
	}
}

// A tenant delete whose key step runs while a tenant-admin writer of one of
// the tenant's projects waits for the project row: the writer holds its
// key's gate (holdRequestKey, taken before the project row), so the key step
// waits for it and the delete runs after it. Without the gate the writer
// waited for the project row with nothing held, the key step's foreign-key
// SET NULL took the token's secret row and then waited for the project row,
// and the writer, given the project row, waited for that secret row — a
// deadlock on an install whose triggers fire for the secrets first (the test
// database's order).
func TestATenantDeleteWaitsForATenantAdminWriterOfItsProject(t *testing.T) {
	pool, m := lockOrderEnv(t)
	w := newLockWatcher(t, pool)
	ctx := context.Background()
	writers := map[string]func(ctx context.Context, p store.ProjectRow) error{
		"token rotation": func(ctx context.Context, p store.ProjectRow) error {
			return m.SetToken(ctx, p, "rotated-token-for-a")
		},
		"PATCH that drops the token": func(ctx context.Context, p store.ProjectRow) error {
			_, _, err := store.UpdateProject(ctx, pool, p.ID, nil, lockOrderForge(lockOrderB))
			return err
		},
		"project delete": func(ctx context.Context, p store.ProjectRow) error {
			_, err := store.DeleteProject(ctx, pool, p.ID)
			return err
		},
	}
	n := 0
	for name, write := range writers {
		n++
		t.Run(name, func(t *testing.T) {
			p := lockOrderProject(t, pool, fmt.Sprintf("lokey%d", n))
			// The project's creator is a key of its tenant, the key the
			// tenant-admin writer authenticated with; its token is set.
			key, _, err := store.CreateApiKey(ctx, pool, fmt.Sprintf("lokey%d-admin", n), p.Scope, nil, p.TenantID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE context_projects SET created_by = $2::uuid WHERE id = $1::uuid`, p.ID, key.ID); err != nil {
				t.Fatal(err)
			}
			row, err := store.GetProjectByID(ctx, pool, p.ID)
			if err != nil || row == nil {
				t.Fatalf("project row: %v", err)
			}
			if err := m.SetToken(ctx, *row, "token-for-a"); err != nil {
				t.Fatal(err)
			}
			if row, err = store.GetProjectByID(ctx, pool, p.ID); err != nil || row == nil {
				t.Fatalf("project row: %v", err)
			}
			wctx := store.WithRequestKey(ctx, store.RequestKey{ID: key.ID, HomeScope: p.Scope})

			release := holdProject(t, pool, p.ID)
			written := make(chan error, 1)
			go func() { written <- write(wctx, *row) }()
			w.wait(t, 1)
			pruned := make(chan error, 1)
			w.startDelete(t, func() { pruned <- store.PruneTenant(ctx, pool, p.TenantID, store.APIStamp("", "lock-order")) })
			release()
			errWrite, errPrune := within(t, "writer", (<-chan error)(written)), within(t, "tenant delete", (<-chan error)(pruned))
			if isDeadlock(errWrite) || isDeadlock(errPrune) {
				t.Fatalf("deadlock: writer %v, tenant delete %v", errWrite, errPrune)
			}
			if errWrite != nil || errPrune != nil {
				t.Errorf("writer %v, tenant delete %v — want both done", errWrite, errPrune)
			}
			var projects, secrets int
			if err := pool.QueryRow(ctx, `SELECT
				  (SELECT count(*) FROM context_projects WHERE id = $1::uuid),
				  (SELECT count(*) FROM context_secrets WHERE scope = $2)`, p.ID, p.Scope).Scan(&projects, &secrets); err != nil {
				t.Fatal(err)
			}
			if projects != 0 || secrets != 0 {
				t.Errorf("after the tenant delete: %d project(s), %d secret(s) in its scope — want none", projects, secrets)
			}
		})
	}
}
