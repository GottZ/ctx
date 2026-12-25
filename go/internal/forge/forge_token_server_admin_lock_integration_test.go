//go:build integration

// The key a token set names (issue #619), and what the tests of a project's
// writers beside a tenant delete share: the rounds, the server-admin's key,
// the creator's (TestProjectWritersBesideATenantDelete has the matrix).
package forge

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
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
