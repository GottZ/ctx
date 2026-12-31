//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// The settings of which a row at any scope of a tenant holds for the whole
// tenant, beside the write budget (settings_scope_integration_test.go): the
// two sensitivity floors and archive.opt_out (follow-ups of issue #597). Every
// key is minted through /api/manage and every request goes through the Auth
// middleware.
//
//	go test -tags=integration ./internal/handler/ -run TestTenantWide -count=1 -v

// twConfirmed is the confirm of a DELETE that lowers a guarded sensitivity; the
// settings without that guard take it and ignore it.
const twConfirmed = confirmParam + "=true"

// twCase is one such setting: what an admin of a side scope sets, what the
// owner sets beside it, and what the code that applies it reads.
type twCase struct {
	name, key    string
	strict, lax  any    // as a PUT takes them
	strictV, lxV string // the same in an answer
	none         string // the value without a row
	// holds is what the setting's readers apply to the tenant's first scope.
	holds func() string
}

// twCases are the settings, with values for the tenant tn.
func twCases(t *testing.T, base *tenantAPI, tn ssTenant) []twCase {
	t.Helper()
	ctx := context.Background()
	return []twCase{{
		name: "scope_floor", key: settings.ScopeFloorKey,
		strict: `{"` + tn.home + `":"credentials"}`, lax: `{"` + tn.home + `":"internal"}`,
		strictV: `{"` + tn.home + `":"credentials"}`, lxV: `{"` + tn.home + `":"internal"}`, none: `{}`,
		holds: func() string {
			f, err := settings.OwnerFloor(ctx, base.pool, base.cfg, nil, []string{tn.home})
			if err != nil {
				return "error"
			}
			b, _ := json.Marshal(f)
			return string(b)
		},
	}, {
		name: "audit_min", key: settings.AuditMinKey,
		strict: "credentials", lax: "internal", strictV: `"credentials"`, lxV: `"internal"`, none: `"internal"`,
		holds: func() string {
			l, err := settings.OwnerAuditMin(ctx, base.pool, base.cfg, backends.SensPublic, tn.home)
			if err != nil {
				return "error"
			}
			return `"` + string(l) + `"`
		},
	}, {
		name: "archive_opt_out", key: settings.OptOutKey,
		strict: true, lax: false, strictV: `true`, lxV: `false`, none: `false`,
		holds: func() string {
			var out bool
			if err := base.pool.QueryRow(ctx, twOptedOutSQL(t), []string{tn.id}).Scan(&out); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprint(out)
		},
	}}
}

// twOptedOutSQL is the statement the call archive's writer asks whether a
// tenant opted out, taken from its source.
func twOptedOutSQL(t *testing.T) string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "../callarchive/record/writer.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	stmt := ""
	ast.Inspect(file, func(n ast.Node) bool {
		if v, ok := n.(*ast.ValueSpec); ok && v.Names[0].Name == "optedOutSQL" {
			stmt, _ = strconv.Unquote(v.Values[0].(*ast.BasicLit).Value)
		}
		return stmt == ""
	})
	if stmt == "" {
		t.Fatal("callarchive/record has no optedOutSQL")
	}
	return stmt
}

// twAnswer is what the tests read of a settings answer: GET's setting, or the
// top level of a PUT or a DELETE.
type twAnswer struct {
	Setting twView `json:"setting"`
	Audit   []struct {
		Action     string  `json:"action"`
		ActorLabel *string `json:"actor_label"`
	} `json:"audit"`
	Value    json.RawMessage `json:"value"`
	Source   string          `json:"source"`
	Warnings []string        `json:"warnings"`
}

type twView struct {
	Key        string          `json:"key"`
	Value      json.RawMessage `json:"value"`
	Source     string          `json:"source"`
	TenantRows json.RawMessage `json:"tenant_rows"`
	Refused    *osRefused      `json:"refused"`
}

// setting sends a request on key that has to succeed.
func (a *ssAPI) setting(caller, method, key, query string, value any) twAnswer {
	a.t.Helper()
	code, body := a.do(caller, method, "/api/settings/"+key+query, map[string]any{"value": value})
	var resp twAnswer
	if err := json.Unmarshal([]byte(body), &resp); err != nil || code != http.StatusOK {
		a.t.Fatalf("%s %s%s: %d %s", method, key, query, code, body)
	}
	return resp
}

