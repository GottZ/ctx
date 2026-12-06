//go:build integration && s1red_c3

// Achse 02, cluster C-3 (design2/02-ctx-checkpoint.md §3.5 C-3, §7.3, BP-26):
// the manage action keyset-provision creates, for a tenant-admin in its own
// tenant, the missing scopes and then the keys of one set in ONE transaction
// under the tenant row's lock, with the checks of scope-create and
// api-key-create (name rules, max_scopes, max_keys, write_scopes ⊆
// allowed ∪ {home}), at most 64 scopes and 64 keys per call, each key its own
// principal; replace_label deactivates the active keys of the same label in
// the same transaction. Written in S1, where the action does not exist; the
// second build tag keeps the file out of every gate until C-3 lands. To
// enable, shorten the constraint line to `//go:build integration`. The
// required keys need C-2 (integration order C-1, C-2, C-4, C-3).
//
// Wire form fixed by these tests (S1 contract, design §3.5 plus the lead's
// reading where the design is silent):
//
//	request:  {"action":"keyset-provision","data":{"scopes":[<name>…],
//	           "keys":[{"label","home_scope","allowed_scopes","write_scopes",
//	           "scope_narrowing","replace_label"}…]}}
//	          names in "scopes" are bare scope names (scope-create's rule);
//	          a key's scopes are bare names (the tenant's "<slug>:" is put in
//	          front) or full scope names, which must be the tenant's own (403).
//	answer:   {"success":true,"scopes":[{"scope":"<slug>:<name>","created":bool}…],
//	           "keys":[{"id","label","home_scope","allowed_scopes","write_scopes",
//	           "scope_narrowing","api_key"}…]} — both in request order, the
//	          plaintext (api_key) only here.
//
// Every refusal test ends with a valid call of the same caller (its control):
// on a tree without the action the refusals would pass for the wrong reason
// (an unknown action is a 400 that creates nothing too).
//
//	go test -tags=integration,s1red_c3 -p 1 -count=1 -run '^TestC3' ./cmd/ctxd/
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// c3AdminKey is the bootstrap server-admin key (default tenant, owner).
const c3AdminKey = "c3a0c3a0c3a0c3a0c3a0c3a0c3a0c3a0c3a0c3a0c3a0c3a0c3a0c3a0c3a0c3a0"

type c3Resp struct {
	status int
	body   map[string]any
	raw    string
}

// c3World: tenant c3t with its owner key; the server-admin key.
type c3World struct {
	pool     *pgxpool.Pool
	router   http.Handler
	owner    string // owner key of c3t
	tenantID string // id of c3t
}

func c3Setup(t *testing.T) *c3World {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	applyEnv(t, map[string]string{})
	cc, issues := loadFromEnv()
	if config.HasErrors(issues) {
		t.Fatalf("env fixture invalid: %v", issues)
	}
	cfgStore := config.NewStore(cc)
	backendPool := backends.NewPool(pool, nil)
	scheduler := events.NewScheduler(pool, cfgStore, backendPool, events.StartupConfig{})
	projectHub := events.NewProjectHub(ctx, pool, cfgStore)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	scheduler.SetDispatcher(d)
	if created, _, err := store.BootstrapAdminKey(ctx, pool, c3AdminKey, "c3-admin"); err != nil || !created {
		t.Fatalf("bootstrap admin key: created=%v err=%v", created, err)
	}
	w := &c3World{pool: pool, router: NewRouter(ctx, pool, cfgStore, scheduler, backendPool, blocktype.NewRegistry(), projectHub, d)}
	r := w.manage(t, c3AdminKey, map[string]any{"action": "tenant-create", "data": map[string]any{"slug": "c3t", "display_name": "C3"}}).must(t, "tenant-create")
	w.owner, _ = r.body["owner_key"].(string)
	tn, _ := r.body["tenant"].(map[string]any)
	w.tenantID, _ = tn["id"].(string)
	if w.owner == "" || w.tenantID == "" {
		t.Fatalf("fixture tenant-create: %s", r.raw)
	}
	return w
}

