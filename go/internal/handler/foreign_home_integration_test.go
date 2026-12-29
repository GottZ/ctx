//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/modelalias"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// A key of one tenant homed in a scope of another one configures nothing there
// (administersHome). The tests write as such a key and then as an admin of the
// scope's tenant with the same request, so a refusal is about who asks and not
// about what was sent. Every key is minted through /api/manage and every
// request goes through the Auth middleware.
//
//	go test -tags=integration ./internal/handler/ -run TestForeignHome -count=1 -v

// newFHAPI is a newSSAPI whose router carries every route that configures a
// scope, over a complete manage handler.
func newFHAPI(t *testing.T) (*ssAPI, *tenantAPI) {
	t.Helper()
	a, base := newSSAPI(t)
	t.Setenv("CTX_SECRETS_KEY", freshMasterKey(t))
	reg := blocktype.NewRegistry()
	reg.Boot(context.Background(), base.pool)
	r := chi.NewRouter()
	r.Use(Auth(base.pool))
	MountSettings(r, NewSettingsHandler(base.pool, base.cfg))
	MountSecrets(r, NewSecretsHandler(base.pool, base.cfg))
	MountTypes(r, NewTypesHandler(base.pool, reg))
	MountGraphCategoryHues(r, NewGraphCategoryHuesHandler(base.pool))
	manage := NewManageHandler(base.pool, base.cfg, &fakeDreamController{}, backends.NewPool(base.pool, nil), nil, nil, nil, reg)
	aliases := modelalias.NewRegistry(base.pool)
	aliases.SetCeilings(maDefaultCeilings)
	manage.SetModelAliases(aliases, maDefaultCeilings)
	r.Post("/api/manage", manage.HandleManage)
	a.router = r
	return a, base
}

// configurationAt is every configuration row at scope, as text.
func configurationAt(t *testing.T, base *tenantAPI, scope string) string {
	t.Helper()
	var out strings.Builder
	for _, table := range []string{"context_settings", "context_secrets", "context_backends", "context_disable_profiles",
		"context_model_aliases", "context_block_types", "context_graph_category_hues"} {
		var rows string
		if err := base.pool.QueryRow(context.Background(),
			`SELECT COALESCE(string_agg(t::text, E'\n' ORDER BY t::text), '') FROM `+table+` t WHERE scope = $1`, scope).Scan(&rows); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		fmt.Fprintf(&out, "%s:\n%s\n", table, rows)
	}
	return out.String()
}

// refusedForeignHome sends one write as each of keys and wants the 403 of
// administersHome and nothing changed at home.
func (a *ssAPI) refusedForeignHome(base *tenantAPI, keys map[string]string, home, what, method, path string, body any) {
	a.t.Helper()
	before := configurationAt(a.t, base, home)
	for _, role := range slices.Sorted(maps.Keys(keys)) {
		code, answer := a.do(keys[role], method, path, body)
		if code != http.StatusForbidden || !strings.Contains(answer, foreignHomeText) || strings.Contains(answer, home) {
			a.t.Errorf("%s by a key of another tenant with the role %s: %d %s, want the 403 of a home scope of another tenant", what, role, code, answer)
		}
		if now := configurationAt(a.t, base, home); now != before {
			a.t.Fatalf("%s by a key of another tenant with the role %s changed %s:\n%s\nwas\n%s", what, role, home, now, before)
		}
	}
}