// listed is the view of key in GET /api/settings.
func (a *ssAPI) listed(caller, key string) twView {
	a.t.Helper()
	_, body := a.do(caller, http.MethodGet, "/api/settings", nil)
	var resp struct {
		Settings []twView `json:"settings"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		a.t.Fatalf("GET /api/settings: %v %s", err, body)
	}
	i := slices.IndexFunc(resp.Settings, func(v twView) bool { return v.Key == key })
	if i < 0 {
		a.t.Fatalf("GET /api/settings does not list %s", key)
	}
	return resp.Settings[i]
}

// crossKey mints a key of tenant other with role homed at home, a scope of
// another tenant (only a server-admin does).
func (a *ssAPI) crossKey(base *tenantAPI, other ssTenant, home, role string) string {
	a.t.Helper()
	made := a.manage(ssOperatorKey, "api-key-create", map[string]any{"label": "tw-cross-" + role, "home_scope": home})
	if _, err := base.pool.Exec(context.Background(), `UPDATE context_api_keys SET tenant_id = $2::uuid, tenant_role = $3 WHERE id = $1::uuid`,
		made["id"], other.id, role); err != nil {
		a.t.Fatal(err)
	}
	return made["api_key"].(string)
}

// TestTenantWideRowOfAKeyHomedInAnotherTenantsScope: a key of one tenant
// homed in a scope of another one neither sets nor removes the row there,
// which holds for that whole tenant (the rule of the write budget since #794,
// of every setting since: TestForeignHomeSetsNoSetting), and reads it without
// the tenant's other rows.
func TestTenantWideRowOfAKeyHomedInAnotherTenantsScope(t *testing.T) {
	a, base := newSSAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	const home = "ssa:memb"
	keys := map[string]string{"owner": a.crossKey(base, other, home, "owner"), "admin": a.crossKey(base, other, home, "admin")}
	a.manage(tn.owner, "api-key-update", map[string]any{"id": a.keyIDOf(tn.member), "tenant_role": "admin"})
	homed := tn.member // now an admin of the scope's tenant with the same home scope
	for _, c := range twCases(t, base, tn) {
		t.Run(c.name, func(t *testing.T) {
			a := &ssAPI{t: t, router: a.router}
			before := c.holds()
			refused := func(role, method, query, row string) {
				t.Helper()
				code, body := a.do(keys[role], method, "/api/settings/"+c.key+query, map[string]any{"value": c.strict, "confirm_sensitivity_downgrade": true})
				if code != http.StatusForbidden || !strings.Contains(body, "belongs to another tenant") || strings.Contains(body, "ssa:") {
					t.Errorf("%s%s by a key of another tenant with the role %s: %d %s, want 403 without a scope", method, query, role, code, body)
				}
				if v, _ := scopeRowValue(t, base.pool, c.key, home); v != row {
					t.Errorf("%s%s by a key of another tenant with the role %s: the row at %s is %q, want %q", method, query, role, home, v, row)
				}
			}
			for role := range keys {
				refused(role, http.MethodPut, "", "")
				refused(role, http.MethodPut, "?scope="+home, "")
			}
			if now := c.holds(); now != before {
				t.Errorf("the refused writes changed what holds for the tenant from %s to %s", before, now)
			}

			// The row the tenant itself keeps there stays.
			a.setting(homed, http.MethodPut, c.key, "", c.strict)
			row, _ := scopeRowValue(t, base.pool, c.key, home)
			for role := range keys {
				refused(role, http.MethodDelete, "", row)
				refused(role, http.MethodDelete, "?scope="+home, row)
			}
			if now := c.holds(); now != c.strictV {
				t.Errorf("after the refused deletes %s holds, want %s", now, c.strictV)
			}
			// It reads its level as before: no other row of that tenant, and not
			// what one of them raises the value to; of a floor without the scopes
			// it does not know (settingReader).
			seen := c.lxV
			if c.key == settings.ScopeFloorKey {
				seen = "{}"
			}
			a.setting(homed, http.MethodDelete, c.key, "?"+twConfirmed, nil)
			a.setting(homed, http.MethodPut, c.key, "", c.lax)
			a.setting(tn.admin, http.MethodPut, c.key, "", c.strict)
			for _, got := range []twView{a.setting(keys["owner"], http.MethodGet, c.key, "", nil).Setting, a.listed(keys["owner"], c.key)} {
				if string(got.Value) != seen || string(got.TenantRows) != fmt.Sprintf(`[{"scope":"%s","value":%s,"in_effect":%t}]`, home, seen, seen != "{}") {
					t.Errorf("a key of another tenant reads %s and the rows %s, want its level's %s alone", got.Value, got.TenantRows, seen)
				}
			}
			if got := a.setting(homed, http.MethodGet, c.key, "", nil).Setting; string(got.Value) != c.strictV {
				t.Errorf("an admin of the tenant with the same home scope reads %s, want the %s in effect", got.Value, c.strictV)
			}
		})
	}
}

// TestTenantWideRowIsNamedAndLifted: a row an admin of a side scope sets holds
// for the owner's scope. The owner sees the value in effect and the row that
// sets it, its own PUT below it says so, and it removes the row with
// ?scope=<its scope>, as a server-admin does; nobody else does.
func TestTenantWideRowIsNamedAndLifted(t *testing.T) {
	a, base := newSSAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	at := "?scope=" + tn.side
	for _, c := range twCases(t, base, tn) {
		t.Run(c.name, func(t *testing.T) {
			a := &ssAPI{t: t, router: a.router}
			shows := func(who, key, query, value, source, rows string) {
				t.Helper()
				got := a.setting(key, http.MethodGet, c.key, query, nil).Setting
				if string(got.Value) != value || got.Source != source || string(got.TenantRows) != rows {
					t.Errorf("GET%s by %s: %s from %s, rows %s; want %s from %s, rows %s", query, who, got.Value, got.Source, got.TenantRows, value, source, rows)
				}
				if query != "" {
					return
				}
				if l := a.listed(key, c.key); string(l.Value) != value || l.Source != source || string(l.TenantRows) != rows {
					t.Errorf("the list of %s: %s from %s, rows %s; want %s from %s, rows %s", who, l.Value, l.Source, l.TenantRows, value, source, rows)
				}
			}
			holds := func(when, want string) {
				t.Helper()
				if got := c.holds(); got != want {
					t.Errorf("%s: %s holds, want %s", when, got, want)
				}
			}
			shows("the owner, no row", tn.owner, "", c.none, "default", "")

			a.setting(tn.admin, http.MethodPut, c.key, "", c.strict)
			holds("the admin of a side scope set the strict value", c.strictV)
			side := fmt.Sprintf(`{"scope":"%s","value":%s,"in_effect":true}`, tn.side, c.strictV)
			shows("the owner", tn.owner, "", c.strictV, "tenant", "["+side+"]")

			put := a.setting(tn.owner, http.MethodPut, c.key, "", c.lax)
			said := strings.Join(put.Warnings, "\n")
			if string(put.Value) != c.strictV || len(put.Warnings) != 1 || !strings.Contains(said, tn.side) || !strings.Contains(said, strings.Trim(c.strictV, `"`)) && !strings.Contains(said, "credentials") ||
				!strings.Contains(said, "DELETE /api/settings/"+c.key+"?scope=") {
				t.Errorf("the owner's PUT of %v answers %s and warns %q, want the strict value and the row at %s", c.lax, put.Value, put.Warnings, tn.side)
			}
			holds("the owner set the lax value beside it", c.strictV)
			both := fmt.Sprintf(`[{"scope":"%s","value":%s,"in_effect":false},%s]`, tn.home, c.lxV, side)
			shows("the owner, two rows", tn.owner, "", c.strictV, "tenant", both)
			shows("the admin, two rows", tn.admin, "", c.strictV, "tenant", both)
			shows("the server-admin", ssOperatorKey, "?scope="+tn.home, c.strictV, "tenant", both)
			shows("the server-admin at its own level", ssOperatorKey, "", c.none, "default", "")
			shows("the owner of another tenant", other.owner, "", c.none, "default", "")

			// Named by nobody but the owner and a server-admin.
			for _, r := range []struct{ who, key, scope string }{
				{"the admin", tn.admin, tn.home}, {"the admin", tn.admin, other.home}, {"another tenant's owner", other.owner, tn.side},
				{"another tenant's owner", other.owner, "ss-none"}, {"the owner", tn.owner, other.side}, {"the owner", tn.owner, "_global"},
			} {
				for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
					if code, body := a.do(r.key, method, "/api/settings/"+c.key+"?scope="+r.scope, map[string]any{"value": c.lax}); code != http.StatusForbidden || !strings.Contains(body, scopeRefusedText) {
						t.Errorf("%s, %s at %s: %d %s, want the one 403", r.who, method, r.scope, code, body)
					}
				}
			}
			if code, _ := a.do(tn.member, http.MethodDelete, "/api/settings/"+c.key+at, nil); code != http.StatusForbidden {
				t.Errorf("a member removes the row at %s: %d, want 403", tn.side, code)
			}
			holds("after the refused requests", c.strictV)

			// Lifted by the owner, then by a server-admin.
			hist := a.setting(tn.owner, http.MethodGet, c.key, at, nil).Audit
			if len(hist) != 1 || hist[0].Action != "set" || hist[0].ActorLabel == nil || *hist[0].ActorLabel != "ssa-side" {
				t.Errorf("the history at %s: %+v, want the admin's set", tn.side, hist)
			}
			if del := a.setting(tn.owner, http.MethodDelete, c.key, at+"&"+twConfirmed, nil); string(del.Value) != c.lxV {
				t.Errorf("the owner's DELETE at %s answers %s, want %s", tn.side, del.Value, c.lxV)
			}
			holds("the owner removed the row", c.lxV)
			shows("the owner, its own row", tn.owner, "", c.lxV, "tenant", fmt.Sprintf(`[{"scope":"%s","value":%s,"in_effect":true}]`, tn.home, c.lxV))
			a.setting(tn.admin, http.MethodPut, c.key, "", c.strict)
			a.setting(ssOperatorKey, http.MethodDelete, c.key, at+"&"+twConfirmed, nil)
			holds("the server-admin removed the row", c.lxV)
		})
	}
	if code, body := a.do(tn.owner, http.MethodGet, "/api/settings/pool.default_block_sensitivity"+at, nil); code != http.StatusUnprocessableEntity {
		t.Errorf("?scope= on a setting of the scope alone: %d %s, want 422", code, body)
	}
}