func (w *c3World) do(t *testing.T, method, path, key string, body any) c3Resp {
	t.Helper()
	var rd io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("X-Context-Key", key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return c3Resp{status: rec.Code, body: out, raw: rec.Body.String()}
}

func (w *c3World) manage(t *testing.T, key string, body map[string]any) c3Resp {
	t.Helper()
	return w.do(t, http.MethodPost, "/api/manage", key, body)
}

func (r c3Resp) must(t *testing.T, what string) c3Resp {
	t.Helper()
	if r.status != http.StatusOK || r.body["success"] != true {
		t.Fatalf("%s: HTTP %d %s", what, r.status, r.raw)
	}
	return r
}

// provision posts one keyset-provision as key.
func (w *c3World) provision(t *testing.T, key string, scopes []string, keys ...map[string]any) c3Resp {
	t.Helper()
	if scopes == nil {
		scopes = []string{}
	}
	return w.manage(t, key, map[string]any{"action": "keyset-provision", "data": map[string]any{"scopes": scopes, "keys": keys}})
}

// c3Key is one key spec.
func c3Key(label, home string, allowed, write []string, narrowing string) map[string]any {
	if allowed == nil {
		allowed = []string{}
	}
	if write == nil {
		write = []string{}
	}
	return map[string]any{"label": label, "home_scope": home, "allowed_scopes": allowed, "write_scopes": write, "scope_narrowing": narrowing}
}

// state is the tenant's scopes and active key labels, sorted.
func (w *c3World) state(t *testing.T) (scopes, labels []string) {
	t.Helper()
	ctx := context.Background()
	rows, err := w.pool.Query(ctx, `SELECT scope FROM context_tenant_scopes WHERE tenant_id = $1::uuid ORDER BY scope`, w.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		scopes = append(scopes, s)
	}
	rows.Close()
	rows, err = w.pool.Query(ctx, `SELECT label FROM context_api_keys WHERE tenant_id = $1::uuid AND active ORDER BY label`, w.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		labels = append(labels, s)
	}
	rows.Close()
	return scopes, labels
}

// wantUnchanged fails unless the tenant's scopes and active keys are exactly
// the ones before.
func (w *c3World) wantUnchanged(t *testing.T, what string, scopes, labels []string) {
	t.Helper()
	s, l := w.state(t)
	if !slices.Equal(s, scopes) || !slices.Equal(l, labels) {
		t.Errorf("%s: scopes %v keys %v, want unchanged %v %v (nothing created)", what, s, l, scopes, labels)
	}
}

// keysOf reads the answer's keys: label → (id, plaintext).
func c3KeysOf(r c3Resp) (labels []string, ids, plains map[string]string) {
	ids, plains = map[string]string{}, map[string]string{}
	list, _ := r.body["keys"].([]any)
	for _, e := range list {
		m, _ := e.(map[string]any)
		l, _ := m["label"].(string)
		labels = append(labels, l)
		ids[l], _ = m["id"].(string)
		plains[l], _ = m["api_key"].(string)
	}
	return labels, ids, plains
}

func (w *c3World) whoami(t *testing.T, key string) map[string]any {
	t.Helper()
	r := w.do(t, http.MethodGet, "/api/whoami", key, nil)
	if r.status != http.StatusOK {
		t.Fatalf("whoami: HTTP %d %s", r.status, r.raw)
	}
	return r.body
}

// TestC3KeysetProvisionCreatesScopesAndKeys: missing scopes are created, an
// existing own scope is reused, the keys carry label, scopes and
// scope_narrowing as asked, and their plaintexts appear in this answer only.
func TestC3KeysetProvisionCreatesScopesAndKeys(t *testing.T) {
	w := c3Setup(t)
	w.manage(t, w.owner, map[string]any{"action": "scope-create", "data": map[string]any{"name": "k"}}).must(t, "scope-create k")

	r := w.provision(t, w.owner, []string{"k", "members", "mods"},
		c3Key("hermes:discord:111:members", "members", []string{"k"}, nil, "required"),
		c3Key("hermes:discord:111:mods", "mods", []string{"k", "members"}, nil, "required"))
	r.must(t, "keyset-provision")

	sc, _ := r.body["scopes"].([]any)
	var got []string
	for _, e := range sc {
		m, _ := e.(map[string]any)
		got = append(got, fmt.Sprintf("%v=%v", m["scope"], m["created"]))
	}
	if want := []string{"c3t:k=false", "c3t:members=true", "c3t:mods=true"}; !slices.Equal(got, want) {
		t.Errorf("answer scopes %v, want %v (in request order, k reused)", got, want)
	}
	scopes, _ := w.state(t)
	if want := []string{"c3t:k", "c3t:main", "c3t:members", "c3t:mods"}; !slices.Equal(scopes, want) {
		t.Errorf("tenant scopes %v, want %v", scopes, want)
	}

	labels, ids, plains := c3KeysOf(r)
	if want := []string{"hermes:discord:111:members", "hermes:discord:111:mods"}; !slices.Equal(labels, want) {
		t.Fatalf("answer keys %v, want %v in request order", labels, want)
	}
	for l, wantHome := range map[string]string{"hermes:discord:111:members": "c3t:members", "hermes:discord:111:mods": "c3t:mods"} {
		if plains[l] == "" || ids[l] == "" {
			t.Errorf("%s: no id or plaintext in the answer", l)
			continue
		}
		b := w.whoami(t, plains[l])
		if b["label"] != l || b["home_scope"] != wantHome || b["scope_narrowing"] != "required" || b["role"] != "member" || b["admin"] != false || b["api_key_id"] != ids[l] {
			t.Errorf("%s: whoami label %v home %v scope_narrowing %v role %v admin %v id %v, want %s %s required member false %s",
				l, b["label"], b["home_scope"], b["scope_narrowing"], b["role"], b["admin"], b["api_key_id"], l, wantHome, ids[l])
		}
	}
	b := w.whoami(t, plains["hermes:discord:111:mods"])
	rs, _ := b["read_scopes"].([]any)
	if fmt.Sprint(rs) != "[c3t:mods c3t:k c3t:members]" {
		t.Errorf("mods key reads %v, want [c3t:mods c3t:k c3t:members]", rs)
	}

	// The plaintexts are in no later answer.
	list := w.manage(t, w.owner, map[string]any{"action": "api-key-list"}).must(t, "api-key-list")
	for l, p := range plains {
		if strings.Contains(list.raw, p) {
			t.Errorf("api-key-list carries the plaintext of %s", l)
		}
	}
}

// TestC3QuotaRefusesTheWholeSet: a set that would pass max_scopes after its
// second new scope, or max_keys, is a 429 and creates nothing — not the
// scopes before the limit, not a key.
func TestC3QuotaRefusesTheWholeSet(t *testing.T) {
	w := c3Setup(t)
	w.manage(t, c3AdminKey, map[string]any{"action": "tenant-limit-set", "id": w.tenantID, "data": map[string]any{"max_scopes": 3, "max_keys": 3}}).must(t, "tenant-limit-set")
	scopes, labels := w.state(t)

	r := w.provision(t, w.owner, []string{"a", "b", "c"}, c3Key("c3-q", "a", nil, nil, "required"))
	if r.status != http.StatusTooManyRequests {
		t.Errorf("third new scope over max_scopes 3 (main counts): HTTP %d %s, want 429", r.status, r.raw)
	}
	if r.body["limit"] != float64(3) || r.body["count"] == nil {
		t.Errorf("the 429 names limit %v and count %v, want the limit 3 and the tenant's count", r.body["limit"], r.body["count"])
	}
	w.wantUnchanged(t, "after the scope refusal", scopes, labels)

	r = w.provision(t, w.owner, []string{"a"}, c3Key("c3-q1", "a", nil, nil, "required"), c3Key("c3-q2", "a", nil, nil, "required"), c3Key("c3-q3", "a", nil, nil, "required"))
	if r.status != http.StatusTooManyRequests {
		t.Errorf("three keys over max_keys 3 (the owner key counts): HTTP %d %s, want 429", r.status, r.raw)
	}
	w.wantUnchanged(t, "after the key refusal", scopes, labels)

	w.provision(t, w.owner, []string{"a", "b"}, c3Key("c3-q1", "a", nil, nil, "required"), c3Key("c3-q2", "b", nil, nil, "required")).must(t, "control: within both limits")
}

// TestC3MemberIsRefused: keyset-provision is a tenant-admin action.
func TestC3MemberIsRefused(t *testing.T) {
	w := c3Setup(t)
	r := w.manage(t, w.owner, map[string]any{"action": "api-key-create", "data": map[string]any{"label": "c3-member", "home_scope": "c3t:main"}}).must(t, "member key")
	member, _ := r.body["api_key"].(string)
	scopes, labels := w.state(t)
	if r := w.provision(t, member, []string{"members"}, c3Key("c3-by-member", "members", nil, nil, "required")); r.status != http.StatusForbidden {
		t.Errorf("member: HTTP %d %s, want 403", r.status, r.raw)
	}
	w.wantUnchanged(t, "after the member's call", scopes, labels)
	w.provision(t, w.owner, []string{"members"}, c3Key("c3-by-owner", "members", nil, nil, "required")).must(t, "control: the owner")
}

// TestC3ForeignScopeIsRefused: a key that names another tenant's scope is a
// 403, and nothing of the set is created.
func TestC3ForeignScopeIsRefused(t *testing.T) {
	w := c3Setup(t)
	r := w.manage(t, c3AdminKey, map[string]any{"action": "tenant-create", "data": map[string]any{"slug": "c3u", "display_name": "C3 other"}}).must(t, "second tenant")
	foreign, _ := r.body["scope"].(string)
	scopes, labels := w.state(t)
	for _, k := range []map[string]any{
		c3Key("c3-foreign-read", "members", []string{foreign}, nil, "required"),
		c3Key("c3-foreign-home", foreign, nil, nil, "required"),
	} {
		if r := w.provision(t, w.owner, []string{"members"}, k); r.status != http.StatusForbidden {
			t.Errorf("%s: HTTP %d %s, want 403", k["label"], r.status, r.raw)
		}
		w.wantUnchanged(t, fmt.Sprint(k["label"]), scopes, labels)
	}
	w.provision(t, w.owner, []string{"members"}, c3Key("c3-own", "members", []string{"c3t:main"}, nil, "required")).must(t, "control: own scopes, bare and full")
}

// TestC3WriteScopesOutsideTheReadSetAreRefused: write_scopes ⊄ allowed ∪
// {home} is a 400, and nothing is created.
func TestC3WriteScopesOutsideTheReadSetAreRefused(t *testing.T) {
	w := c3Setup(t)
	scopes, labels := w.state(t)
	r := w.provision(t, w.owner, []string{"k", "members", "mods"},
		c3Key("c3-ok", "members", []string{"k"}, nil, "required"),
		c3Key("c3-blind", "members", []string{"k"}, []string{"mods"}, "required"))
	if e, _ := r.body["error"].(string); r.status != http.StatusBadRequest || !strings.Contains(e, "write_scope") {
		t.Errorf("write scope outside the read set: HTTP %d %s, want 400 naming the write_scope", r.status, r.raw)
	}
	w.wantUnchanged(t, "after the refusal", scopes, labels)
	w.provision(t, w.owner, []string{"k", "members"}, c3Key("c3-ok", "members", []string{"k"}, []string{"k"}, "required")).must(t, "control: write scope inside the read set")
}

// TestC3SizeOfASetIsCapped: 65 keys or 65 scopes in one call are a 400 before
// anything is created, also when the tenant's limits would allow them; 64
// keys pass.
func TestC3SizeOfASetIsCapped(t *testing.T) {
	w := c3Setup(t)
	w.manage(t, c3AdminKey, map[string]any{"action": "tenant-limit-set", "id": w.tenantID, "data": map[string]any{"max_scopes": 1000, "max_keys": 1000}}).must(t, "tenant-limit-set")
	scopes, labels := w.state(t)
	keys := func(n int) []map[string]any {
		out := make([]map[string]any, n)
		for i := range out {
			out[i] = c3Key(fmt.Sprintf("c3-many-%02d", i), "many", nil, nil, "required")
		}
		return out
	}
	if r := w.provision(t, w.owner, []string{"many"}, keys(65)...); r.status != http.StatusBadRequest || !strings.Contains(r.raw, "64") {
		t.Errorf("65 keys: HTTP %d %s, want 400 naming the cap 64", r.status, r.raw)
	}
	w.wantUnchanged(t, "after 65 keys", scopes, labels)
	names := make([]string, 65)
	for i := range names {
		names[i] = fmt.Sprintf("s%02d", i)
	}
	if r := w.provision(t, w.owner, names, c3Key("c3-many-scopes", "s00", nil, nil, "required")); r.status != http.StatusBadRequest || !strings.Contains(r.raw, "64") {
		t.Errorf("65 scopes: HTTP %d %s, want 400 naming the cap 64", r.status, r.raw)
	}
	w.wantUnchanged(t, "after 65 scopes", scopes, labels)
	r := w.provision(t, w.owner, []string{"many"}, keys(64)...).must(t, "control: 64 keys")
	if l, _, _ := c3KeysOf(r); len(l) != 64 {
		t.Errorf("64 keys asked, %d answered", len(l))
	}
}

// TestC3ReplaceLabelDeactivatesThePreviousKey: replace_label deactivates the
// active keys of the tenant with the same label, in the same call, so a
// repeated provision leaves one active key per label.
func TestC3ReplaceLabelDeactivatesThePreviousKey(t *testing.T) {
	w := c3Setup(t)
	const label = "hermes:discord:222:members"

	// The same label in another tenant: labels are predictable, so the
	// replacement must stay inside the caller's tenant.
	r := w.manage(t, c3AdminKey, map[string]any{"action": "tenant-create", "data": map[string]any{"slug": "c3v", "display_name": "C3 same label"}}).must(t, "second tenant")
	otherOwner, _ := r.body["owner_key"].(string)
	r = w.provision(t, otherOwner, []string{"members"}, c3Key(label, "members", nil, nil, "required")).must(t, "the other tenant's key")
	_, _, other := c3KeysOf(r)

	r = w.provision(t, w.owner, []string{"members"}, c3Key(label, "members", nil, nil, "required")).must(t, "first provision")
	_, _, first := c3KeysOf(r)
	// At the key limit (owner key and the first key): the replacement does not
	// count the key it deactivates.
	w.manage(t, c3AdminKey, map[string]any{"action": "tenant-limit-set", "id": w.tenantID, "data": map[string]any{"max_scopes": 25, "max_keys": 2}}).must(t, "tenant-limit-set")
	k := c3Key(label, "members", nil, nil, "required")
	k["replace_label"] = true
	r = w.provision(t, w.owner, []string{"members"}, k).must(t, "second provision with replace_label, at max_keys")
	_, _, second := c3KeysOf(r)
	if s := w.do(t, http.MethodGet, "/api/whoami", first[label], nil); s.status != http.StatusUnauthorized {
		t.Errorf("the replaced key still authenticates: HTTP %d", s.status)
	}
	if s := w.do(t, http.MethodGet, "/api/whoami", second[label], nil); s.status != http.StatusOK {
		t.Errorf("the new key does not authenticate: HTTP %d %s", s.status, s.raw)
	}
	if s := w.do(t, http.MethodGet, "/api/whoami", other[label], nil); s.status != http.StatusOK {
		t.Errorf("the other tenant's key with the same label was deactivated: HTTP %d %s", s.status, s.raw)
	}
	var n int
	if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_api_keys WHERE label = $1 AND active AND tenant_id = $2::uuid`, label, w.tenantID).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d active key(s) with the label in the tenant (err %v), want 1", n, err)
	}
}

// TestC3TenantIDIsServerAdminOnly: like api-key-create, only a server-admin
// may name tenant_id; a tenant-admin naming another tenant is a 403 and
// nothing is created in either tenant.
func TestC3TenantIDIsServerAdminOnly(t *testing.T) {
	w := c3Setup(t)
	r := w.manage(t, c3AdminKey, map[string]any{"action": "tenant-create", "data": map[string]any{"slug": "c3w", "display_name": "C3 target"}}).must(t, "target tenant")
	tn, _ := r.body["tenant"].(map[string]any)
	target, _ := tn["id"].(string)
	scopes, labels := w.state(t)
	data := map[string]any{"tenant_id": target, "scopes": []string{"members"}, "keys": []map[string]any{c3Key("c3-cross", "members", nil, nil, "required")}}

	r = w.manage(t, w.owner, map[string]any{"action": "keyset-provision", "data": data})
	if r.status != http.StatusForbidden {
		t.Errorf("tenant-admin naming another tenant: HTTP %d %s, want 403", r.status, r.raw)
	}
	w.wantUnchanged(t, "the caller's tenant", scopes, labels)
	var n int
	if err := w.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM context_api_keys WHERE label = 'c3-cross') + (SELECT count(*) FROM context_tenant_scopes WHERE scope = 'c3w:members')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("the refused call created %d key(s) or scope(s) (err %v)", n, err)
	}

	r = w.manage(t, c3AdminKey, map[string]any{"action": "keyset-provision", "data": data}).must(t, "server-admin naming the tenant")
	_, _, plains := c3KeysOf(r)
	if b := w.whoami(t, plains["c3-cross"]); b["tenant_slug"] != "c3w" || b["home_scope"] != "c3w:members" {
		t.Errorf("server-admin provision: key in tenant %v home %v, want c3w c3w:members", b["tenant_slug"], b["home_scope"])
	}
	w.wantUnchanged(t, "the caller's tenant after the server-admin call", scopes, labels)
}

// TestC3EveryKeyIsItsOwnPrincipal (BP-26): the keys of one set never share a
// principal — signed in with one of them, /api/session/keys lists that one
// key and no other, so a leaked key cannot select its way to the others.
func TestC3EveryKeyIsItsOwnPrincipal(t *testing.T) {
	w := c3Setup(t)
	r := w.provision(t, w.owner, []string{"a", "b"},
		c3Key("c3-p-a", "a", nil, nil, "optional"),
		c3Key("c3-p-b", "b", nil, nil, "optional"),
		c3Key("c3-p-c", "b", []string{"a"}, nil, "required")).must(t, "keyset-provision")
	_, ids, plains := c3KeysOf(r)
	principals := map[string]string{}
	for l, p := range plains {
		b := w.whoami(t, p)
		pid, _ := b["principal_id"].(string)
		if pid == "" {
			t.Errorf("%s: no principal_id", l)
		}
		if other, dup := principals[pid]; dup {
			t.Errorf("%s and %s share the principal %s", l, other, pid)
		}
		principals[pid] = l
	}
	if ob := w.whoami(t, w.owner); principals[fmt.Sprint(ob["principal_id"])] != "" {
		t.Errorf("a provisioned key shares the owner's principal")
	}
	for _, l := range []string{"c3-p-a", "c3-p-b"} {
		s := w.do(t, http.MethodGet, "/api/session/keys", plains[l], nil)
		if s.status != http.StatusOK {
			t.Errorf("%s: session keys: HTTP %d %s", l, s.status, s.raw)
			continue
		}
		list, _ := s.body["keys"].([]any)
		if len(list) != 1 {
			t.Errorf("%s: /api/session/keys lists %d key(s), want exactly its own (%s)", l, len(list), s.raw)
			continue
		}
		if m, _ := list[0].(map[string]any); m["api_key_id"] != ids[l] {
			t.Errorf("%s: /api/session/keys lists %v, want %s", l, m["api_key_id"], ids[l])
		}
	}
}