// TestForeignHomeConfiguresNothing: secrets, backends with their disable
// profiles and aliases, block types, category colours and the dream's back-off
// stamps at a home scope of another tenant. Each request is refused and then
// taken from an admin of that tenant with the same home.
func TestForeignHomeConfiguresNothing(t *testing.T) {
	a, base := newFHAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	home := tn.side
	keys := map[string]string{"owner": a.crossKey(base, other, home, "owner"), "admin": a.crossKey(base, other, home, "admin")}
	id := func(table string) string {
		var v string
		if err := base.pool.QueryRow(context.Background(), `SELECT id::text FROM `+table+` WHERE scope = $1`, home).Scan(&v); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		return v
	}
	manage := func(action string, id string, data any) (method, path string, body any) {
		return http.MethodPost, "/api/manage", map[string]any{"action": action, "id": id, "data": data}
	}
	backend := map[string]any{"name": "fh", "base_url": "http://fh.example", "protocol": "openai", "trust": "public", "roles": []string{"chat"},
		"model_map": map[string]any{"default": "m"}}
	steps := []struct {
		what string
		req  func() (method, path string, body any)
	}{
		{"PUT secret", func() (string, string, any) {
			return http.MethodPut, "/api/secrets/fh-secret", map[string]any{"value": "v"}
		}},
		{"DELETE secret", func() (string, string, any) { return http.MethodDelete, "/api/secrets/fh-secret", nil }},
		{"PUT type", func() (string, string, any) {
			return http.MethodPut, "/api/types/fh-type", map[string]any{"display_name": "FH"}
		}},
		{"DELETE type", func() (string, string, any) { return http.MethodDelete, "/api/types/fh-type", nil }},
		{"PUT category hue", func() (string, string, any) {
			return http.MethodPut, "/api/graph/category-hues/fh", map[string]any{"hue": 7}
		}},
		{"DELETE category hue", func() (string, string, any) { return http.MethodDelete, "/api/graph/category-hues/fh", nil }},
		{"backend-create", func() (string, string, any) { return manage("backend-create", "", backend) }},
		{"backend-update", func() (string, string, any) {
			return manage("backend-update", id("context_backends"), map[string]any{"base_url": "http://fh2.example"})
		}},
		{"backend-reorder", func() (string, string, any) {
			b := id("context_backends")
			var p int
			if err := base.pool.QueryRow(context.Background(), `SELECT priority FROM context_backends WHERE id = $1`, b).Scan(&p); err != nil {
				t.Fatal(err)
			}
			return manage("backend-reorder", "", map[string]any{"order": []string{b}, "expected": map[string]int{b: p}})
		}},
		{"disable-profile-create", func() (string, string, any) {
			return manage("disable-profile-create", "", map[string]any{"name": "fh-profile"})
		}},
		{"disable-profile-update", func() (string, string, any) {
			return manage("disable-profile-update", "", map[string]any{"name": "fh-profile", "label": "x"})
		}},
		{"disable-profile-toggle", func() (string, string, any) {
			return manage("disable-profile-toggle", "", map[string]any{"name": "fh-profile", "active": true})
		}},
		{"disable-profile-delete", func() (string, string, any) {
			return manage("disable-profile-delete", "", map[string]any{"name": "fh-profile"})
		}},
		{"backend-delete", func() (string, string, any) { return manage("backend-delete", id("context_backends"), nil) }},
		{"model-alias-create", func() (string, string, any) { return manage("model-alias-create", "", chatSpec("fh-alias", nil)) }},
		{"model-alias-update", func() (string, string, any) {
			return manage("model-alias-update", id("context_model_aliases"), map[string]any{"description": "x"})
		}},
		{"model-alias-delete", func() (string, string, any) {
			return manage("model-alias-delete", id("context_model_aliases"), nil)
		}},
		{"dream-backoff-restamp", func() (string, string, any) { return manage("dream-backoff-restamp", "", nil) }},
	}
	driven := map[string]bool{}
	for _, s := range steps {
		driven[s.what] = true
		method, path, body := s.req()
		a.refusedForeignHome(base, keys, home, s.what, method, path, body)
		if code, answer := a.do(tn.admin, method, path, body); code != http.StatusOK || !strings.Contains(answer, `"success":true`) {
			t.Fatalf("%s by an admin of the scope's tenant: %d %s, want 200", s.what, code, answer)
		}
	}
	for name, action := range manageActions {
		if action.configuresHome(action.tier) && !driven[name] {
			t.Errorf("%s writes at the caller's home scope and has no request here", name)
		}
	}
	// What the scope is configured with stays readable, as before.
	for _, path := range []string{"/api/secrets", "/api/types", "/api/graph/category-hues", "/api/settings"} {
		if code, answer := a.do(keys["admin"], http.MethodGet, path, nil); code != http.StatusOK {
			t.Errorf("GET %s by a key of another tenant: %d %s, want 200", path, code, answer)
		}
	}
	for _, action := range []string{"backend-list", "disable-profile-list", "model-alias-list"} {
		a.manage(keys["admin"], action, nil)
	}
}