// TestTenantWideRowThatCannotBeRead: a floor row at a side scope whose value
// the binary cannot read stops every send of the tenant on that floor
// (issue #758). The owner's view names the scope, its PUT says that nothing is
// sent, and it removes the row.
func TestTenantWideRowThatCannotBeRead(t *testing.T) {
	a, base := newSSAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	for _, c := range twCases(t, base, tn)[:2] {
		t.Run(c.name, func(t *testing.T) {
			a := &ssAPI{t: t, router: a.router}
			a.setting(tn.admin, http.MethodPut, c.key, "", c.strict)
			if _, err := base.pool.Exec(context.Background(), `UPDATE context_settings SET value = '"bogus"' WHERE key = $1 AND scope = $2`, c.key, tn.side); err != nil {
				t.Fatal(err)
			}
			if err := settings.Reload(context.Background(), base.pool, base.cfg); err != nil {
				t.Fatal(err)
			}
			if got := c.holds(); got != "error" {
				t.Fatalf("premise: %s holds beside a row that cannot be read", got)
			}
			for _, v := range []twView{a.setting(tn.owner, http.MethodGet, c.key, "", nil).Setting, a.listed(tn.owner, c.key)} {
				if v.Refused == nil || !slices.Equal(v.Refused.Scopes, []string{tn.side}) || v.TenantRows != nil {
					t.Errorf("the owner's view: refused %+v, rows %s; want the row at %s refused and none listed", v.Refused, v.TenantRows, tn.side)
				}
			}
			if v := a.setting(other.owner, http.MethodGet, c.key, "", nil).Setting; v.Refused != nil {
				t.Errorf("another tenant's owner sees refused %+v", v.Refused)
			}
			if put := a.setting(tn.owner, http.MethodPut, c.key, "", c.lax); len(put.Warnings) != 1 ||
				!strings.Contains(put.Warnings[0], "the row at "+tn.side+" does not take effect") || !strings.Contains(put.Warnings[0], "nothing is sent on it") {
				t.Errorf("the owner's PUT beside it warns %q", put.Warnings)
			}
			// So does the DELETE of its own row: what it answers with is not in
			// effect while the other row stands.
			if del := a.setting(tn.owner, http.MethodDelete, c.key, "?"+twConfirmed, nil); len(del.Warnings) != 1 ||
				!strings.Contains(del.Warnings[0], "the row at "+tn.side+" does not take effect") || !strings.Contains(del.Warnings[0], "nothing is sent on it") {
				t.Errorf("the owner's DELETE beside it warns %q", del.Warnings)
			}
			a.setting(tn.owner, http.MethodPut, c.key, "", c.lax)
			// Its own admin overwrites it: that write mends the row. A scope floor
			// has no value above "nothing is sent", so every one needs the confirm
			// (TestScopeFloorConfirmBesideARowThatCannotBeRead).
			var put twAnswer
			if c.key == settings.ScopeFloorKey {
				put = sfWriter{a, base.pool, tn.admin, "", tn.side}.confirmed("the admin's PUT over its unreadable row", c.strict.(string), "")
			} else {
				put = a.setting(tn.admin, http.MethodPut, c.key, "", c.strict)
			}
			if len(put.Warnings) != 0 || string(put.Value) != c.strictV {
				t.Errorf("the admin's PUT over its unreadable row answers %s and warns %q", put.Value, put.Warnings)
			}
			a.setting(tn.owner, http.MethodDelete, c.key, "?scope="+tn.side+"&"+twConfirmed, nil)
			if v := a.setting(tn.owner, http.MethodGet, c.key, "", nil).Setting; v.Refused != nil || string(v.Value) != c.lxV {
				t.Errorf("after the DELETE: %s, refused %+v; want %s", v.Value, v.Refused, c.lxV)
			}
			if got := c.holds(); got != c.lxV {
				t.Errorf("after the DELETE %s holds, want %s", got, c.lxV)
			}
		})
	}
}

