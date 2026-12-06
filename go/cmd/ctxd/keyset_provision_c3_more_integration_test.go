//go:build integration

// Achse 02, cluster C-3, the refusals the S1 file does not hold
// (keyset_provision_c3_integration_test.go): replace_label never revokes an
// owner, admin or server-admin key; a refusal after replace_label leaves the
// replaced key active (one transaction); a fault in the middle of the set
// leaves no scope, key or principal behind and no key material in the log;
// the audit trail names the caller and carries no key material; malformed
// sets are refused before anything is written; a narrowed request and an
// offboarding tenant provision nothing. Every refusal test ends with a valid
// call of the same caller (its control), as in the S1 file.
//
//	go test -tags=integration -p 1 -count=1 -run '^TestC3' ./cmd/ctxd/
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// TestC3ReplaceLabelNeverRevokesAnAdministrativeKey: replace_label deactivates
// member keys only. Named on the label of the tenant's owner key, of an admin
// key or of the server-admin key, the whole call is a 409 and the key keeps
// working — an admin cannot revoke the owner this way, an owner not the last
// owner, nobody the server-admin key.
func TestC3ReplaceLabelNeverRevokesAnAdministrativeKey(t *testing.T) {
	w := c3Setup(t)
	ownerLabel, _ := w.whoami(t, w.owner)["label"].(string)
	r := w.manage(t, w.owner, map[string]any{"action": "api-key-create", "data": map[string]any{"label": "c3-tadmin", "home_scope": "c3t:main"}}).must(t, "admin key")
	tadmin, _ := r.body["api_key"].(string)
	tadminID, _ := r.body["id"].(string)
	w.manage(t, w.owner, map[string]any{"action": "api-key-update", "data": map[string]any{"id": tadminID, "tenant_role": "admin"}}).must(t, "promote to admin")
	scopes, labels := w.state(t)

	for _, tc := range []struct {
		caller, label, what string
	}{
		{tadmin, ownerLabel, "an admin on the owner's label"},
		{w.owner, ownerLabel, "the owner on its own label"},
		{w.owner, "c3-tadmin", "the owner on an admin key's label"},
	} {
		k := c3Key(tc.label, "members", nil, nil, "required")
		k["replace_label"] = true
		r := w.provision(t, tc.caller, []string{"members"}, k)
		if r.status != http.StatusConflict {
			t.Errorf("%s: HTTP %d %s, want 409", tc.what, r.status, r.raw)
		}
		// The same form as the refusal of a taken label: the labels named.
		if got := fmt.Sprint(r.body["labels"]); got != "["+tc.label+"]" {
			t.Errorf("%s: the refusal names labels %s, want [%s]", tc.what, got, tc.label)
		}
		w.wantUnchanged(t, tc.what, scopes, labels)
	}
	for key, name := range map[string]string{w.owner: "owner", tadmin: "admin"} {
		if s := w.do(t, http.MethodGet, "/api/whoami", key, nil); s.status != http.StatusOK {
			t.Errorf("the %s key no longer authenticates: HTTP %d", name, s.status)
		}
	}

	// The server-admin key, in its own default tenant, by the server-admin.
	k := c3Key("c3-admin", "c3x", nil, nil, "required")
	k["replace_label"] = true
	if r := w.provision(t, c3AdminKey, []string{"c3x"}, k); r.status != http.StatusConflict {
		t.Errorf("replace_label on the server-admin key's label: HTTP %d %s, want 409", r.status, r.raw)
	}
	if s := w.do(t, http.MethodGet, "/api/whoami", c3AdminKey, nil); s.status != http.StatusOK {
		t.Errorf("the server-admin key no longer authenticates: HTTP %d", s.status)
	}

	k = c3Key("c3-fresh-label", "members", nil, nil, "required")
	k["replace_label"] = true
	w.provision(t, tadmin, []string{"members"}, k).must(t, "control: replace_label on a label no key carries, by the admin")
}