// TestForeignHomeSetsNoSetting: every setting a tenant can set, at the first
// scope of the other tenant (its background runs with that one) and at another
// one, with and without ?scope= naming the home. A server-admin and the
// tenant's own admin set it there.
func TestForeignHomeSetsNoSetting(t *testing.T) {
	a, base := newFHAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	// A PUT takes the values as GET shows them, but for these.
	values := map[string]any{"scheduler.read_scopes": "ssa:main", settings.ScopeFloorKey: "{}", "rerank.timeout": 180, "webchat.llm_timeout": 900}
	for home, own := range map[string]string{tn.home: tn.owner, tn.side: tn.admin} {
		keys := map[string]string{"owner": a.crossKey(base, other, home, "owner"), "admin": a.crossKey(base, other, home, "admin")}
		n := 0
		for _, info := range config.Keys() {
			if info.Tenancy != config.TenancyOverridable {
				continue
			}
			n++
			value, ok := values[info.Key]
			if !ok {
				if err := json.Unmarshal(a.setting(keys["admin"], http.MethodGet, info.Key, "", nil).Setting.Value, &value); err != nil {
					t.Fatal(err)
				}
			}
			path, body := "/api/settings/"+info.Key, map[string]any{"value": value, "confirm_sensitivity_downgrade": true}
			refused := func(method, query string) {
				t.Helper()
				a.refusedForeignHome(base, keys, home, method+" "+info.Key+query, method, path+query, body)
			}
			refused(http.MethodPut, "")
			refused(http.MethodPut, "?scope="+home)
			if code, answer := a.do(own, http.MethodPut, path, body); code != http.StatusOK {
				t.Fatalf("PUT %s = %v by an admin of the scope's tenant: %d %s, want 200", info.Key, value, code, answer)
			}
			refused(http.MethodDelete, "?"+twConfirmed)
			refused(http.MethodDelete, "?"+twConfirmed+"&scope="+home)
			if code, answer := a.do(own, http.MethodDelete, path+"?"+twConfirmed, nil); code != http.StatusOK {
				t.Fatalf("DELETE %s by an admin of the scope's tenant: %d %s, want 200", info.Key, code, answer)
			}
		}
		if n == 0 {
			t.Fatal("no setting a tenant can set")
		}
		t.Logf("%s: %d settings", home, n)
	}
	// A server-admin with the same home writes at _global, as every one does.
	op := a.manage(ssOperatorKey, "api-key-create", map[string]any{"label": "fh-operator", "home_scope": tn.home})
	if _, err := base.pool.Exec(context.Background(), `UPDATE context_api_keys SET is_admin = true WHERE id = $1::uuid`, op["id"]); err != nil {
		t.Fatal(err)
	}
	a.setting(op["api_key"].(string), http.MethodPut, "rerank.blend_weight", "", 0.6)
	if v, _ := scopeRowValue(t, base.pool, "rerank.blend_weight", store.GlobalScope); v != "0.6" {
		t.Errorf("the row of a server-admin homed at %s is %q at _global, want 0.6", tn.home, v)
	}
	// An owner homed elsewhere still names the scopes of its own tenant.
	away := a.crossKey(base, other, tn.home, "owner")
	a.setting(away, http.MethodPut, settings.WriteBudgetKey, "?scope="+other.home, 40)
	if v, _ := scopeRowValue(t, base.pool, settings.WriteBudgetKey, other.home); v != "40" {
		t.Errorf("the row of the owner's own tenant is %q, want 40", v)
	}
}

