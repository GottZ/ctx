//go:build integration

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// Finding M1 of the check of PR #794: an admin homed at another scope of the
// tenant sets the write budget of the whole tenant, its owner included. The
// owner sees which row holds, in GET and in the warning of a PUT, and lifts it
// through the settings API. An admin does not reach another scope's row, and
// no answer names a scope of a tenant to a caller that does not administer
// it. Every key is minted through /api/manage and every request goes through
// the Auth middleware.
//
//	go test -tags=integration ./internal/handler/ -run TestTenantWriteBudgetRow -count=1 -v

// ssAPI is the settings, manage and whoami routes behind Auth over one store.
type ssAPI struct {
	t      *testing.T
	router chi.Router
}

// ssOperatorKey is the plaintext of the server-admin key of an ssAPI.
const ssOperatorKey = "0a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20212223242526270794"

// do sends one request with a key's plaintext.
func (a *ssAPI) do(key, method, path string, body any, headers ...string) (int, string) {
	a.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+key)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	a.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// manage runs a manage action that has to succeed and decodes its answer.
func (a *ssAPI) manage(key, action string, data map[string]any) map[string]any {
	a.t.Helper()
	code, body := a.do(key, http.MethodPost, "/api/manage", map[string]any{"action": action, "data": data})
	var resp map[string]any
	if err := json.Unmarshal([]byte(body), &resp); err != nil || code != http.StatusOK || resp["success"] != true {
		a.t.Fatalf("manage %s: %d %s", action, code, body)
	}
	return resp
}

