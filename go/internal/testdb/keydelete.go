//go:build integration

package testdb

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OwnConn is a connection on pool's database outside pool: the code under
// test may take every connection of the pool (max(4, NumCPU)), and a holder
// or an observer of the test that came from it would then wait for one and
// never reach its deadline.
func OwnConn(t *testing.T, pool *pgxpool.Pool) *pgx.Conn {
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

// ProjectHold holds a project row in a transaction on one connection of its
// own, round after round.
type ProjectHold struct{ conn *pgx.Conn }

// NewProjectHold returns a ProjectHold on pool's database.
func NewProjectHold(t *testing.T, pool *pgxpool.Pool) ProjectHold {
	t.Helper()
	return ProjectHold{OwnConn(t, pool)}
}

// Hold locks the project row; the returned func lets it go, and the end of
// the test does when that was not called.
func (h ProjectHold) Hold(t *testing.T, id string) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := h.conn.Begin(ctx) //nolint:forbidigo // the row is held across steps of the test, no closure spans them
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

// LockWatcher counts the sessions of the test's database that wait for a
// lock, on a connection of its own.
type LockWatcher struct{ conn *pgx.Conn }

// NewLockWatcher returns a LockWatcher on pool's database.
func NewLockWatcher(t *testing.T, pool *pgxpool.Pool) LockWatcher {
	t.Helper()
	return LockWatcher{OwnConn(t, pool)}
}

// Wait waits until n sessions wait for a lock; every probe has a deadline.
func (w LockWatcher) Wait(t *testing.T, n int) {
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

// StartDelete starts del, a delete of a tenant, and waits until it stands
// behind a writer: it waits for a lock beside the one that does already, or
// it has marked its tenant and looks again and again for the writers that
// hold the tenant's gate (store.PruneTenant waits for them without queueing
// for the gate). A delete that finds no holder looks once and goes on.
func (w LockWatcher) StartDelete(t *testing.T, del func()) {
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

// keyDeleteTriggerOrder lists the constraint names of the foreign keys from
// context_projects and context_secrets onto context_api_keys in the order
// their delete triggers fire (by trigger name).
func keyDeleteTriggerOrder(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT c.conname FROM pg_trigger tg JOIN pg_constraint c ON c.oid = tg.tgconstraint
		 WHERE tg.tgrelid = 'context_api_keys'::regclass AND (tg.tgtype & 8) <> 0
		   AND c.conrelid IN ('context_projects'::regclass, 'context_secrets'::regclass)
		 ORDER BY tg.tgname`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// recreateForeignKeys drops and adds again the named foreign keys of table,
// with their definitions: their triggers get new oids, and with them new
// names.
func recreateForeignKeys(t *testing.T, pool *pgxpool.Pool, table string, names ...string) {
	t.Helper()
	ctx := context.Background()
	for _, n := range names {
		var def string
		if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = $1 AND conrelid = $2::regclass`,
			n, table).Scan(&def); err != nil {
			t.Fatalf("definition of %s: %v", n, err)
		}
		if _, err := pool.Exec(ctx, `ALTER TABLE `+table+` DROP CONSTRAINT `+n+`, ADD CONSTRAINT `+n+` `+def); err != nil {
			t.Fatalf("re-create %s: %v", n, err)
		}
	}
}

// KeyDeleteFiresFirst makes the delete triggers of the foreign keys of one
// table onto context_api_keys fire before the other's: first is "secrets" or
// "projects". The order follows the triggers' generated names
// (RI_ConstraintTrigger_a_<oid>, compared as text), which differ per install,
// so a test of the tenant-delete's key step runs with both. A text comparison
// of oids of different lengths may put a re-created trigger first; the loop
// re-creates until the order holds, and fails the test if it does not.
func KeyDeleteFiresFirst(t *testing.T, pool *pgxpool.Pool, first string) {
	t.Helper()
	const project = "context_projects_created_by_fkey"
	projectsFirst := func(order []string) bool { return len(order) == 3 && order[0] == project }
	secretsFirst := func(order []string) bool { return len(order) == 3 && order[2] == project }
	for i := 0; i < 4; i++ {
		order := keyDeleteTriggerOrder(t, pool)
		switch {
		case first == "secrets" && secretsFirst(order), first == "projects" && projectsFirst(order):
			t.Logf("delete triggers fire for %v", order)
			return
		case first == "secrets":
			recreateForeignKeys(t, pool, "context_projects", project)
		default:
			recreateForeignKeys(t, pool, "context_secrets", "context_secrets_created_by_fkey", "context_secrets_rotated_by_fkey")
		}
	}
	t.Fatalf("the delete triggers do not fire for the %s first: %v", first, keyDeleteTriggerOrder(t, pool))
}
