//go:build integration

// A tenant delete and a server-admin writer of a project — a token set, a
// PATCH that drops the token, a project delete — end without a deadlock,
// whichever of the two tenants the project's creator is a key of:
//
//   - the project's own (issue #618). The writer's key is no key of the
//     tenant, so the delete's key step does not wait for its gate
//     (holdRequestKey); before, the writer held the project row while the key
//     step deleted the creator's key, whose foreign-key SET NULL locked the
//     token's secret row and then waited for the project row, and the writer,
//     given the project row, waited for that secret row (the token set also
//     for the creator's key row its secret write named) — 40P01, the tenant
//     delete rolled back. Now every such writer takes the project tenant's
//     gate after its key's and before the project row
//     (store.holdProjectWriter), the gate whose holders the delete waits for
//     before its key step, which therefore meets none.
//   - another one, whose delete runs (issue #619): the writer holds its
//     project's tenant gate, not that tenant's. That delete's key step takes
//     the project row before the secret rows now, as the writer does
//     (store.detachKeyRefs), and the writer names its own key in the secret,
//     never the creator's.
//
// The order the key step's foreign-key triggers fire in differs per install:
// the live instance fires for the projects first, a fresh test database for
// the secrets first. Each subtest establishes its order on its own database
// (testdb.KeyDeleteFiresFirst). The interleaving is forced: the project row is
// held on a connection of the test's own, the writer queues behind it, the
// tenant delete runs until it waits too, then the row goes.
//
// CTX_LOCK_ROUNDS (default 1) repeats each case with a fresh tenant per
// round; every round counts its 40P01s.
//
//	go test -tags=integration ./internal/forge/ -run TestATenantDeleteAndAServerAdminWriterOfAProject -count=1 -v
//	CTX_LOCK_ROUNDS=200 go test -race -tags=integration ./internal/forge/ -run TestATenantDeleteAndAServerAdminWriterOfAProject -count=1 -timeout 60m
package forge

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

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

// serverAdminKey is the bootstrap key of the database, a key of the default
// tenant with the admin bit, as a request of it carries it.
func serverAdminKey(t *testing.T, pool *pgxpool.Pool) store.RequestKey {
	t.Helper()
	ctx := context.Background()
	created, id, err := store.BootstrapAdminKey(ctx, pool, strings.Repeat("5a", 32), "lo-server-admin")
	if err != nil || !created {
		t.Fatalf("bootstrap admin key: %v %v", created, err)
	}
	var k store.RequestKey
	if err := pool.QueryRow(ctx, `SELECT id::text, home_scope, COALESCE(allowed_scopes, '{}'), COALESCE(write_scopes, '{}')
		  FROM context_api_keys WHERE id = $1::uuid`, id).Scan(&k.ID, &k.HomeScope, &k.AllowedScopes, &k.WriteScopes); err != nil {
		t.Fatal(err)
	}
	return k
}