// TestTenantWideAuditMinDowngrade: the confirm guard of
// pool.llm_audit_min_sensitivity compares with the value of the level that is
// written, named or home, and no answer says that a value was lowered while a
// row at another scope keeps it.
func TestTenantWideAuditMinDowngrade(t *testing.T) {
	a, base := newSSAPI(t)
	tn := a.tenant("ssa")
	put := func(query, value string, confirm bool) (int, twAnswer, string) {
		t.Helper()
		code, body := a.do(tn.owner, http.MethodPut, "/api/settings/"+settings.AuditMinKey+query, map[string]any{"value": value, "confirm_sensitivity_downgrade": confirm})
		var resp twAnswer
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatal(err)
		}
		return code, resp, body
	}
	at := "?scope=" + tn.side
	a.setting(tn.admin, http.MethodPut, settings.AuditMinKey, "", "credentials")
	a.setting(tn.owner, http.MethodPut, settings.AuditMinKey, "", "credentials")

	if code, _, body := put(at, "personal", false); code != http.StatusUnprocessableEntity || !strings.Contains(body, "confirm_sensitivity_downgrade") {
		t.Errorf("lowering the row at %s without the confirm: %d %s, want 422", tn.side, code, body)
	}
	if v, _ := scopeRowValue(t, base.pool, settings.AuditMinKey, tn.side); v != `"credentials"` {
		t.Errorf("the refused write left %s", v)
	}
	code, resp, body := put("", "internal", true)
	if code != http.StatusOK || string(resp.Value) != `"credentials"` || slicesContainsSubstring(resp.Warnings, "lowered") || !slicesContainsSubstring(resp.Warnings, tn.side+" = credentials") {
		t.Errorf("lowering the own row beside the one at %s: %d %s; want credentials in effect, nothing lowered, the row named", tn.side, code, body)
	}
	// Raising the own row below the other one lowers nothing and asks for nothing.
	if code, _, body := put("", "personal", false); code != http.StatusOK {
		t.Errorf("raising the own row below the one at %s: %d %s, want 200", tn.side, code, body)
	}
	code, resp, body = put(at, "internal", true)
	if code != http.StatusOK || string(resp.Value) != `"personal"` || !slicesContainsSubstring(resp.Warnings, "lowered credentials → personal") || !slicesContainsSubstring(resp.Warnings, tn.home+" = personal") {
		t.Errorf("lowering the row at %s with the confirm: %d %s; want personal in effect and said", tn.side, code, body)
	}
}

