//go:build integration

package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestSettingsCosineReplacementNamesTheFallbackOfARollback (issue #660,
// point 7): a cosine-scale write that replaces a value of another model warns
// that the value left the row. The warning said that after a rollback to that
// model "the key's default applies". The override layer leaves the row out
// for that model, and the key falls back as for any row of another model: a
// tenant's row to the _global row written under it, which applies — 0.4
// here, not the default 0. The warning names that fallback.
func TestSettingsCosineReplacementNamesTheFallbackOfARollback(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, v := range config.EnvVars() {
		t.Setenv(v, "")
	}
	t.Setenv(settings.EnvDisable, "")
	t.Setenv("CONTEXT_DB_PASSWORD", "test")
	t.Setenv(sealbox.EnvKey, "")
	t.Setenv(sealbox.EnvKeyPrev, "")
	api := newTenantAPI(t, pool)
	const tenant = "cfbten"
	put := func(t *testing.T, as string, value string) string {
		t.Helper()
		ar := operatorAR()
		if as == tenant {
			ar = tenantAdmin(tenant)
		}
		rec := api.as(ar).do(t, http.MethodPut, "/api/settings/query.semantic_floor", `{"value":"`+value+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT query.semantic_floor = %s as %s: %d %s", value, as, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	stampServe(t, pool, "cfb-a")
	put(t, "operator", "0.4") // _global, written under cfb-a
	put(t, tenant, "0.45")    // the tenant's row, written under cfb-a
	stampServe(t, pool, "cfb-b")
	body := put(t, tenant, "0.5") // replaces the tenant's cfb-a value
	if !strings.Contains(body, "replaced query.semantic_floor = 0.45") || !strings.Contains(body, "cfb-a") {
		t.Fatalf("the write that replaced cfb-a's 0.45: %s; want a warning naming it", body)
	}
	if strings.Contains(body, "the key's default applies") {
		t.Errorf("the warning promises the default after a rollback: %s", body)
	}
	if !strings.Contains(body, "falls back to the next scope's value written under that model, else to the environment value or the default") {
		t.Errorf("the warning does not name the fallback: %s", body)
	}

	// The rollback to cfb-a: the tenant's row (now cfb-b's) is left out, and
	// the _global row written under cfb-a applies to the tenant.
	stampServe(t, pool, "cfb-a")
	if err := settings.Reload(ctx, pool, api.cfg); err != nil {
		t.Fatal(err)
	}
	if got := api.cfg.SnapshotForTenant(ctx, tenant).Query.SemanticFloor; got != 0.4 {
		t.Errorf("the tenant's semantic_floor after the rollback = %v, want 0.4 (the _global row written under cfb-a), the default is 0", got)
	}
}
