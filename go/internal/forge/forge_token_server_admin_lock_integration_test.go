//go:build integration

// A tenant delete and a server-admin writer of one of the tenant's projects
// — a token set, a PATCH that drops the token, a project delete — end
// without a deadlock. The writer's key is no key of the tenant, so the
// delete's key step does not wait for its gate (holdRequestKey); before,
// the writer held the project row while the key step deleted the project
// creator's key, whose foreign-key SET NULL locked the token's secret row
// and then waited for the project row, and the writer, given the project
// row, waited for that secret row (the token set also for the creator's key
// row its secret write names) — 40P01, the tenant delete rolled back. Now
// every such writer takes the project tenant's gate after its key's and
// before the project row (store.holdProjectTenant), the gate the delete's
// first step takes exclusively: the delete waits for the writer, and its
// key step meets none.
//
// The order the key step's foreign-key triggers fire in follows their
// generated names (RI_ConstraintTrigger_a_<oid>, compared as text), which
// differ per install: the live instance fires for the projects first, a
// fresh test database for the secrets first. Each subtest establishes its
// order on its own database by re-creating the foreign keys that are to
// fire later (a new oid), and checks it in pg_trigger before it runs. The
// interleaving is forced: the project row is held on a connection of the
// test's own, the writer queues behind it, the tenant delete runs until it
// waits too, then the row goes.
//
// CTX_LOCK_ROUNDS (default 1) repeats each writer/order pair with a fresh
// tenant per round; every round counts its 40P01s.
//
//	go test -tags=integration ./internal/forge/ -run TestATenantDeleteAndAServerAdminWriterOfItsProject -count=1 -v
//	CTX_LOCK_ROUNDS=200 go test -race -tags=integration ./internal/forge/ -run TestATenantDeleteAndAServerAdminWriterOfItsProject -count=1 -timeout 60m
package forge

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
)