// TestSensitivityRowRemovedNeedsTheConfirm: a DELETE of a row that lowers the
// level of its scope asks for the confirm a PUT of the lower level asks for,
// at the own level, at a named scope and at _global, and its answer says what
// the value fell to. One that lowers nothing asks for nothing, and none says
// that a value was lowered while another row holds it (finding L2 of the check
// of PR #812).
func TestSensitivityRowRemovedNeedsTheConfirm(t *testing.T) {
	a, base := newSSAPI(t)
	tn := a.tenant("ssa")
	del := func(who, key, query string) (int, twAnswer, string) {
		t.Helper()
		code, body := a.do(who, http.MethodDelete, "/api/settings/"+key+query, nil)
		var resp twAnswer
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatal(err)
		}
		return code, resp, body
	}
	refused := func(who, key, query, scope, text string) {
		t.Helper()
		row, _ := scopeRowValue(t, base.pool, key, scope)
		for _, q := range []string{query, joinQuery(query, "confirm_sensitivity_downgrade=false")} {
			if code, _, body := del(who, key, q); code != http.StatusUnprocessableEntity || !strings.Contains(body, text) || !strings.Contains(body, "?"+twConfirmed) {
				t.Errorf("DELETE %s%s without the confirm: %d %s, want 422 with %q", key, q, code, body, text)
			}
		}
		if now, _ := scopeRowValue(t, base.pool, key, scope); now != row || row == "" {
			t.Errorf("the refused DELETE %s left %q at %s, want %q", key, now, scope, row)
		}
	}
	removed := func(who, key, query, value, warning string) {
		t.Helper()
		code, resp, body := del(who, key, query)
		if code != http.StatusOK || string(resp.Value) != value || (warning == "") != (len(resp.Warnings) == 0) || warning != "" && !slicesContainsSubstring(resp.Warnings, warning) {
			t.Errorf("DELETE %s%s: %d %s, want %s in effect and the warning %q", key, query, code, body, value, warning)
		}
	}
	at := "?scope=" + tn.side

	// The owner's own row, then one at another scope beside it.
	a.setting(tn.owner, http.MethodPut, settings.AuditMinKey, "", "credentials")
	refused(tn.owner, settings.AuditMinKey, "", tn.home, "from credentials to internal")
	refused(tn.owner, settings.AuditMinKey, "?scope="+tn.home, tn.home, "from credentials to internal")
	removed(tn.owner, settings.AuditMinKey, "?"+twConfirmed, `"internal"`, "lowered credentials → internal")
	a.setting(tn.admin, http.MethodPut, settings.AuditMinKey, "", "credentials")
	a.setting(tn.owner, http.MethodPut, settings.AuditMinKey, "", "personal")
	refused(tn.owner, settings.AuditMinKey, at, tn.side, "from credentials to internal")
	refused(ssOperatorKey, settings.AuditMinKey, at, tn.side, "from credentials to internal")
	removed(tn.owner, settings.AuditMinKey, at+"&"+twConfirmed, `"personal"`, "lowered credentials → personal")
	// Another row holds the level: the confirm is about what this row protects,
	// and nothing was lowered.
	a.setting(tn.admin, http.MethodPut, settings.AuditMinKey, "", "credentials")
	refused(tn.owner, settings.AuditMinKey, "", tn.home, "from personal to internal")
	removed(tn.owner, settings.AuditMinKey, "?"+twConfirmed, `"credentials"`, "")

	// A row that cannot be read holds its scope at credentials.
	if _, err := base.pool.Exec(context.Background(), `UPDATE context_settings SET value = '"bogus"' WHERE key = $1 AND scope = $2`, settings.AuditMinKey, tn.side); err != nil {
		t.Fatal(err)
	}
	refused(tn.owner, settings.AuditMinKey, at, tn.side, "does not take effect")
	// Beside it nothing is sent, so another row that goes lowers nothing yet.
	a.setting(tn.owner, http.MethodPut, settings.AuditMinKey, "", "personal")
	for _, step := range []func() []string{
		func() []string {
			_, resp, _ := del(tn.owner, settings.AuditMinKey, "?"+twConfirmed)
			return resp.Warnings
		},
		func() []string {
			a.setting(tn.owner, http.MethodPut, settings.AuditMinKey, "", "personal")
			_, body := a.do(tn.owner, http.MethodPut, "/api/settings/"+settings.AuditMinKey, map[string]any{"value": "internal", "confirm_sensitivity_downgrade": true})
			var resp twAnswer
			if err := json.Unmarshal([]byte(body), &resp); err != nil {
				t.Fatal(err)
			}
			return resp.Warnings
		},
	} {
		if w := step(); len(w) != 1 || !strings.Contains(w[0], "the row at "+tn.side+" does not take effect") || !strings.Contains(w[0], "nothing is sent on it") {
			t.Errorf("lowering a row beside one that cannot be read warns %q, want that row alone", w)
		}
	}
	a.setting(tn.owner, http.MethodDelete, settings.AuditMinKey, "", nil)
	removed(tn.owner, settings.AuditMinKey, at+"&"+twConfirmed, `"internal"`, "lowered credentials → internal")
	// An unreadable one at _global: what the tenant's row leaves is not known.
	a.setting(ssOperatorKey, http.MethodPut, settings.AuditMinKey, "", "personal")
	a.setting(tn.owner, http.MethodPut, settings.AuditMinKey, "", "credentials")
	if _, err := base.pool.Exec(context.Background(), `UPDATE context_settings SET value = '"bogus"' WHERE key = $1 AND scope = '_global'`, settings.AuditMinKey); err != nil {
		t.Fatal(err)
	}
	if err := settings.Reload(context.Background(), base.pool, base.cfg); err != nil {
		t.Fatal(err)
	}
	refused(tn.owner, settings.AuditMinKey, "", tn.home, "can be lower once that row is fixed")
	removed(tn.owner, settings.AuditMinKey, "?"+twConfirmed, `"credentials"`, "the row at _global does not take effect")
	if code, _, body := del(tn.owner, settings.AuditMinKey, ""); code != http.StatusNotFound {
		t.Errorf("a DELETE without a row beside it: %d %s, want 404", code, body)
	}
	a.setting(ssOperatorKey, http.MethodDelete, settings.AuditMinKey, "?"+twConfirmed, nil)

	// _global: for every tenant. A tenant's row at its level lowers nothing when
	// it goes, and below the default a removal raises.
	a.setting(ssOperatorKey, http.MethodPut, settings.AuditMinKey, "", "personal")
	a.setting(tn.owner, http.MethodPut, settings.AuditMinKey, "", "personal")
	removed(tn.owner, settings.AuditMinKey, "", `"personal"`, "")
	refused(ssOperatorKey, settings.AuditMinKey, "", store.GlobalScope, "from personal to internal")
	removed(ssOperatorKey, settings.AuditMinKey, "?"+twConfirmed, `"internal"`, "lowered personal → internal")
	if code, body := a.do(ssOperatorKey, http.MethodPut, "/api/settings/"+settings.AuditMinKey, map[string]any{"value": "public", "confirm_sensitivity_downgrade": true}); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	a.setting(tn.owner, http.MethodPut, settings.AuditMinKey, "", "public")
	removed(tn.owner, settings.AuditMinKey, "", `"public"`, "")
	removed(ssOperatorKey, settings.AuditMinKey, "", `"internal"`, "")

	// The two default sensitivities carry the same guard.
	const query, block = "pool.default_query_sensitivity", "pool.default_block_sensitivity"
	a.setting(tn.owner, http.MethodPut, query, "", "credentials")
	refused(tn.owner, query, "", tn.home, "from credentials to personal")
	removed(tn.owner, query, "?"+twConfirmed, `"personal"`, "lowered credentials → personal")
	a.setting(tn.owner, http.MethodPut, block, "", "credentials")
	removed(tn.owner, block, "", `"credentials"`, "")

	// No row: nothing to lower. A key without the guard takes the parameter as a
	// PUT takes the field.
	if code, _, body := del(tn.owner, settings.AuditMinKey, ""); code != http.StatusNotFound {
		t.Errorf("a DELETE without a row: %d %s, want 404", code, body)
	}
	a.setting(tn.owner, http.MethodPut, "rerank.max_docs", "", 20)
	removed(tn.owner, "rerank.max_docs", "?"+twConfirmed, "50", "")

	// The parameter is a DELETE's alone and takes true or false once.
	for _, r := range []struct{ method, query, says string }{
		{http.MethodGet, "?" + twConfirmed, "unknown query parameter"}, {http.MethodPut, "?" + twConfirmed, "unknown query parameter"},
		{http.MethodDelete, "?confirm_sensitivity_downgrade", "must be true or false"}, {http.MethodDelete, "?confirm_sensitivity_downgrade=1", "must be true or false"},
		{http.MethodDelete, "?" + twConfirmed + "&" + twConfirmed, "must be true or false"},
	} {
		if code, body := a.do(tn.owner, r.method, "/api/settings/"+settings.AuditMinKey+r.query, map[string]any{"value": "internal"}); code != http.StatusBadRequest || !strings.Contains(body, r.says) {
			t.Errorf("%s%s: %d %s, want 400 %q", r.method, r.query, code, body, r.says)
		}
	}
}

