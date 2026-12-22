//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
)

// A key of one tenant homed in a scope of another one (only a server-admin
// mints one) and the settings of which a row there counts for more than the
// requests of keys homed there (finding L1 of the check of PR #812): the
// configuration of a tenant's first scope is the one its background runs with,
// and a project's webhook and a consumer's model key have no home. Every key is minted through /api/manage
// and every request goes through the Auth middleware.
//
//	go test -tags=integration ./internal/handler/ -run TestBeyondHome -count=1 -v

// bhSettings are these settings beside the ones of settings.TenantWide
// (settings_tenant_wide_integration_test.go), with a value the other tenant's
// key asks for and one the tenant sets itself.
var bhSettings = []struct {
	key         string
	theirs, own any
}{
	{"scheduler.read_scopes", "nope", "ssa:main"},
	{"scheduler.home_scope", "ssa:side", "ssa:main"},
	{"tenant.devmode", true, false},
	{"dream.backoff_mode", "off", "linear"},
	{"dream.backoff_factor", 9.5, 2.5},
	{"dream.backoff_grace", 9, 1},
	{"dream.backoff_cap", "300d", "30d"},
	{"dream.backoff_min", "40d", "1d"},
	{"dream.backoff_inert_offset", 9, 1},
	{"webhook.rate_limit", 1, 50},
	{"pool.default_query_sensitivity", "internal", "credentials"},
}

// TestBeyondHomeRowOfAKeyHomedInAnotherTenantsScope: the key neither sets nor
// removes such a row, at the tenant's first scope and at another one, whatever
// its role; the tenant's own admins do.
func TestBeyondHomeRowOfAKeyHomedInAnotherTenantsScope(t *testing.T) {
	a, base := newSSAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	background := func() config.SchedulerConfig {
		return base.cfg.SnapshotForTenant(context.Background(), tn.home).Scheduler
	}
	before := background()
	for home, own := range map[string]string{tn.home: tn.owner, tn.side: tn.admin} {
		keys := map[string]string{"owner": a.crossKey(base, other, home, "owner"), "admin": a.crossKey(base, other, home, "admin")}
		for _, c := range bhSettings {
			refused := func(method, row string) {
				t.Helper()
				for role, key := range keys {
					for _, query := range []string{"", "?scope=" + home} {
						code, body := a.do(key, method, "/api/settings/"+c.key+query, map[string]any{"value": c.theirs})
						if code != http.StatusForbidden || !strings.Contains(body, c.key+": ") || !strings.Contains(body, "belongs to another tenant") || strings.Contains(body, "ssa:") {
							t.Errorf("%s %s%s by a key of another tenant with the role %s: %d %s, want 403 naming the setting and no scope", method, c.key, query, role, code, body)
						}
						if v, _ := scopeRowValue(t, base.pool, c.key, home); v != row {
							t.Fatalf("%s %s%s by a key of another tenant with the role %s: the row at %s is %q, want %q", method, c.key, query, role, home, v, row)
						}
					}
				}
			}
			refused(http.MethodPut, "")
			a.setting(own, http.MethodPut, c.key, "", c.own)
			row, _ := scopeRowValue(t, base.pool, c.key, home)
			refused(http.MethodPut, row)
			refused(http.MethodDelete, row)
			// It reads the row, as every setting at its home scope.
			if got := a.setting(keys["admin"], http.MethodGet, c.key, "", nil).Setting; got.Source != "tenant" || got.TenantRows != nil {
				t.Errorf("a key of another tenant reads %s = %s from %s, rows %s; want the row at its home scope", c.key, got.Value, got.Source, got.TenantRows)
			}
			a.setting(own, http.MethodDelete, c.key, "?"+twConfirmed, nil)
		}
	}
	if now := background(); !slices.Equal(now.ReadScopes, before.ReadScopes) || now.HomeScope != before.HomeScope {
		t.Errorf("the background of the tenant reads %v and writes %s, want %v and %s", now.ReadScopes, now.HomeScope, before.ReadScopes, before.HomeScope)
	}
}

// TestBeyondHomeLeavesTheOtherSettings: of the settings a tenant can set, a key
// of another tenant is refused exactly the ones of settings.BeyondHome at its
// home scope. The others stay its own there (decided with #794).
func TestBeyondHomeLeavesTheOtherSettings(t *testing.T) {
	a, base := newSSAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	key := a.crossKey(base, other, tn.home, "admin")
	// A PUT takes the values as GET shows them, but for these.
	values := map[string]any{"scheduler.read_scopes": "ssa:main", settings.ScopeFloorKey: "{}", "rerank.timeout": 180, "webchat.llm_timeout": 900}
	refused := 0
	for _, info := range config.Keys() {
		if info.Tenancy != "tenant-overridable" {
			continue
		}
		value, ok := values[info.Key]
		if !ok {
			if err := json.Unmarshal(a.setting(key, http.MethodGet, info.Key, "", nil).Setting.Value, &value); err != nil {
				t.Fatal(err)
			}
		}
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			want := http.StatusOK
			if settings.BeyondHome(info.Key) {
				want = http.StatusForbidden
				refused++
			}
			if code, body := a.do(key, method, "/api/settings/"+info.Key, map[string]any{"value": value}); code != want {
				t.Errorf("%s %s = %v by a key of another tenant: %d %s, want %d", method, info.Key, value, code, body, want)
			}
		}
	}
	if want := 2 * (len(bhSettings) + len(settings.TenantWideKeys())); refused != want {
		t.Errorf("%d requests refused, want %d: the settings of this file and the ones of settings.TenantWide", refused, want)
	}
}