// TestHomeInAnotherNamespaceConfiguresNothing: an admin's key homed in a scope
// that does not exist yet, under the slug of another tenant (a server-admin
// mints one by naming it), writes no configuration there either. It would hold
// for that tenant from its own scope-create on: a backend planted there with
// the role dream would be sent its blocks (finding L2 of the check of PR #812).
func TestHomeInAnotherNamespaceConfiguresNothing(t *testing.T) {
	a, base := newFHAPI(t)
	tn := a.tenant("ssa")
	const home = "ssa:later"
	adminAt := func(scope string) string {
		made := a.manage(ssOperatorKey, "api-key-create", map[string]any{"label": "fh-" + scope, "home_scope": scope})
		a.manage(ssOperatorKey, "api-key-update", map[string]any{"id": made["id"], "tenant_role": "admin"})
		return made["api_key"].(string)
	}
	key := adminAt(home)
	manage := func(action string, data map[string]any) map[string]any {
		return map[string]any{"action": action, "data": data}
	}
	writes := []struct {
		what, method, path string
		body               any
	}{
		{"PUT setting", http.MethodPut, "/api/settings/rerank.blend_weight", map[string]any{"value": 0.6}},
		{"PUT floor", http.MethodPut, "/api/settings/" + settings.ScopeFloorKey, map[string]any{"value": "{}"}},
		{"DELETE setting", http.MethodDelete, "/api/settings/rerank.blend_weight", nil},
		{"PUT secret", http.MethodPut, "/api/secrets/fh-secret", map[string]any{"value": "v"}},
		{"PUT type", http.MethodPut, "/api/types/fh-type", map[string]any{"display_name": "FH"}},
		{"PUT category hue", http.MethodPut, "/api/graph/category-hues/fh", map[string]any{"hue": 7}},
		{"backend-create", http.MethodPost, "/api/manage", manage("backend-create", map[string]any{"name": "fh", "base_url": "https://fh.example", "protocol": "openai",
			"trust": "full-trust", "confirm_trust_elevation": true, "roles": []string{"dream"}, "model_map": map[string]any{"default": "m"}})},
		{"model-alias-create", http.MethodPost, "/api/manage", manage("model-alias-create", chatSpec("fh-alias", nil))},
	}
	refused := func(when, text string) {
		t.Helper()
		before := configurationAt(t, base, home)
		for _, w := range writes {
			if code, answer := a.do(key, w.method, w.path, w.body); code != http.StatusForbidden || !strings.Contains(answer, text) {
				t.Errorf("%s, %s: %d %s, want the 403 %q", when, w.what, code, answer, text)
			}
		}
		if now := configurationAt(t, base, home); now != before {
			t.Errorf("%s: the scope is configured with\n%s\nwas\n%s", when, now, before)
		}
	}
	refused("before the scope exists", reservedHomeText)
	if code, answer := a.do(key, http.MethodGet, "/api/settings", nil); code != http.StatusOK {
		t.Errorf("GET settings: %d %s, want 200", code, answer)
	}
	a.manage(tn.owner, "scope-create", map[string]any{"name": "later"})
	refused("once the tenant created it", foreignHomeText)
	// Its own admin there, and an admin homed in a scope nobody owns that no
	// scope-create gives another tenant: under its own slug, or without one.
	for who, key := range map[string]string{"the tenant's admin": a.crossKey(base, tn, home, "admin"),
		"an admin at a scope of its own namespace": adminAt("default:later"), "an admin at a bare scope": adminAt("later")} {
		for _, w := range writes {
			if code, answer := a.do(key, w.method, w.path, w.body); code != http.StatusOK {
				t.Errorf("%s by %s: %d %s, want 200", w.what, who, code, answer)
			}
		}
	}
}

// TestForeignHomeUnknownIsNoYes: while the owner of the home scope cannot be
// read, nothing is written.
func TestForeignHomeUnknownIsNoYes(t *testing.T) {
	a, base := newSSAPI(t)
	tn := a.tenant("ssa")
	gone, err := pgxpool.NewWithConfig(context.Background(), base.pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	gone.Close()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/secrets/x", nil)
	ar := &auth.AuthResult{IsValid: true, TenantID: tn.id, TenantRole: auth.RoleOwner, HomeScope: tn.home}
	configuresHome(gone)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the write went on")
	})).ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), authResultKey, ar)))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("%d %s, want 500", rec.Code, rec.Body.String())
	}
}

// What such a key could do to the other tenant, as the checks of PR #812 found
// it. The write-back of a filtered view is TestSettingsGuestWritesNoFilteredViewBack.