// TestGuardedRefusalNamesTheCommand: the 422 of a guarded setting names the
// command that confirms the write, as it was sent. The web settings page shows
// the text and cannot confirm (finding L4 of the check of PR #812).
func TestGuardedRefusalNamesTheCommand(t *testing.T) {
	a, _ := newSSAPI(t)
	tn := a.tenant("ssa")
	const key = settings.AuditMinKey
	path := "/api/settings/" + key
	for _, c := range []struct {
		what, who, query string
		method           string
		body             any
		command          string
	}{
		{"PUT at the own scope", tn.owner, "", http.MethodPut, map[string]any{"value": "internal"},
			"ctx settings set " + key + " internal --confirm-sensitivity-downgrade"},
		{"DELETE at the own scope", tn.owner, "", http.MethodDelete, nil,
			"ctx settings unset " + key + " --confirm-sensitivity-downgrade"},
		{"PUT at a named scope", tn.owner, "?scope=" + tn.side, http.MethodPut, map[string]any{"value": "internal"},
			"ctx settings set " + key + " internal --scope " + tn.side + " --confirm-sensitivity-downgrade"},
		{"DELETE at a named scope", ssOperatorKey, "?scope=" + tn.side, http.MethodDelete, nil,
			"ctx settings unset " + key + " --scope " + tn.side + " --confirm-sensitivity-downgrade"},
	} {
		a.setting(tn.owner, http.MethodPut, key, "", "credentials")
		a.setting(tn.admin, http.MethodPut, key, "", "credentials")
		code, answer := a.do(c.who, c.method, path+c.query, c.body)
		var resp struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal([]byte(answer), &resp); err != nil || code != http.StatusUnprocessableEntity || !strings.Contains(resp.Error, c.command) {
			t.Errorf("%s: %d %s, want a 422 that names %q", c.what, code, answer, c.command)
		}
	}
}