// riDeleteTriggerOrder lists the constraint names of the foreign keys from
// context_projects and context_secrets onto context_api_keys in the order
// their delete triggers fire (by trigger name).
func riDeleteTriggerOrder(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT c.conname FROM pg_trigger tg JOIN pg_constraint c ON c.oid = tg.tgconstraint
		 WHERE tg.tgrelid = 'context_api_keys'::regclass AND (tg.tgtype & 8) <> 0
		   AND c.conrelid IN ('context_projects'::regclass, 'context_secrets'::regclass)
		 ORDER BY tg.tgname`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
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

// fireFirst makes the delete triggers of one table fire before the other's:
// "secrets" or "projects". A text comparison of oids of different lengths
// may put a re-created trigger first; the loop re-creates until the order
// holds, and fails the test if it does not.
func fireFirst(t *testing.T, pool *pgxpool.Pool, first string) {
	t.Helper()
	projectsFirst := func(order []string) bool { return len(order) == 3 && order[0] == "context_projects_created_by_fkey" }
	secretsFirst := func(order []string) bool { return len(order) == 3 && order[2] == "context_projects_created_by_fkey" }
	for i := 0; i < 4; i++ {
		order := riDeleteTriggerOrder(t, pool)
		switch {
		case first == "secrets" && secretsFirst(order), first == "projects" && projectsFirst(order):
			t.Logf("delete triggers fire for %v", order)
			return
		case first == "secrets":
			recreateForeignKeys(t, pool, "context_projects", "context_projects_created_by_fkey")
		default:
			recreateForeignKeys(t, pool, "context_secrets", "context_secrets_created_by_fkey", "context_secrets_rotated_by_fkey")
		}
	}
	t.Fatalf("the delete triggers do not fire for the %s first: %v", first, riDeleteTriggerOrder(t, pool))
}

// rowHolder holds a project row in a transaction on one connection of the
// test's own, round after round (holdProject opens a connection per call,
// which a run of many rounds would exhaust).
type rowHolder struct{ conn *pgx.Conn }

func (h rowHolder) hold(t *testing.T, id string) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := h.conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM context_projects WHERE id = $1::uuid FOR UPDATE`, id); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	done := false
	t.Cleanup(func() {
		if !done {
			_ = tx.Rollback(ctx)
		}
	})
	return func() {
		done = true
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func lockRounds(t *testing.T) int {
	t.Helper()
	s := os.Getenv("CTX_LOCK_ROUNDS")
	if s == "" {
		return 1
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		t.Fatalf("CTX_LOCK_ROUNDS=%q, want a positive number", s)
	}
	return n
}

func TestATenantDeleteAndAServerAdminWriterOfItsProjectEndWithoutADeadlock(t *testing.T) {
	rounds := lockRounds(t)
	for _, first := range []string{"secrets", "projects"} {
		t.Run(first+" first", func(t *testing.T) {
			pool, m := lockOrderEnv(t)
			fireFirst(t, pool, first)
			w := newLockWatcher(t, pool)
			holder := rowHolder{dedicatedConn(t, pool)}
			ctx := context.Background()
			// The server-admin: the bootstrap key of the database, a key of the
			// default tenant with the admin bit.
			created, saID, err := store.BootstrapAdminKey(ctx, pool, strings.Repeat("5a", 32), "lo-server-admin")
			if err != nil || !created {
				t.Fatalf("bootstrap admin key: %v %v", created, err)
			}
			var sa store.RequestKey
			if err := pool.QueryRow(ctx, `SELECT id::text, home_scope, COALESCE(allowed_scopes, '{}'), COALESCE(write_scopes, '{}')
				  FROM context_api_keys WHERE id = $1::uuid`, saID).Scan(&sa.ID, &sa.HomeScope, &sa.AllowedScopes, &sa.WriteScopes); err != nil {
				t.Fatal(err)
			}
			sactx := store.WithRequestKey(ctx, sa)
			writers := []struct {
				name  string
				write func(ctx context.Context, p store.ProjectRow) error
			}{
				{"token rotation", func(ctx context.Context, p store.ProjectRow) error {
					return m.SetToken(ctx, p, "rotated-by-the-server-admin")
				}},
				{"PATCH that drops the token", func(ctx context.Context, p store.ProjectRow) error {
					_, _, err := store.UpdateProject(ctx, pool, p.ID, nil, lockOrderForge(lockOrderB))
					return err
				}},
				{"project delete", func(ctx context.Context, p store.ProjectRow) error {
					_, err := store.DeleteProject(ctx, pool, p.ID)
					return err
				}},
			}
			for wi, wr := range writers {
				t.Run(wr.name, func(t *testing.T) {
					deadlocks := 0
					for r := 0; r < rounds; r++ {
						slug := fmt.Sprintf("losa%c%d%d", first[0], wi, r)
						p := lockOrderProject(t, pool, slug)
						// The project's creator is a key of its tenant (a
						// tenant-admin made it); its token, set by that admin,
						// names the creator too.
						key, _, err := store.CreateApiKey(ctx, pool, slug+"-admin", p.Scope, nil, p.TenantID)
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
						if err := m.SetToken(ctx, *row, "token-of-the-tenant-admin"); err != nil {
							t.Fatal(err)
						}
						if row, err = store.GetProjectByID(ctx, pool, p.ID); err != nil || row == nil {
							t.Fatalf("project row: %v", err)
						}

						release := holder.hold(t, p.ID)
						written := make(chan error, 1)
						go func() { written <- wr.write(sactx, *row) }()
						w.wait(t, 1)
						pruned := make(chan error, 1)
						go func() { pruned <- store.PruneTenant(ctx, pool, p.TenantID, store.APIStamp("", "lock-order")) }()
						w.wait(t, 2)
						release()
						errWrite, errPrune := within(t, "writer", (<-chan error)(written)), within(t, "tenant delete", (<-chan error)(pruned))
						if isDeadlock(errWrite) || isDeadlock(errPrune) {
							deadlocks++
							t.Errorf("round %d: deadlock — writer %v, tenant delete %v", r, errWrite, errPrune)
							continue
						}
						if errWrite != nil || errPrune != nil {
							t.Errorf("round %d: writer %v, tenant delete %v — want both done", r, errWrite, errPrune)
						}
						var projects, secrets, tenants int
						if err := pool.QueryRow(ctx, `SELECT
							  (SELECT count(*) FROM context_projects WHERE id = $1::uuid),
							  (SELECT count(*) FROM context_secrets WHERE scope = $2),
							  (SELECT count(*) FROM context_tenants WHERE id = $3::uuid)`, p.ID, p.Scope, p.TenantID).Scan(&projects, &secrets, &tenants); err != nil {
							t.Fatal(err)
						}
						if projects != 0 || secrets != 0 || tenants != 0 {
							t.Errorf("round %d, after the tenant delete: %d project(s), %d secret(s) in its scope, %d tenant row(s) — want none", r, projects, secrets, tenants)
						}
					}
					t.Logf("%s, %s first: %d round(s), %d deadlock(s) (40P01)", wr.name, first, rounds, deadlocks)
				})
			}
		})
	}
}