// createdBy makes a fresh key of the tenant, homed in scope, the creator of
// project p, sets the project's token as a request of that key, and returns
// the key's request and the project row as it reads then.
func createdBy(t *testing.T, pool *pgxpool.Pool, m *SyncManager, p store.ProjectRow, label, scope, tenantID string) (context.Context, store.ProjectRow) {
	t.Helper()
	ctx := context.Background()
	key, _, err := store.CreateApiKey(ctx, pool, label, scope, nil, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_projects SET created_by = $2::uuid WHERE id = $1::uuid`, p.ID, key.ID); err != nil {
		t.Fatal(err)
	}
	kctx := store.WithRequestKey(ctx, store.RequestKey{ID: key.ID, HomeScope: scope})
	row, err := store.GetProjectByID(ctx, pool, p.ID)
	if err != nil || row == nil {
		t.Fatalf("project row: %v", err)
	}
	if err := m.SetToken(kctx, *row, "token-of-the-creator"); err != nil {
		t.Fatal(err)
	}
	if row, err = store.GetProjectByID(ctx, pool, p.ID); err != nil || row == nil {
		t.Fatalf("project row: %v", err)
	}
	return kctx, *row
}

func TestATenantDeleteAndAServerAdminWriterOfAProjectEndWithoutADeadlock(t *testing.T) {
	rounds := lockRounds(t)
	for _, first := range []string{"secrets", "projects"} {
		t.Run(first+" first", func(t *testing.T) {
			pool, m := lockOrderEnv(t)
			testdb.KeyDeleteFiresFirst(t, pool, first)
			w := testdb.NewLockWatcher(t, pool)
			holder := testdb.NewProjectHold(t, pool)
			ctx := context.Background()
			sa := serverAdminKey(t, pool)
			sactx := store.WithRequestKey(ctx, sa)
			writers := []struct {
				name     string
				write    func(ctx context.Context, p store.ProjectRow) error
				projects int // of another tenant, after the writer
				secrets  int
			}{
				{"token rotation", func(ctx context.Context, p store.ProjectRow) error {
					return m.SetToken(ctx, p, "rotated-by-the-server-admin")
				}, 1, 1},
				{"PATCH that drops the token", func(ctx context.Context, p store.ProjectRow) error {
					_, _, err := store.UpdateProject(ctx, pool, p.ID, nil, lockOrderForge(lockOrderB), "")
					return err
				}, 1, 0},
				{"project delete", func(ctx context.Context, p store.ProjectRow) error {
					_, err := store.DeleteProject(ctx, pool, p.ID)
					return err
				}, 0, 0},
			}
			for ci, creator := range []string{"the project's tenant", "another tenant"} {
				for wi, wr := range writers {
					t.Run("creator of "+creator+"/"+wr.name, func(t *testing.T) {
						deadlocks := 0
						for r := 0; r < rounds; r++ {
							slug := fmt.Sprintf("losa%c%d%d%d", first[0], ci, wi, r)
							p := lockOrderProject(t, pool, slug)
							deleted, creatorScope := p.TenantID, p.Scope
							if creator == "another tenant" {
								other, err := store.CreateTenant(ctx, pool, slug+"x", slug+"x")
								if err != nil {
									t.Fatal(err)
								}
								deleted, creatorScope = other.ID, slug+"x:main"
								if _, err := store.AssignTenantScope(ctx, pool, other.ID, creatorScope, nil); err != nil {
									t.Fatal(err)
								}
							}
							_, row := createdBy(t, pool, m, p, slug+"-creator", creatorScope, deleted)

							release := holder.Hold(t, p.ID)
							written := make(chan error, 1)
							go func() { written <- wr.write(sactx, row) }()
							w.Wait(t, 1)
							pruned := make(chan error, 1)
							w.StartDelete(t, func() { pruned <- store.PruneTenant(ctx, pool, deleted, store.APIStamp("", "lock-order")) })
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
							var projects, secrets, named, tenants int
							if err := pool.QueryRow(ctx, `SELECT
								  (SELECT count(*) FROM context_projects WHERE id = $1::uuid),
								  (SELECT count(*) FROM context_secrets WHERE scope = $2),
								  (SELECT count(*) FROM context_projects WHERE id = $1::uuid AND created_by IS NOT NULL)
								  + (SELECT count(*) FROM context_secrets WHERE scope = $2 AND (created_by IS NOT NULL OR rotated_by IS DISTINCT FROM $4::uuid)),
								  (SELECT count(*) FROM context_tenants WHERE id = $3::uuid)`, p.ID, p.Scope, deleted, sa.ID).Scan(&projects, &secrets, &named, &tenants); err != nil {
								t.Fatal(err)
							}
							wantProjects, wantSecrets := 0, 0
							if creator == "another tenant" {
								wantProjects, wantSecrets = wr.projects, wr.secrets
							}
							if projects != wantProjects || secrets != wantSecrets || named != 0 || tenants != 0 {
								t.Errorf("round %d, after the tenant delete: %d project(s), %d secret(s) in its scope, %d of them naming another key than the server-admin's, %d row(s) of the deleted tenant — want %d, %d, 0, 0",
									r, projects, secrets, named, tenants, wantProjects, wantSecrets)
							}
						}
						t.Logf("creator of %s, %s, %s first: %d round(s), %d deadlock(s) (40P01)", creator, wr.name, first, rounds, deadlocks)
					})
				}
			}
		})
	}
}

// A token set names the key that set it, in the secret and in its audit row,
// not the project's creator: with the creator's key gone since the caller
// read the project (another tenant's delete removed it), the server-admin's
// token set answered as if its own key were gone (store.ErrRequestKeyGone, a
// 401).
func TestATokenSetNamesTheKeyThatSetIt(t *testing.T) {
	pool, m := lockOrderEnv(t)
	ctx := context.Background()
	sa := serverAdminKey(t, pool)
	p := lockOrderProject(t, pool, "loname")
	other, err := store.CreateTenant(ctx, pool, "lonamex", "lonamex")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, pool, other.ID, "lonamex:main", nil); err != nil {
		t.Fatal(err)
	}
	_, row := createdBy(t, pool, m, p, "loname-creator", "lonamex:main", other.ID)
	rotatedBy := func() (rotated, actor *string) {
		t.Helper()
		name := store.ForgeTokenSecretName(p.ID)
		if err := pool.QueryRow(ctx, `SELECT
			  (SELECT rotated_by::text FROM context_secrets WHERE scope = $1 AND name = $2),
			  (SELECT api_key_id::text FROM context_settings_audit WHERE entity_type = 'secret' AND scope = $1 AND entity_key = $2 ORDER BY created_at DESC, id DESC LIMIT 1)`,
			p.Scope, name).Scan(&rotated, &actor); err != nil {
			t.Fatal(err)
		}
		return rotated, actor
	}

	sactx := store.WithRequestKey(ctx, sa)
	if err := m.SetToken(sactx, row, "set-by-the-server-admin"); err != nil {
		t.Fatal(err)
	}
	if rotated, actor := rotatedBy(); rotated == nil || *rotated != sa.ID || actor == nil || *actor != sa.ID {
		t.Errorf("a token the server-admin %s set names %v, its audit row %v", sa.ID, keyName(rotated), keyName(actor))
	}

	if err := store.PruneTenant(ctx, pool, other.ID, store.APIStamp("", "lock-order")); err != nil {
		t.Fatal(err)
	}
	if err := m.SetToken(sactx, row, "set-after-the-creator-went"); err != nil {
		t.Errorf("a token set of a key that exists, for a project whose creator's key went: %v, want it done", err)
	}
	if rotated, _ := rotatedBy(); rotated == nil || *rotated != sa.ID {
		t.Errorf("the token set after the creator's key went names %v, want %s", keyName(rotated), sa.ID)
	}
}

func keyName(s *string) string {
	if s == nil {
		return "no key"
	}
	return *s
}