// TestGuardedWriteThatLosesADeadlock: a guarded write takes the setting's lock
// and then the key's rows; a transaction in SQL that holds a row and then asks
// for the lock closes a cycle, and PostgreSQL ends the request's transaction
// (40P01). That is contention and answers 409 write_conflict as every other
// write surface does, where it was a 500 (finding L3 of the check of PR #812).
func TestGuardedWriteThatLosesADeadlock(t *testing.T) {
	a, base := newSSAPI(t)
	tn := a.tenant("ssa")
	const key = settings.AuditMinKey
	a.setting(ssOperatorKey, http.MethodPut, key, "", "internal")
	a.setting(tn.owner, http.MethodPut, key, "", "personal")
	f := &sbFixture{pool: base.pool}
	for _, c := range []struct {
		method, query string
		body          any
	}{
		{http.MethodPut, "", map[string]any{"value": "credentials"}},
		{http.MethodDelete, "?" + twConfirmed, nil},
	} {
		wcsDeadlock(t, f, `SELECT 1 FROM context_settings WHERE key = $1 AND scope = '_global' FOR UPDATE`, []any{key},
			`SELECT pg_advisory_xact_lock(hashtext('ctx:setting'), hashtext($1::text))`, []any{key}, func() wcsAnswer {
				code, answer := a.do(tn.owner, c.method, "/api/settings/"+key+c.query, c.body)
				var resp struct{ Code, Error string }
				_ = json.Unmarshal([]byte(answer), &resp)
				return wcsAnswer{status: code, code: resp.Code, error: resp.Error, rest: true}
			}, "")
		if v, _ := scopeRowValue(t, base.pool, key, tn.home); v != `"personal"` {
			t.Errorf("%s beside a deadlock left %s at %s, want the row as it was", c.method, v, tn.home)
		}
	}
}

// joinQuery is query with one more parameter.
func joinQuery(query, param string) string {
	if query == "" {
		return "?" + param
	}
	return query + "&" + param
}

// TestTenantWideFloorOfTheOperator: beside a row of the tenant the operator's
// _global level stays the lower bound, and a warning says "stays" only of the
// level that holds.
func TestTenantWideFloorOfTheOperator(t *testing.T) {
	a, base := newSSAPI(t)
	tn := a.tenant("ssa")
	floor := func(levels map[string]string) string {
		b, _ := json.Marshal(levels)
		return string(b)
	}
	memb := "ssa:memb"
	a.setting(ssOperatorKey, http.MethodPut, settings.ScopeFloorKey, "", floor(map[string]string{tn.home: "personal", memb: "personal"}))
	// Every level of a row counts for every key of the tenant, the one of a
	// scope the tenant does not own as well (rule 1 of issue #750).
	a.setting(tn.admin, http.MethodPut, settings.ScopeFloorKey, "", floor(map[string]string{tn.home: "credentials", tn.side: "internal", "ssb-none": "credentials"}))
	put := a.setting(tn.owner, http.MethodPut, settings.ScopeFloorKey, "", floor(map[string]string{tn.home: "internal", memb: "internal"}))
	if want := floor(map[string]string{tn.home: "credentials", memb: "personal", tn.side: "internal", "ssb-none": "credentials"}); string(put.Value) != want {
		t.Errorf("in effect: %s, want %s", put.Value, want)
	}
	if len(put.Warnings) != 2 || !strings.HasSuffix(put.Warnings[0], ": "+memb+" stays personal") || strings.Contains(put.Warnings[1], memb) ||
		!strings.Contains(put.Warnings[1], tn.home+" stays credentials (the row at "+tn.side+"), "+tn.side+" stays internal (the row at "+tn.side+"), ssb-none stays credentials (the row at "+tn.side+") ") {
		t.Errorf("warnings %q; want %s held by _global, %s, %s and ssb-none held by the row at %s", put.Warnings, memb, tn.home, tn.side, tn.side)
	}
	// The own row left empty still leaves the other one in effect.
	if w := a.setting(tn.owner, http.MethodPut, settings.ScopeFloorKey, "", "{}").Warnings; len(w) != 1 || !strings.Contains(w[0], tn.home+" stays credentials") {
		t.Errorf("an empty floor beside it warns %q", w)
	}
	// A server-admin's _global value below a row of its own tenant names it.
	a.setting(ssOperatorKey, http.MethodPut, settings.ScopeFloorKey, "?scope=private", floor(map[string]string{"private": "credentials"}))
	operator := sfWriter{a, base.pool, ssOperatorKey, "", store.GlobalScope}
	if w := operator.confirmed("a lower _global value", floor(map[string]string{"private": "internal"}), tn.home+" personal → no floor, "+memb+" personal → no floor").Warnings; len(w) != 2 || !strings.Contains(w[1], "private stays credentials (the row at private)") {
		t.Errorf("a _global value beside a stricter row at the server-admin's home scope warns %q", w)
	}
	if v, _ := scopeRowValue(t, base.pool, settings.ScopeFloorKey, store.GlobalScope); !strings.Contains(v, "internal") {
		t.Errorf("the _global row is %s", v)
	}

	// Where _global holds the level as well, removing the row changes nothing:
	// no row is named, and none is marked as the one in effect. At a scope the
	// tenant does not know the row is named all the same: leaving it out would
	// tell that the operator floors the scope.
	operator.confirmed("another _global value", floor(map[string]string{tn.home: "credentials", "ssb-none": "credentials"}), "private internal → no floor")
	if w := a.setting(tn.owner, http.MethodPut, settings.ScopeFloorKey, "", "{}").Warnings; len(w) != 1 || strings.Contains(w[0], tn.home) || !strings.Contains(w[0], "ssb-none stays credentials (the row at "+tn.side+")") || !strings.Contains(w[0], tn.side+" stays internal") {
		t.Errorf("an empty floor beside the level both hold warns %q, want the scope the row alone holds and the one the tenant does not know", w)
	}
	a.setting(ssOperatorKey, http.MethodPut, settings.AuditMinKey, "", "credentials")
	a.setting(tn.admin, http.MethodPut, settings.AuditMinKey, "", "credentials")
	got := a.setting(tn.owner, http.MethodGet, settings.AuditMinKey, "", nil).Setting
	if string(got.Value) != `"credentials"` || got.Source != "db" || string(got.TenantRows) != `[{"scope":"`+tn.side+`","value":"credentials","in_effect":false}]` {
		t.Errorf("the level both hold: %s from %s, rows %s; want it from db and the row not in effect", got.Value, got.Source, got.TenantRows)
	}
	code, body := a.do(tn.owner, http.MethodPut, "/api/settings/"+settings.AuditMinKey, map[string]any{"value": "internal", "confirm_sensitivity_downgrade": true})
	if code != http.StatusOK || !strings.Contains(body, "stays credentials") || strings.Contains(body, tn.side) {
		t.Errorf("a value below the level both hold: %d %s; want _global named and no row", code, body)
	}
}