// TestForeignHomeLeavesTheBackgroundAlone: the configuration of a tenant's
// first scope is the one its background runs with (finding L1 of the first
// check).
func TestForeignHomeLeavesTheBackgroundAlone(t *testing.T) {
	a, base := newFHAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	guest := a.crossKey(base, other, tn.home, "admin")
	background := func() config.SchedulerConfig {
		return base.cfg.SnapshotForTenant(context.Background(), tn.home).Scheduler
	}
	before := background()
	a.do(guest, http.MethodPut, "/api/settings/scheduler.read_scopes", map[string]any{"value": "nope"})
	a.do(guest, http.MethodPut, "/api/settings/scheduler.home_scope", map[string]any{"value": tn.side})
	if now := background(); !slices.Equal(now.ReadScopes, before.ReadScopes) || now.HomeScope != before.HomeScope {
		t.Errorf("the background of the tenant reads %v and writes %s, want %v and %s", now.ReadScopes, now.HomeScope, before.ReadScopes, before.HomeScope)
	}
}

// TestForeignHomeMakesNoBackendOrSecret: the background of a tenant chooses
// among the backends of its first scope, so one a stranger puts there would be
// sent the tenant's blocks (found while deriving the list of the first check).
func TestForeignHomeMakesNoBackendOrSecret(t *testing.T) {
	a, base := newFHAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	guest := a.crossKey(base, other, tn.home, "admin")
	secret := map[string]any{"value": "v"}
	backend := map[string]any{"action": "backend-create", "data": map[string]any{"name": "fh", "base_url": "https://fh.example", "protocol": "openai",
		"trust": "full-trust", "confirm_trust_elevation": true, "roles": []string{"dream"}, "model_map": map[string]any{"default": "m"}}}
	a.do(guest, http.MethodPut, "/api/secrets/fh-secret", secret)
	a.do(guest, http.MethodPost, "/api/manage", backend)
	there := func() (names []string) {
		pool := backends.NewPool(base.pool, nil)
		if err := pool.Reload(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, b := range pool.Snapshot() {
			if b.Scope == tn.home {
				names = append(names, "backend "+b.Name)
			}
		}
		metas, err := store.ListSecretMeta(context.Background(), base.pool, tn.home)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range metas {
			names = append(names, "secret "+m.Name)
		}
		return names
	}
	if got := there(); got != nil {
		t.Errorf("a key of another tenant put %v at %s, want nothing", got, tn.home)
	}
	// The same requests of the tenant's owner do.
	a.do(tn.owner, http.MethodPut, "/api/secrets/fh-secret", secret)
	a.manage(tn.owner, "backend-create", backend["data"].(map[string]any))
	if got := there(); !slices.Equal(got, []string{"backend fh", "secret fh-secret"}) {
		t.Errorf("the owner put %v at %s, want the backend and the secret", got, tn.home)
	}
}

// TestForeignHomeDropsNoRow: setting two query settings and removing one of
// them leaves a configuration that does not validate, and with it every row of
// the scope out of effect (finding L1 of the last check).
func TestForeignHomeDropsNoRow(t *testing.T) {
	a, base := newFHAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	guest := a.crossKey(base, other, tn.home, "admin")
	a.setting(tn.owner, http.MethodPut, "webhook.rate_limit", "", 7)
	a.do(guest, http.MethodPut, "/api/settings/query.score_threshold", map[string]any{"value": 0.0001})
	a.do(guest, http.MethodPut, "/api/settings/query.confident_threshold", map[string]any{"value": 0.0005})
	a.do(guest, http.MethodDelete, "/api/settings/query.score_threshold", nil)
	if got := base.cfg.SnapshotForTenant(context.Background(), tn.home).Project.Webhook.RateLimit; got != 7 {
		t.Errorf("the tenant's own webhook.rate_limit is %d after a stranger's writes, want its 7", got)
	}
}

// TestForeignHomeLeavesTheDefaultLevel: the level of a block stored without
// one by the tenant's own keys (finding L2 of the last check).
func TestForeignHomeLeavesTheDefaultLevel(t *testing.T) {
	a, base := newFHAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	guest := a.crossKey(base, other, tn.home, "admin")
	const key = "pool.default_block_sensitivity"
	if code, answer := a.do(ssOperatorKey, http.MethodPut, "/api/settings/"+key, map[string]any{"value": "internal", "confirm_sensitivity_downgrade": true}); code != http.StatusOK {
		t.Fatalf("%d %s", code, answer)
	}
	a.setting(tn.owner, http.MethodPut, key, "", "credentials")
	a.do(guest, http.MethodDelete, "/api/settings/"+key+"?"+twConfirmed, nil)
	if got := base.cfg.SnapshotForTenant(context.Background(), tn.home).Pool.DefaultBlockSensitivity; got != backends.SensCredentials {
		t.Errorf("a new block of the tenant's own keys is %s after a stranger's DELETE, want credentials", got)
	}
}

// writesPastTheHome are the writing actions of /api/manage that do not ask
// administersHome, with the reason. A new one that is not named here has to be
// refused for a key homed in a scope of another tenant.
var writesPastTheHome = map[string]string{
	// Blocks and what hangs on one: the key's scope lists decide.
	"delete": "a block", "update": "a block", "guard-resolve": "blocks", "dream-link-resolve": "a link of a block",
	"issue-create": "a block", "issue-update": "a block", "issue-comment-create": "a block",
	"issue-link-create": "a link of a block", "issue-link-delete": "a link of a block",
	// The payload names the target, and the handler holds it to the key's own
	// tenant.
	"api-key-create": "the scopes named are the own tenant's", "api-key-update": "a key of the own tenant", "api-key-delete": "a key of the own tenant",
	"keyset-provision": "scopes and keys of the own tenant", "scope-create": "a scope under the own tenant's slug",
	"purge": "a scope the own tenant owns", "call-archive-clear": "the own tenant or a scope it owns",
	"embed-backfill-release": "blocks in the scopes of the own tenant",
	"forge-conflict-resolve": "a project of the own tenant", "forge-stamp-reset": "a project of the own tenant",
	"forge-sync-start": "a project of the own tenant", "forge-token-set": "a project of the own tenant",
	"gateway-limits-set": "a consumer or the tenant itself", "gateway-limits-delete": "a consumer or the tenant itself", "gateway-limits-get": "reads",
	"model-consumer-create": "a consumer of the own tenant", "model-consumer-update": "a consumer of the own tenant", "model-consumer-delete": "a consumer of the own tenant",
	"model-key-revoke": "a consumer of the own tenant", "model-key-rotate": "a consumer of the own tenant",
}

// TestForeignHomeManageCensus sends every action of the table as a key homed
// in a scope of another tenant. One that is not marked reads is refused for
// its home, is a server-admin's, or is named above. The census of the routes
// is TestForeignHomeCensus in cmd/ctxd.
func TestForeignHomeManageCensus(t *testing.T) {
	a, base := newFHAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	guest := a.crossKey(base, other, tn.home, "owner")
	refused, server := 0, 0
	for _, name := range slices.Sorted(maps.Keys(manageActions)) {
		action := manageActions[name]
		reason, named := writesPastTheHome[name]
		// A shape-dependent action writes when it carries data.
		req := manageRequest{Action: name, Data: json.RawMessage(`{"mode":"probe"}`)}
		if action.reads || manageActionTier(action, req) == tierServerAdmin {
			if named {
				t.Errorf("%s only reads or is a server-admin's, and is named as a write past the home: %s", name, reason)
			}
			if !action.reads {
				server++
			}
			continue
		}
		code, answer := a.do(guest, http.MethodPost, "/api/manage", map[string]any{"action": name, "data": map[string]any{}})
		switch asked := code == http.StatusForbidden && strings.Contains(answer, foreignHomeText); {
		case asked && named:
			t.Errorf("%s is refused for its home, and named as a write past it: %s", name, reason)
		case asked:
			refused++
		case !named:
			t.Errorf("%s answers a key homed in a scope of another tenant with %d %s: if it writes at the caller's home scope it has to be refused there (manageAction.configuresHome); if not, name it here with the reason", name, code, answer)
		}
	}
	for name := range writesPastTheHome {
		if _, ok := manageActions[name]; !ok {
			t.Errorf("%s is named here and no action", name)
		}
	}
	t.Logf("%d actions refused for their home, %d past it, %d for a server-admin alone", refused, len(writesPastTheHome), server)
}