// TestC3ARefusalKeepsTheReplacedKey: replace_label and the rest of the set are
// one transaction — when a later step of the same call is refused (a foreign
// scope of another key, max_keys), the key it would have replaced stays
// active and nothing of the set exists.
func TestC3ARefusalKeepsTheReplacedKey(t *testing.T) {
	w := c3Setup(t)
	const label = "hermes:discord:333:members"
	r := w.provision(t, w.owner, []string{"members"}, c3Key(label, "members", nil, nil, "required")).must(t, "first provision")
	_, _, first := c3KeysOf(r)
	r = w.manage(t, c3AdminKey, map[string]any{"action": "tenant-create", "data": map[string]any{"slug": "c3y", "display_name": "C3 other"}}).must(t, "second tenant")
	foreign, _ := r.body["scope"].(string)
	scopes, labels := w.state(t)

	k := c3Key(label, "members", nil, nil, "required")
	k["replace_label"] = true
	if r := w.provision(t, w.owner, []string{"mods"}, k, c3Key("c3-foreign", "mods", []string{foreign}, nil, "required")); r.status != http.StatusForbidden {
		t.Errorf("replace_label with a foreign scope in the set: HTTP %d %s, want 403", r.status, r.raw)
	}
	w.wantUnchanged(t, "after the foreign-scope refusal", scopes, labels)

	// max_keys: owner + the first key = 2 active; replacing frees one, two
	// new keys pass the limit of 2 anyway.
	w.manage(t, c3AdminKey, map[string]any{"action": "tenant-limit-set", "id": w.tenantID, "data": map[string]any{"max_scopes": 25, "max_keys": 2}}).must(t, "tenant-limit-set")
	if r := w.provision(t, w.owner, nil, k, c3Key("c3-second", "members", nil, nil, "required")); r.status != http.StatusTooManyRequests {
		t.Errorf("replace_label plus one key over max_keys: HTTP %d %s, want 429", r.status, r.raw)
	}
	w.wantUnchanged(t, "after the key-quota refusal", scopes, labels)
	if s := w.do(t, http.MethodGet, "/api/whoami", first[label], nil); s.status != http.StatusOK {
		t.Errorf("the key the refused call would have replaced no longer authenticates: HTTP %d", s.status)
	}
	w.provision(t, w.owner, nil, k).must(t, "control: the replacement alone")
}