// TestTenantWideWithTheOverrideLayerOff: CTX_SETTINGS_DISABLE takes the
// _global rows out of the configuration and leaves the tenants' rows, which
// the folds and the archive's writer go on counting; so does the view.
func TestTenantWideWithTheOverrideLayerOff(t *testing.T) {
	a, base := newSSAPI(t)
	tn := a.tenant("ssa")
	cases := twCases(t, base, tn)
	for _, c := range cases {
		a.setting(tn.admin, http.MethodPut, c.key, "", c.strict)
	}
	t.Setenv(settings.EnvDisable, "1")
	for _, c := range cases {
		got := a.setting(tn.owner, http.MethodGet, c.key, "", nil).Setting
		if holds := c.holds(); string(got.Value) != holds || holds != c.strictV || got.TenantRows == nil {
			t.Errorf("%s: the view shows %s and the rows %s, %s holds", c.name, got.Value, got.TenantRows, holds)
		}
	}
}

// TestTenantWideOptOutOfTheOperator: archive.opt_out at _global stops the call
// archive for every tenant, a tenant's own false included, and the view says
// so.
func TestTenantWideOptOutOfTheOperator(t *testing.T) {
	a, base := newSSAPI(t)
	tn := a.tenant("ssa")
	a.setting(tn.owner, http.MethodPut, settings.OptOutKey, "", false)
	a.setting(ssOperatorKey, http.MethodPut, settings.OptOutKey, "", true)
	got := a.setting(tn.owner, http.MethodGet, settings.OptOutKey, "", nil).Setting
	if string(got.Value) != "true" || got.Source != "db" || string(got.TenantRows) != `[{"scope":"`+tn.home+`","value":false,"in_effect":false}]` {
		t.Errorf("the owner sees %s from %s, rows %s; want the server-admin's true", got.Value, got.Source, got.TenantRows)
	}
	// Both say so: removing the tenant's row changes nothing, so it is not the
	// one in effect.
	a.setting(tn.owner, http.MethodPut, settings.OptOutKey, "", true)
	got = a.setting(tn.owner, http.MethodGet, settings.OptOutKey, "", nil).Setting
	if string(got.Value) != "true" || got.Source != "db" || string(got.TenantRows) != `[{"scope":"`+tn.home+`","value":true,"in_effect":false}]` {
		t.Errorf("beside a true of its own the owner sees %s from %s, rows %s; want the server-admin's true", got.Value, got.Source, got.TenantRows)
	}

	// The writer takes the JSON true alone; the string is none (only an edit
	// in SQL writes one).
	a.setting(ssOperatorKey, http.MethodPut, settings.OptOutKey, "", false)
	if _, err := base.pool.Exec(context.Background(), `UPDATE context_settings SET value = '"true"' WHERE key = $1 AND scope = $2`, settings.OptOutKey, tn.home); err != nil {
		t.Fatal(err)
	}
	if err := settings.Reload(context.Background(), base.pool, base.cfg); err != nil {
		t.Fatal(err)
	}
	holds := twCases(t, base, tn)[2].holds()
	if got := a.setting(tn.owner, http.MethodGet, settings.OptOutKey, "", nil).Setting; string(got.Value) != holds || holds != "false" {
		t.Errorf("beside a row with the string: the owner sees %s, %s holds", got.Value, holds)
	}
}