// budget is the write budget whoami reports to a key.
func (a *ssAPI) budget(key string) int {
	a.t.Helper()
	_, body := a.do(key, http.MethodGet, "/api/whoami", nil)
	var resp struct {
		RateLimitWrite int `json:"rate_limit_write"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		a.t.Fatalf("whoami %s: %v", body, err)
	}
	return resp.RateLimitWrite
}

// ssAnswer is what the tests read of a settings answer: GET's setting, or the
// top level of a PUT or a DELETE.
type ssAnswer struct {
	Setting struct {
		Value      any             `json:"value"`
		TenantRows json.RawMessage `json:"tenant_rows"`
	} `json:"setting"`
	Audit []struct {
		Action     string  `json:"action"`
		ActorLabel *string `json:"actor_label"`
	} `json:"audit"`
	Value    any      `json:"value"`
	Warnings []string `json:"warnings"`
}

const ssBudgetPath = "/api/settings/" + settings.WriteBudgetKey

// budgetOK sends a request on the write budget that has to succeed.
func (a *ssAPI) budgetOK(key, method, query string, value any) ssAnswer {
	a.t.Helper()
	code, body := a.do(key, method, ssBudgetPath+query, map[string]any{"value": value})
	var resp ssAnswer
	if err := json.Unmarshal([]byte(body), &resp); err != nil || code != http.StatusOK {
		a.t.Fatalf("%s %s%s: %d %s", method, ssBudgetPath, query, code, body)
	}
	return resp
}

func newSSAPI(t *testing.T) (*ssAPI, *tenantAPI) {
	t.Helper()
	resetRegistryEnv(t)
	t.Setenv(settings.EnvDisable, "")
	pool := testdb.SetupTestDB(t)
	base := newTenantAPI(t, pool)
	if created, _, err := store.BootstrapAdminKey(context.Background(), pool, ssOperatorKey, "ss-operator"); err != nil || !created {
		t.Fatalf("bootstrap admin key: created=%v err=%v", created, err)
	}
	router := chi.NewRouter()
	router.Use(Auth(pool))
	MountSettings(router, NewSettingsHandler(pool, base.cfg))
	router.Post("/api/manage", t43Handler(pool).HandleManage)
	router.Get("/api/whoami", NewWhoamiHandler(pool, nil).WithConfig(base.cfg).HandleWhoami)
	return &ssAPI{t: t, router: router}, base
}

// ssTenant is a tenant made by tenant-create: its owner's key and first scope,
// an admin homed at <slug>:side and a member homed at <slug>:memb.
type ssTenant struct {
	id, home, side       string
	owner, admin, member string
}

func (a *ssAPI) tenant(slug string) ssTenant {
	a.t.Helper()
	made := a.manage(ssOperatorKey, "tenant-create", map[string]any{"slug": slug, "display_name": slug})
	tn := ssTenant{id: made["tenant"].(map[string]any)["id"].(string), home: made["scope"].(string),
		side: slug + ":side", owner: made["owner_key"].(string)}
	key := func(name string) (plain, id string) {
		a.manage(tn.owner, "scope-create", map[string]any{"name": name})
		k := a.manage(tn.owner, "api-key-create", map[string]any{"label": slug + "-" + name, "home_scope": slug + ":" + name})
		return k["api_key"].(string), k["id"].(string)
	}
	var id string
	tn.admin, id = key("side")
	a.manage(tn.owner, "api-key-update", map[string]any{"id": id, "tenant_role": "admin"})
	tn.member, _ = key("memb")
	return tn
}

func TestTenantWriteBudgetRowIsNamedAndLifted(t *testing.T) {
	a, _ := newSSAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	budgets := func(when string, want, foreign int) {
		t.Helper()
		if o, s, m, f := a.budget(tn.owner), a.budget(tn.admin), a.budget(tn.member), a.budget(other.owner); o != want || s != want || m != want || f != foreign {
			t.Errorf("%s: owner %d, admin %d, member %d, other tenant %d; want %d, %d, %d and %d", when, o, s, m, f, want, want, want, foreign)
		}
	}
	rowsOf := func(key, query, want string) {
		t.Helper()
		got := a.budgetOK(key, http.MethodGet, query, nil)
		if string(got.Setting.TenantRows) != want {
			t.Errorf("GET%s: tenant_rows %s, want %s", query, got.Setting.TenantRows, want)
		}
	}

	a.budgetOK(tn.admin, http.MethodPut, "", 1)
	budgets("the admin of a side scope set 1", 1, 100)

	// Named: GET, the list and the warning of the owner's own PUT.
	rowsOf(tn.owner, "", `[{"scope":"ssa:side","value":1,"in_effect":true}]`)
	put := a.budgetOK(tn.owner, http.MethodPut, "", 100)
	if len(put.Warnings) != 1 || fmt.Sprint(put.Value) != "1" ||
		!strings.Contains(put.Warnings[0], "100 is stored, 1 is in effect at "+tn.home+":") || !strings.Contains(put.Warnings[0], "stricter: ssa:side = 1 ") {
		t.Errorf("the owner's PUT of 100 answers %v %q, want the 1 in effect and the row at ssa:side", put.Value, put.Warnings)
	}
	both := fmt.Sprintf(`[{"scope":"%s","value":100,"in_effect":false},{"scope":"ssa:side","value":1,"in_effect":true}]`, tn.home)
	if tn.home > "ssa:side" {
		t.Fatalf("fixture: %s sorts behind ssa:side", tn.home)
	}
	rowsOf(tn.owner, "", both)
	rowsOf(tn.admin, "", both)
	if _, list := a.do(tn.owner, http.MethodGet, "/api/settings", nil); strings.Count(list, `"tenant_rows":`+both) != 1 {
		t.Errorf("the list does not carry the two rows once")
	}
	budgets("the owner set 100 beside it", 1, 100)

	// Lifted: the owner reads, overwrites and removes the row at the side
	// scope with the key it has.
	at := "?scope=" + tn.side
	view := a.budgetOK(tn.owner, http.MethodGet, at, nil)
	if len(view.Audit) != 1 || view.Audit[0].Action != "set" || view.Audit[0].ActorLabel == nil || *view.Audit[0].ActorLabel != "ssa-side" {
		t.Errorf("the history at %s: %+v, want the admin's set", tn.side, view.Audit)
	}
	if up := a.budgetOK(tn.owner, http.MethodPut, at, 50); fmt.Sprint(up.Value) != "50" || len(up.Warnings) != 0 {
		t.Errorf("the owner's PUT of 50 at %s answers %v %q", tn.side, up.Value, up.Warnings)
	}
	budgets("the owner set 50 at the side scope", 50, 100)
	if del := a.budgetOK(tn.owner, http.MethodDelete, at, nil); fmt.Sprint(del.Value) != "100" {
		t.Errorf("the DELETE at %s answers %v, want the 100 of the owner's own row", tn.side, del.Value)
	}
	budgets("the owner removed the row at the side scope", 100, 100)
	if code, body := a.do(tn.owner, http.MethodDelete, ssBudgetPath+at, nil); code != http.StatusNotFound {
		t.Errorf("a second DELETE: %d %s, want 404", code, body)
	}
	rowsOf(tn.owner, "", fmt.Sprintf(`[{"scope":"%s","value":100,"in_effect":true}]`, tn.home))

	// A server-admin does the same from outside the tenant.
	a.budgetOK(tn.admin, http.MethodPut, "", 3)
	rowsOf(ssOperatorKey, "?scope="+tn.home, strings.ReplaceAll(both, `"value":1,`, `"value":3,`))
	rowsOf(ssOperatorKey, "", "")
	a.budgetOK(ssOperatorKey, http.MethodDelete, at, nil)
	budgets("the server-admin removed the row", 100, 100)
	// A default the server-admin's own tenant holds stricter is said to it.
	a.budgetOK(ssOperatorKey, http.MethodPut, "?scope=private", 40)
	if w := a.budgetOK(ssOperatorKey, http.MethodPut, "", 90).Warnings; len(w) != 1 || !strings.Contains(w[0], "90 is stored, 40 is in effect at private:") || !strings.Contains(w[0], "stricter: private = 40 ") {
		t.Errorf("a _global value beside a stricter row at the server-admin's home scope warns %q", w)
	}
	if w := a.budgetOK(ssOperatorKey, http.MethodPut, "", 30).Warnings; len(w) != 0 {
		t.Errorf("a _global value stricter than the row at the server-admin's home scope warns %q", w)
	}
	// The tenant reads that a server-admin did it, not which key.
	for key, want := range map[string]string{tn.owner: auditRedactedActorLabel, tn.admin: auditRedactedActorLabel, ssOperatorKey: "ss-operator"} {
		last := a.budgetOK(key, http.MethodGet, at, nil).Audit[0]
		if last.Action != "unset" || last.ActorLabel == nil || *last.ActorLabel != want {
			t.Errorf("the last entry at %s: %s by %v, want unset by %s", tn.side, last.Action, deref(last.ActorLabel), want)
		}
	}
}

func TestTenantWriteBudgetRowRefusals(t *testing.T) {
	a, base := newSSAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	ctx := context.Background()
	a.budgetOK(tn.owner, http.MethodPut, "", 100)
	a.budgetOK(tn.admin, http.MethodPut, "", 1)
	unchanged := func() {
		t.Helper()
		if v, _ := scopeRowValue(t, base.pool, settings.WriteBudgetKey, tn.home); v != "100" {
			t.Errorf("the owner's row is %q, want 100", v)
		}
		if v, _ := scopeRowValue(t, base.pool, settings.WriteBudgetKey, tn.side); v != "1" {
			t.Errorf("the admin's row is %q, want 1", v)
		}
	}

	// One answer for another tenant's scope, the caller's tenant's and none's:
	// it says nothing about the scope.
	for _, c := range []struct {
		who, key string
		scopes   []string
	}{
		{"the admin", tn.admin, []string{tn.home, "ssa:memb", other.home, "ss-none", "_global"}},
		{"another tenant's owner", other.owner, []string{tn.home, tn.side, "ss-none", "_global"}},
		{"the owner outside its tenant", tn.owner, []string{other.home, other.side, "ss-none", "private", "_global"}},
		{"the server-admin at no tenant's scope", ssOperatorKey, []string{"ss-none"}},
	} {
		for _, scope := range c.scopes {
			for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
				code, body := a.do(c.key, method, ssBudgetPath+"?scope="+scope, map[string]any{"value": 7})
				if code != http.StatusForbidden || !strings.Contains(body, scopeRefusedText) || strings.Contains(body, scope) {
					t.Errorf("%s, %s at %s: %d %s, want the one 403", c.who, method, scope, code, body)
				}
			}
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		for _, query := range []string{"", "?scope=" + tn.side} {
			if code, body := a.do(tn.member, method, ssBudgetPath+query, map[string]any{"value": 7}); code != http.StatusForbidden || strings.Contains(body, "ssa:") {
				t.Errorf("a member, %s%s: %d %s, want 403 without a scope", method, query, code, body)
			}
		}
		if code, body := a.do(tn.owner, method, ssBudgetPath+"?scope="+tn.side, map[string]any{"value": 7}, HeaderReadScopes, tn.home); code != http.StatusForbidden {
			t.Errorf("the owner narrowed, %s: %d %s, want 403", method, code, body)
		}
		// A scope that did not arrive as one name does not fall back to the
		// caller's own row.
		for _, query := range []string{"?scope=", "?scope=" + tn.side + "&scope=" + tn.home, "?scope=%ff", "?scope=" + tn.side + ";x", "?scope=%zz"} {
			for who, key := range map[string]string{"the owner": tn.owner, "the server-admin": ssOperatorKey} {
				if code, body := a.do(key, method, ssBudgetPath+query, map[string]any{"value": 7}); code != http.StatusBadRequest {
					t.Errorf("%s, %s%s: %d %s, want 400", who, method, query, code, body)
				}
			}
		}
		if code, body := a.do(tn.owner, method, "/api/settings/rerank.blend_weight?scope="+tn.side, map[string]any{"value": 0.6}); code != http.StatusUnprocessableEntity {
			t.Errorf("a key whose rows hold per scope, %s: %d %s, want 422", method, code, body)
		}
	}
	unchanged()
	if g := a.budgetOK(other.owner, http.MethodGet, "", nil); g.Setting.TenantRows != nil || fmt.Sprint(g.Setting.Value) != "100" {
		t.Errorf("another tenant's owner sees %v and rows %s", g.Setting.Value, g.Setting.TenantRows)
	}
	// The admin naming its own scope is the write it makes without the name.
	a.budgetOK(tn.admin, http.MethodPut, "?scope="+tn.side, 1)

	// A key of the other tenant homed in a scope of this one (only a
	// server-admin mints it) has its own tenant's budget
	// (TestWriteBudgetOfAKeyHomedInAnotherTenantsScope), and gets no name of a
	// scope of this one it does not read.
	cross := a.manage(ssOperatorKey, "api-key-create", map[string]any{"label": "ss-cross", "home_scope": "ssa:memb"})
	if _, err := base.pool.Exec(ctx, `UPDATE context_api_keys SET tenant_id = $2::uuid, tenant_role = 'owner' WHERE id = $1::uuid`, cross["id"], other.id); err != nil {
		t.Fatal(err)
	}
	crossKey := cross["api_key"].(string)
	if got := a.budgetOK(crossKey, http.MethodGet, "", nil); got.Setting.TenantRows != nil || fmt.Sprint(got.Setting.Value) != "100" {
		t.Errorf("a key of another tenant homed here reads %v and the rows %s, want its own tenant's 100 and none", got.Setting.Value, got.Setting.TenantRows)
	}
	if code, body := a.do(crossKey, http.MethodPut, ssBudgetPath, map[string]any{"value": 300}); code != http.StatusForbidden || strings.Contains(body, "ssa:") || strings.Contains(body, tn.home) {
		t.Errorf("a key of another tenant homed here writes this one's limit: %d %s, want 403 without a scope", code, body)
	}
	if code, body := a.do(crossKey, http.MethodDelete, ssBudgetPath+"?scope="+tn.side, nil); code != http.StatusForbidden {
		t.Errorf("a key of another tenant homed here removes the row at %s: %d %s", tn.side, code, body)
	}
	unchanged()
}

// A query parameter the single-key routes do not know is refused before
// anything is read or written: ?Scope= or ?scope[]= named a scope the request
// then ignored, and the write went to the caller's own row, for a
// server-admin the one at _global (finding L1 of the check of the delta).
func TestSettingsUnknownQueryParameterIsRefused(t *testing.T) {
	a, base := newSSAPI(t)
	tn := a.tenant("ssa")
	const other = "rerank.blend_weight"
	rows := map[[2]string]string{
		{settings.WriteBudgetKey, store.GlobalScope}: "90",
		{settings.WriteBudgetKey, tn.home}:           "80",
		{settings.WriteBudgetKey, tn.side}:           "70",
		{other, store.GlobalScope}:                   "0.4",
	}
	a.budgetOK(ssOperatorKey, http.MethodPut, "", 90)
	a.budgetOK(tn.owner, http.MethodPut, "", 80)
	a.budgetOK(tn.admin, http.MethodPut, "", 70)
	if code, body := a.do(ssOperatorKey, http.MethodPut, "/api/settings/"+other, map[string]any{"value": 0.4}); code != http.StatusOK {
		t.Fatalf("PUT %s: %d %s", other, code, body)
	}
	for _, key := range []string{settings.WriteBudgetKey, other} {
		for query, name := range map[string]string{
			"?Scope=" + tn.side:                         `"Scope"`,
			"?SCOPE=" + tn.side:                         `"SCOPE"`,
			"?scope[]=" + tn.side:                       `"scope[]"`,
			"?scope%5B%5D=" + tn.side:                   `"scope[]"`,
			"?scopes=" + tn.side:                        `"scopes"`,
			"?%20scope=" + tn.side:                      `" scope"`,
			"?=" + tn.side:                              `""`,
			"?force":                                    `"force"`,
			"?scope=" + tn.side + "&Scope=" + tn.home:   `"Scope"`,
			"?scope=" + store.GlobalScope + "&dry_run=": `"dry_run"`,
		} {
			for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
				for who, caller := range map[string]string{"the owner": tn.owner, "an admin": tn.admin, "the server-admin": ssOperatorKey} {
					code, body := a.do(caller, method, "/api/settings/"+key+query, map[string]any{"value": 0})
					var resp struct {
						Error string `json:"error"`
					}
					if err := json.Unmarshal([]byte(body), &resp); err != nil || code != http.StatusBadRequest ||
						!strings.Contains(resp.Error, "unknown query parameter "+name) {
						t.Errorf("%s, %s %s%s: %d %s, want 400 naming %s", who, method, key, query, code, body, name)
					}
				}
			}
		}
	}
	for at, want := range rows {
		if v, _ := scopeRowValue(t, base.pool, at[0], at[1]); v != want {
			t.Errorf("the row of %s at %s is %q, want %s", at[0], at[1], v, want)
		}
	}
	// What the routes take goes on: no parameter, an empty query, scope.
	for _, query := range []string{"", "?", "?&", "?scope=" + tn.side} {
		a.budgetOK(ssOperatorKey, http.MethodGet, query, nil)
	}
}

// The history of a row shows an actor's label to the tenant only where the
// acting key is proven never to have been a server-admin's (review of PR
// #794): the label of a server-admin's key stays masked once the key is
// hard-deleted, lost its admin bit, or left no history of its own. A tenant's
// own deleted key keeps its name, and an edit in SQL has no actor to mask.
func TestTenantWriteBudgetRowHistoryMasksAGoneServerAdmin(t *testing.T) {
	a, base := newSSAPI(t)
	ctx := context.Background()
	tn := a.tenant("ssa")
	at := "?scope=" + tn.side
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := base.pool.Exec(ctx, stmt, args...); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	// actors are the labels the owner and a server-admin read beside the write
	// of value.
	actors := func(value int) (owner, operator string) {
		t.Helper()
		read := func(key string) string {
			_, body := a.do(key, http.MethodGet, ssBudgetPath+at, nil)
			var resp struct {
				Audit []struct {
					Old   json.RawMessage `json:"old_value"`
					New   json.RawMessage `json:"new_value"`
					Label *string         `json:"actor_label"`
				} `json:"audit"`
			}
			if err := json.Unmarshal([]byte(body), &resp); err != nil {
				t.Fatalf("GET: %v %s", err, body)
			}
			for _, e := range resp.Audit {
				// A deleted key leaves updated_by: an entry with the value
				// unchanged and no actor.
				if string(e.New) == fmt.Sprint(value) && string(e.Old) != string(e.New) {
					if e.Label == nil {
						return "nobody"
					}
					return *e.Label
				}
			}
			t.Fatalf("no entry of the write of %d: %s", value, body)
			return ""
		}
		return read(tn.owner), read(ssOperatorKey)
	}

	const gone, demoted = `DELETE FROM context_api_keys WHERE id = $1::uuid`, `UPDATE context_api_keys SET is_admin = false WHERE id = $1::uuid`
	value := 10
	for _, c := range []struct {
		label string
		then  []string
	}{
		{"ss-admin-live", nil},
		{"ss-admin-deleted", []string{gone}},
		{"ss-admin-demoted", []string{demoted}},
		{"ss-admin-demoted-deleted", []string{demoted, gone}},
		{"ss-admin-no-history", []string{gone, `DELETE FROM context_settings_audit WHERE entity_type = 'api_key' AND entity_key = $1::uuid::text`}},
		{"ss-admin-cut-history", []string{gone, `DELETE FROM context_settings_audit WHERE entity_type = 'api_key' AND entity_key = $1::uuid::text AND new_value->>'is_admin' = 'true'`}},
		{"ss-admin-cut-delete", []string{gone, `DELETE FROM context_settings_audit WHERE entity_type = 'api_key' AND entity_key = $1::uuid::text AND old_value->>'is_admin' = 'true'`}},
	} {
		value++
		k := a.manage(ssOperatorKey, "api-key-create", map[string]any{"label": c.label, "home_scope": "private"})
		exec(`UPDATE context_api_keys SET is_admin = true WHERE id = $1::uuid`, k["id"])
		a.budgetOK(k["api_key"].(string), http.MethodPut, at, value)
		for _, stmt := range c.then {
			exec(stmt, k["id"])
		}
		if owner, operator := actors(value); owner != auditRedactedActorLabel || operator != c.label {
			t.Errorf("%s: the owner reads %q, a server-admin %q; want %q and the label", c.label, owner, operator, auditRedactedActorLabel)
		}
	}
	a.budgetOK(tn.admin, http.MethodPut, "", 21)
	exec(gone, a.keyIDOf(tn.admin))
	if owner, operator := actors(21); owner != "ssa-side" || operator != "ssa-side" {
		t.Errorf("the tenant's own deleted key reads %q to its owner and %q to a server-admin, want its label", owner, operator)
	}
	exec(`UPDATE context_settings SET value = '22' WHERE key = $1 AND scope = $2`, settings.WriteBudgetKey, tn.side)
	if owner, operator := actors(22); owner != "nobody" || operator != "nobody" {
		t.Errorf("an edit in SQL names %q to the owner and %q to a server-admin", owner, operator)
	}
}

// A server-admin's write at a tenant's scope waits for a delete of the tenant
// that has begun (its gate, held exclusively), then writes nothing: a row
// written beside the delete would stay for the next owner of the scope name
// (issue #555). The same when the scope left the tenant while it waited.
func TestTenantWriteBudgetRowOfATenantThatGoes(t *testing.T) {
	a, base := newSSAPI(t)
	ctx := context.Background()
	other := a.tenant("ssb")
	for i, step := range []struct{ change, says string }{
		{`UPDATE context_tenants SET status = 'offboarding' WHERE id = $1::uuid`, tenantOffboardingMsg},
		{`UPDATE context_tenant_scopes SET tenant_id = '` + other.id + `' WHERE tenant_id = $1::uuid AND scope LIKE '%:side'`, scopeLeftTenantMsg},
	} {
		change := step.change
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			tn := a.tenant(fmt.Sprintf("ssg%d%s", i, strings.ToLower(method[:1])))
			a.budgetOK(tn.admin, http.MethodPut, "", 5)
			tx, err := base.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:run-tenant'), hashtext($1::uuid::text))`, tn.id); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, change, tn.id); err != nil {
				t.Fatal(err)
			}
			type answer struct {
				code int
				body string
			}
			done := make(chan answer, 1)
			go func() {
				code, body := a.do(ssOperatorKey, method, ssBudgetPath+"?scope="+tn.side, map[string]any{"value": 7})
				done <- answer{code, body}
			}()
			// Until the write waits for the gate, or answered without it.
			var got *answer
			for deadline := time.Now().Add(20 * time.Second); got == nil; time.Sleep(5 * time.Millisecond) {
				var waiting int
				if err := base.pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
					AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting > 0 {
					break
				}
				select {
				case g := <-done:
					got = &g
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s neither waits nor answers", method)
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if got == nil {
				g := <-done
				got = &g
			}
			if got.code != http.StatusConflict || !strings.Contains(got.body, step.says) {
				t.Errorf("%s after %q: %d %s, want 409 %q", method, change, got.code, got.body, step.says)
			}
			if v, _ := scopeRowValue(t, base.pool, settings.WriteBudgetKey, tn.side); v != "5" {
				t.Errorf("%s after %q: the row is %q, want the 5 it held", method, change, v)
			}
		}
	}
}