// TestC3AFaultInTheMiddleLeavesNothing: the database refuses the second key
// of a set (a trigger), after the scopes and the first key were written in
// the transaction. The answer is a 500 with one line; no scope, key or
// principal of the set remains, and the line carries no key material.
func TestC3AFaultInTheMiddleLeavesNothing(t *testing.T) {
	w := c3Setup(t)
	ctx := context.Background()
	for _, q := range []string{
		`CREATE FUNCTION c3_refuse_second() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN IF NEW.label = 'c3-fault-b' THEN RAISE EXCEPTION 'c3 probe fault'; END IF; RETURN NEW; END $$`,
		`CREATE TRIGGER c3_refuse_second BEFORE INSERT ON context_api_keys FOR EACH ROW EXECUTE FUNCTION c3_refuse_second()`,
	} {
		if _, err := w.pool.Exec(ctx, q); err != nil {
			t.Fatalf("fault fixture: %v", err)
		}
	}
	principals := func() int {
		var n int
		if err := w.pool.QueryRow(ctx, `SELECT count(*) FROM context_principals`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	scopes, labels := w.state(t)
	before := principals()

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	r := w.provision(t, w.owner, []string{"fa", "fb"},
		c3Key("c3-fault-a", "fa", nil, nil, "required"),
		c3Key("c3-fault-b", "fb", []string{"fa"}, nil, "required"))
	slog.SetDefault(prev)
	if r.status != http.StatusInternalServerError {
		t.Errorf("a fault on the second key: HTTP %d %s, want 500", r.status, r.raw)
	}
	w.wantUnchanged(t, "after the fault", scopes, labels)
	if after := principals(); after != before {
		t.Errorf("principals %d → %d, want none left behind", before, after)
	}
	line := logs.String()
	if !strings.Contains(line, "manage: keyset-provision failed") {
		t.Errorf("no failure line for the fault: %q", line)
	}
	if hex64 := regexp.MustCompile(`[0-9a-f]{64}`).FindString(line); hex64 != "" {
		t.Errorf("the log carries a 64-hex token (key material?): %q", line)
	}

	if _, err := w.pool.Exec(ctx, `DROP TRIGGER c3_refuse_second ON context_api_keys`); err != nil {
		t.Fatal(err)
	}
	w.provision(t, w.owner, []string{"fa", "fb"},
		c3Key("c3-fault-a", "fa", nil, nil, "required"),
		c3Key("c3-fault-b", "fb", []string{"fa"}, nil, "required")).must(t, "control: the same set without the fault")
}

// TestC3AuditNamesTheCallerAndNoKeyMaterial: each key of a set writes one
// audit row 'create' and each replaced key one 'revoke', attributed to the
// calling key over the API; no audit row carries a plaintext or a key hash.
func TestC3AuditNamesTheCallerAndNoKeyMaterial(t *testing.T) {
	w := c3Setup(t)
	ctx := context.Background()
	ownerID, _ := w.whoami(t, w.owner)["api_key_id"].(string)
	r := w.provision(t, w.owner, []string{"members"}, c3Key("c3-audit", "members", nil, nil, "required")).must(t, "first provision")
	_, ids1, plains1 := c3KeysOf(r)
	k := c3Key("c3-audit", "members", nil, nil, "required")
	k["replace_label"] = true
	r = w.provision(t, w.owner, nil, k, c3Key("c3-audit-2", "members", nil, nil, "optional")).must(t, "second provision")
	_, ids2, plains2 := c3KeysOf(r)

	type row struct{ key, action, via, actor string }
	want := []row{
		{ids1["c3-audit"], "create", "api", ownerID},
		{ids1["c3-audit"], "revoke", "api", ownerID},
		{ids2["c3-audit"], "create", "api", ownerID},
		{ids2["c3-audit-2"], "create", "api", ownerID},
	}
	for _, wr := range want {
		var n int
		if err := w.pool.QueryRow(ctx, `SELECT count(*) FROM context_settings_audit
			  WHERE entity_type = 'api_key' AND entity_key = $1 AND action = $2
			    AND metadata->>'via' = $3 AND api_key_id = $4::uuid`, wr.key, wr.action, wr.via, wr.actor).Scan(&n); err != nil || n != 1 {
			t.Errorf("audit %s of %s by %s via %s: %d row(s) (err %v), want 1", wr.action, wr.key, wr.actor, wr.via, n, err)
		}
	}
	var dump string
	if err := w.pool.QueryRow(ctx, `SELECT coalesce(string_agg(a::text, E'\n'), '') FROM context_settings_audit a WHERE entity_type = 'api_key'`).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	for _, plains := range []map[string]string{plains1, plains2} {
		for l, p := range plains {
			h := sha256.Sum256([]byte(p))
			if strings.Contains(dump, p) || strings.Contains(dump, hex.EncodeToString(h[:])) {
				t.Errorf("the audit trail carries the plaintext or the hash of %s", l)
			}
		}
	}
}

// TestC3MalformedSetsCreateNothing: what the call gets wrong is a 400 before
// anything is written — the caller's typo of replace_label above all, which
// would otherwise leave the old key active beside the new one.
func TestC3MalformedSetsCreateNothing(t *testing.T) {
	w := c3Setup(t)
	scopes, labels := w.state(t)
	long := strings.Repeat("l", 101)
	typo := c3Key("c3-typo", "members", nil, nil, "required")
	typo["replace-label"] = true
	for _, tc := range []struct {
		what string
		data map[string]any
	}{
		{"unknown key field", map[string]any{"scopes": []string{"members"}, "keys": []any{typo}}},
		{"unknown data field", map[string]any{"scope": []string{"members"}}},
		{"nothing to provision", map[string]any{"scopes": []string{}, "keys": []any{}}},
		{"no label", map[string]any{"scopes": []string{"members"}, "keys": []any{c3Key("", "members", nil, nil, "required")}}},
		{"label over 100 characters", map[string]any{"scopes": []string{"members"}, "keys": []any{c3Key(long, "members", nil, nil, "required")}}},
		{"label named twice", map[string]any{"scopes": []string{"members"}, "keys": []any{c3Key("c3-twice", "members", nil, nil, "required"), c3Key("c3-twice", "members", nil, nil, "required")}}},
		{"no home scope", map[string]any{"scopes": []string{"members"}, "keys": []any{c3Key("c3-nohome", "", nil, nil, "required")}}},
		{"scope named twice", map[string]any{"scopes": []string{"members", "members"}}},
		{"full name in scopes", map[string]any{"scopes": []string{"c3t:members"}}},
		{"bad scope name", map[string]any{"scopes": []string{"Members_1"}}},
		{"bad key scope name", map[string]any{"scopes": []string{"members"}, "keys": []any{c3Key("c3-bad", "Members_1", nil, nil, "required")}}},
		{"reserved key scope", map[string]any{"scopes": []string{"members"}, "keys": []any{c3Key("c3-reserved", "members", []string{"_global"}, nil, "required")}}},
		{"scope_narrowing value", map[string]any{"scopes": []string{"members"}, "keys": []any{c3Key("c3-sometimes", "members", nil, nil, "sometimes")}}},
	} {
		r := w.manage(t, w.owner, map[string]any{"action": "keyset-provision", "data": tc.data})
		if r.status != http.StatusBadRequest {
			t.Errorf("%s: HTTP %d %s, want 400", tc.what, r.status, r.raw)
		}
		w.wantUnchanged(t, tc.what, scopes, labels)
	}
	// A top-level id is no target tenant here (scope-create reads it as one
	// for a server-admin; this action takes data.tenant_id only): refused
	// rather than provisioning into the caller's own tenant unasked.
	for _, key := range []string{w.owner, c3AdminKey} {
		body := map[string]any{"action": "keyset-provision", "id": w.tenantID, "data": map[string]any{"scopes": []string{"members"}}}
		if r := w.manage(t, key, body); r.status != http.StatusBadRequest {
			t.Errorf("a top-level id: HTTP %d %s, want 400", r.status, r.raw)
		}
	}
	w.wantUnchanged(t, "after the top-level id", scopes, labels)
	w.provision(t, w.owner, []string{"members"}, c3Key(strings.Repeat("l", 100), "members", nil, nil, "required")).must(t, "control: a label of 100 characters")
}

// TestC3ScopeNarrowingDefaultsToRequired: the action exists for the keys of
// restricted groups (design §7.3 C-3: keys "with required and label"), so a
// key whose scope_narrowing the call leaves out — absent or empty — is minted
// required: unnarrowed it answers nothing but whoami. optional is minted only
// when the call names it; api-key-create keeps optional as its default.
func TestC3ScopeNarrowingDefaultsToRequired(t *testing.T) {
	w := c3Setup(t)
	absent := c3Key("c3-default-absent", "members", nil, nil, "")
	delete(absent, "scope_narrowing")
	empty := c3Key("c3-default-empty", "members", nil, nil, "")
	named := c3Key("c3-default-optional", "members", nil, nil, "optional")
	r := w.provision(t, w.owner, []string{"members"}, absent, empty, named).must(t, "keyset-provision")
	answered := map[string]any{}
	list, _ := r.body["keys"].([]any)
	for _, e := range list {
		m, _ := e.(map[string]any)
		l, _ := m["label"].(string)
		answered[l] = m["scope_narrowing"]
	}
	_, _, plains := c3KeysOf(r)
	for label, want := range map[string]string{"c3-default-absent": "required", "c3-default-empty": "required", "c3-default-optional": "optional"} {
		if answered[label] != want {
			t.Errorf("%s: the answer says scope_narrowing %v, want %s", label, answered[label], want)
		}
		if b := w.whoami(t, plains[label]); b["scope_narrowing"] != want {
			t.Errorf("%s: whoami scope_narrowing %v, want %s", label, b["scope_narrowing"], want)
		}
		q := w.do(t, http.MethodPost, "/api/query", plains[label], map[string]any{"query": "c3 default narrowing"})
		refused := q.status == http.StatusForbidden && q.body["code"] == "scope_narrowing_required"
		if refused != (want == "required") {
			t.Errorf("%s: an unnarrowed /api/query answers HTTP %d %s, want refused=%v (scope_narrowing_required)", label, q.status, q.raw, want == "required")
		}
	}
}

// TestC3UnknownScopeIsRefusedLikeAForeignOne: a key that names a scope no
// tenant holds — another prefix, or the tenant's own prefix the set does not
// create — is refused with the answer a foreign scope gets: such a key would
// read the scope the moment someone registers it, and the two answers alike
// tell nobody whether a name is taken.
func TestC3UnknownScopeIsRefusedLikeAForeignOne(t *testing.T) {
	w := c3Setup(t)
	r := w.manage(t, c3AdminKey, map[string]any{"action": "tenant-create", "data": map[string]any{"slug": "c3z", "display_name": "C3 other"}}).must(t, "second tenant")
	foreign, _ := r.body["scope"].(string)
	scopes, labels := w.state(t)
	answers := map[string]string{}
	for _, name := range []string{foreign, "c3nobody:main", "c3t:ghost"} {
		r := w.provision(t, w.owner, []string{"members"}, c3Key("c3-unknown", "members", []string{name}, nil, "required"))
		if r.status != http.StatusForbidden {
			t.Errorf("a key naming %s: HTTP %d %s, want 403", name, r.status, r.raw)
		}
		e, _ := r.body["error"].(string)
		answers[name] = strings.TrimSuffix(e, name)
		w.wantUnchanged(t, name, scopes, labels)
	}
	if answers[foreign] == "" || answers[foreign] != answers["c3nobody:main"] || answers[foreign] != answers["c3t:ghost"] {
		t.Errorf("the answers differ between a foreign and an unknown scope: %q", answers)
	}
	w.provision(t, w.owner, []string{"members", "ghost"}, c3Key("c3-unknown", "members", []string{"c3t:ghost"}, nil, "required")).must(t, "control: the set creates the scope it names")
}

// TestC3DefaultTenantKeysGetNoImplicitShared: in the default tenant,
// api-key-create gives a key without allowed_scopes the 'shared' scope
// (R-LEAK5). A set's key gets exactly the scopes the call names — a group key
// of the operator's own tenant reads no shared layer it was not given.
func TestC3DefaultTenantKeysGetNoImplicitShared(t *testing.T) {
	w := c3Setup(t)
	r := w.provision(t, c3AdminKey, []string{"c3grp"}, c3Key("c3-default-group", "c3grp", nil, nil, "required")).must(t, "server-admin set in the default tenant")
	_, _, plains := c3KeysOf(r)
	b := w.whoami(t, plains["c3-default-group"])
	if rs := fmt.Sprint(b["read_scopes"]); rs != "[default:c3grp]" {
		t.Errorf("the set's key reads %s, want [default:c3grp] alone", rs)
	}
}

// TestC3IsNeverANarrowedAction: a narrowed request is never an
// administration request (C-1) — keyset-provision under a narrowing is a 403
// and creates nothing; the same caller unnarrowed is the control.
func TestC3IsNeverANarrowedAction(t *testing.T) {
	w := c3Setup(t)
	scopes, labels := w.state(t)
	body := map[string]any{"action": "keyset-provision", "data": map[string]any{"scopes": []string{"members"}, "keys": []any{c3Key("c3-narrowed", "members", nil, nil, "required")}}}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(raw))
	req.Header.Set("X-Context-Key", w.owner)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Context-Read-Scopes", "c3t:main")
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("narrowed keyset-provision: HTTP %d %s, want 403", rec.Code, rec.Body.String())
	}
	w.wantUnchanged(t, "after the narrowed call", scopes, labels)
	w.manage(t, w.owner, body).must(t, "control: the same call unnarrowed")
}

// TestC3OffboardingTenantTakesNoSet: a tenant whose delete has begun takes no
// scope and no key (issue #555's rule of scope-create), also from a
// server-admin naming it.
func TestC3OffboardingTenantTakesNoSet(t *testing.T) {
	w := c3Setup(t)
	scopes, labels := w.state(t)
	if _, err := w.pool.Exec(context.Background(), `UPDATE context_tenants SET status = 'offboarding' WHERE id = $1::uuid`, w.tenantID); err != nil {
		t.Fatal(err)
	}
	data := map[string]any{"tenant_id": w.tenantID, "scopes": []string{"members"}, "keys": []any{c3Key("c3-late", "members", nil, nil, "required")}}
	if r := w.manage(t, c3AdminKey, map[string]any{"action": "keyset-provision", "data": data}); r.status != http.StatusConflict {
		t.Errorf("offboarding tenant: HTTP %d %s, want 409", r.status, r.raw)
	}
	w.wantUnchanged(t, "after the offboarding refusal", scopes, labels)
	if _, err := w.pool.Exec(context.Background(), `UPDATE context_tenants SET status = 'active' WHERE id = $1::uuid`, w.tenantID); err != nil {
		t.Fatal(err)
	}
	w.manage(t, c3AdminKey, map[string]any{"action": "keyset-provision", "data": data}).must(t, "control: the tenant active again")
}
