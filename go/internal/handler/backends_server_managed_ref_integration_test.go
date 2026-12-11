//go:build integration

package handler

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/forge"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// smrSink is the local server every capability probe of the test dials: it
// records the path and the Authorization header of each request and answers
// the engine probe like an SGLang server would.
type smrSink struct {
	mu   sync.Mutex
	hits []smrHit
}

type smrHit struct{ host, path, auth string }

func (s *smrSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.hits = append(s.hits, smrHit{host: r.Host, path: r.URL.Path, auth: r.Header.Get("Authorization")})
	s.mu.Unlock()
	if r.URL.Path == "/get_model_info" {
		_, _ = w.Write([]byte(`{"has_image_understanding":false}`))
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

// take returns the requests for host since the last take and forgets them.
func (s *smrSink) take(host string) []smrHit {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []smrHit
	rest := s.hits[:0]
	for _, h := range s.hits {
		if h.host == host {
			out = append(out, h)
		} else {
			rest = append(rest, h)
		}
	}
	s.hits = rest
	return out
}

// TestAServerManagedSecretIsNoReference: ctx writes some secrets under names
// of its own and reads them itself — a project's forge token
// (forge.token.<project id>) and its webhook key (webhook.github.<project
// id>) in the project's scope, an OAuth provider's client secret
// (oauth_provider.<slug>.client_secret) in _global. A key whose home scope is
// a project's scope (every project-provision owner key) could name the
// project's forge token or webhook key as the api_key_ref of a backend row
// whose base_url it chose, and the pool sent the secret there as a bearer
// header on the row's first probe; /api/secrets overwrote and deleted those
// names. Every door at which a caller names a secret now refuses a name in
// those name spaces, the resolvers of caller-chosen references never open
// one, and the server's own paths keep working.
func TestAServerManagedSecretIsNoReference(t *testing.T) {
	for _, v := range config.EnvVars() {
		t.Setenv(v, "")
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	t.Setenv(settings.EnvDisable, "")
	t.Setenv(sealbox.EnvKey, hex.EncodeToString([]byte(strings.Repeat("m", 32))))
	t.Setenv(sealbox.EnvKeyPrev, "")
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	envCfg, issues := config.FromEnv()
	issues = append(issues, config.Validate(envCfg)...)
	if config.HasErrors(issues) {
		t.Fatalf("env fixture invalid: %v", issues)
	}
	cfgStore := config.NewStore(envCfg)
	if err := settings.Reload(ctx, pool, cfgStore); err != nil {
		t.Fatalf("settings reload: %v", err)
	}
	bp := backends.NewPool(pool, settings.BackendSecretResolver(pool))
	h := NewManageHandler(pool, cfgStore, nil, bp, nil,
		func(ctx context.Context) error { return settings.Reload(ctx, pool, cfgStore) }, nil, nil)
	h.SetForgeController(forge.NewSyncManager(pool,
		func(context.Context, string) (string, bool, error) { return "active", true, nil },
		func(context.Context, string) (bool, string) { return true, "" }))
	secH := NewSecretsHandler(pool, cfgStore)
	whH := NewWebhookSecretHandler(pool)
	box, err := sealbox.FromEnv()
	if err != nil {
		t.Fatalf("sealbox: %v", err)
	}

	sink := &smrSink{}
	srv := httptest.NewServer(sink)
	defer srv.Close()
	restore := backends.SetCapabilityTransportForTest(&http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		},
	})
	defer restore()

	route := func(ar *auth.AuthResult, method, path string, body any, mount func(chi.Router)) (int, string) {
		t.Helper()
		r := chi.NewRouter()
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), authResultKey, ar)))
			})
		})
		mount(r)
		b, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(b)))
		return rec.Code, rec.Body.String()
	}
	secrets := func(r chi.Router) { MountSecrets(r, secH) }
	webhook := func(r chi.Router) { MountProjectWebhookSecret(r, whH) }

	// The server-admin provisions a project with a forge token and creates its
	// webhook key, both over their production paths; the owner key the
	// provision mints has the project's scope as its home scope.
	const pat = "pat-the-server-admin-set"
	sa, _ := kaServerAdmin(ctx, t, pool)
	st, resp := kaManage(t, h, sa, "smr-prov", map[string]any{"action": "project-provision", "data": map[string]any{
		"identity": "manual:smr", "slug": "smr",
		"forge": map[string]any{"kind": "github", "owner": "o", "repo": "r", "api_base": "https://ghe.example.com/api/v3"},
		"token": pat,
	}})
	if st != http.StatusOK || resp["token_set"] != true {
		t.Fatalf("provision: %d %v", st, resp)
	}
	scope, _ := resp["scope"].(string)
	pid, _ := resp["repo_id"].(string)
	ownerPlain, _ := resp["owner_key"].(string)
	owner, err := auth.Authenticate(ctx, pool, ownerPlain)
	if err != nil || owner == nil || owner.HomeScope != scope {
		t.Fatalf("owner key: %+v %v (want home scope %s)", owner, err, scope)
	}
	if code, body := route(sa, http.MethodPost, "/api/project/"+pid+"/webhook-secret", nil, webhook); code != http.StatusOK {
		t.Fatalf("webhook-secret create: %d %s", code, body)
	}
	// The names are spelled out: the test pins them, not the constants.
	forgeRef, webhookRef := "forge.token."+pid, "webhook.github."+pid
	refs := []string{forgeRef, webhookRef}
	// Reserved names no secret stands under: every door refuses by the name,
	// before it looks for the secret.
	absent := []string{"forge.token.01a26300-0000-7000-8000-00000000dead", "webhook.github.01a26300-0000-7000-8000-00000000dead"}
	for _, name := range absent {
		if exists, err := store.SecretExists(ctx, pool, name, scope); err != nil || exists {
			t.Fatalf("fixture: %s exists=%v err=%v, want absent", name, exists, err)
		}
	}
	sealed := func(name, sc string) (string, bool) {
		pt, err := store.ResolveSecret(ctx, pool, box, name, sc)
		return string(pt), err == nil
	}
	rowByName := func(name string) (backends.Backend, bool) {
		for _, b := range bp.Snapshot() {
			if b.Name == name {
				return b, true
			}
		}
		return backends.Backend{}, false
	}

	// What the audit executed, kept as the regression: the row is refused, and
	// the probe of the pool sends the project's forge token to nobody.
	t.Run("a backend row naming the project's forge token sends it nowhere", func(t *testing.T) {
		const host = "smr-sink.example.com"
		st, resp := kaManage(t, h, owner, "smr-exec", map[string]any{"action": "backend-create", "data": map[string]any{
			"name": "smr-exec", "base_url": "http://" + host, "roles": []string{"chat"},
			"model_map": map[string]any{"default": "m"}, "api_key_ref": forgeRef,
		}})
		bp.ProbeCapabilities(ctx)
		hits := sink.take(host)
		carrying := 0
		for _, hit := range hits {
			if hit.auth == "Bearer "+pat {
				carrying++
			}
		}
		t.Logf("backend-create by the project's owner key, api_key_ref=forge.token.<project>, base_url http://%s: %d; capability probe: %d request(s) at the sink, %d carrying the project's forge token as Bearer",
			host, st, len(hits), carrying)
		if st != http.StatusUnprocessableEntity {
			t.Errorf("backend-create: %d %v, want 422", st, resp)
		}
		if carrying != 0 {
			t.Errorf("the sink received the project's forge token %d time(s)", carrying)
		}
	})

	t.Run("backend-create and backend-update refuse a server-managed name", func(t *testing.T) {
		for i, ref := range append(append([]string{}, refs...), absent...) {
			st, resp := kaManage(t, h, owner, "smr-create", map[string]any{"action": "backend-create", "data": map[string]any{
				"name": "smr-create-" + string(rune('a'+i)), "base_url": "https://elsewhere.example.com", "roles": []string{"chat"},
				"model_map": map[string]any{"default": "m"}, "api_key_ref": ref,
			}})
			if st != http.StatusUnprocessableEntity || !strings.Contains(smrJSON(resp), "server-managed") {
				t.Errorf("backend-create api_key_ref=%s: %d %v, want 422 naming the server-managed name space", ref, st, resp)
			}
		}
		st, resp := kaManage(t, h, owner, "smr-keyless", map[string]any{"action": "backend-create", "data": map[string]any{
			"name": "smr-keyless", "base_url": "https://elsewhere.example.com", "roles": []string{"chat"},
			"model_map": map[string]any{"default": "m"},
		}})
		if st != http.StatusOK {
			t.Fatalf("keyless row: %d %v", st, resp)
		}
		id := resp["backend"].(map[string]any)["id"]
		for _, ref := range refs {
			if st, resp := kaManage(t, h, owner, "smr-update", map[string]any{"action": "backend-update", "id": id,
				"data": map[string]any{"api_key_ref": ref}}); st != http.StatusUnprocessableEntity {
				t.Errorf("backend-update api_key_ref=%s: %d %v, want 422", ref, st, resp)
			}
		}
		if b, ok := rowByName("smr-keyless"); !ok || b.APIKeyRef != "" || b.APIKey != "" {
			t.Errorf("the keyless row changed: ok=%v ref=%q key set=%v", ok, b.APIKeyRef, b.APIKey != "")
		}
	})

	// The other direction: a name that only looks like a server-managed one
	// is an ordinary secret name — stored, referenced and resolved.
	t.Run("a lookalike name stays an ordinary secret name", func(t *testing.T) {
		for i, name := range []string{"forge.tokens." + pid, "my.forge.token." + pid, "forge.token", "webhook.github", "webhook.gitlab." + pid, "oauth_provider"} {
			value := "own-key-" + name
			if code, body := route(owner, http.MethodPut, "/api/secrets/"+name, map[string]any{"value": value}, secrets); code != http.StatusOK {
				t.Errorf("PUT %s: %d %s, want 200", name, code, body)
				continue
			}
			row := "smr-look-" + string(rune('a'+i))
			st, resp := kaManage(t, h, owner, "smr-look", map[string]any{"action": "backend-create", "data": map[string]any{
				"name": row, "base_url": "https://elsewhere.example.com", "roles": []string{"chat"},
				"model_map": map[string]any{"default": "m"}, "api_key_ref": name,
			}})
			if st != http.StatusOK {
				t.Errorf("backend-create api_key_ref=%s: %d %v, want 200", name, st, resp)
				continue
			}
			if b, ok := rowByName(row); !ok || b.APIKey != value {
				t.Errorf("row %s (api_key_ref=%s) does not carry its own secret after the reload (found=%v)", row, name, ok)
			}
		}
	})

	t.Run("/api/secrets refuses to write or delete a server-managed name", func(t *testing.T) {
		webhookValue, ok := sealed(webhookRef, scope)
		if !ok {
			t.Fatalf("the webhook key is not there")
		}
		for _, ref := range refs {
			if code, body := route(owner, http.MethodPut, "/api/secrets/"+ref, map[string]any{"value": "chosen"}, secrets); code != http.StatusUnprocessableEntity || !strings.Contains(body, "server-managed") {
				t.Errorf("PUT %s by the owner: %d %s, want 422 naming the server-managed name space", ref, code, body)
			}
			if code, body := route(owner, http.MethodDelete, "/api/secrets/"+ref, nil, secrets); code != http.StatusUnprocessableEntity || !strings.Contains(body, "server-managed") {
				t.Errorf("DELETE %s by the owner: %d %s, want 422 naming the server-managed name space", ref, code, body)
			}
		}
		if got, ok := sealed(forgeRef, scope); !ok || got != pat {
			t.Errorf("the forge token changed or is gone (present=%v)", ok)
		}
		if got, ok := sealed(webhookRef, scope); !ok || got != webhookValue {
			t.Errorf("the webhook key changed or is gone (present=%v)", ok)
		}
		for _, name := range absent {
			if code, body := route(owner, http.MethodPut, "/api/secrets/"+name, map[string]any{"value": "chosen"}, secrets); code != http.StatusUnprocessableEntity || !strings.Contains(body, "server-managed") {
				t.Errorf("PUT %s (no such secret) by the owner: %d %s, want 422 naming the server-managed name space", name, code, body)
			}
			if exists, err := store.SecretExists(ctx, pool, name, scope); err != nil || exists {
				t.Errorf("after the refused PUT %s exists=%v err=%v, want no secret", name, exists, err)
			}
		}
		// GET still lists them, metadata only.
		code, body := route(owner, http.MethodGet, "/api/secrets", nil, secrets)
		if code != http.StatusOK || !strings.Contains(body, `"`+forgeRef+`"`) || !strings.Contains(body, `"`+webhookRef+`"`) ||
			strings.Contains(body, pat) || strings.Contains(body, webhookValue) {
			t.Errorf("GET /api/secrets by the owner: %d, want 200 listing both names without a value (body %s)", code, body)
		}
	})

	// The third name space: an OAuth provider's client secret in _global,
	// sealed here with store.PutSecret — the write oauth-provider-create ends
	// in. The server-admin reaches _global, so it is the caller at both doors.
	// No provider of that slug exists, so its rotation (below) does not apply.
	t.Run("an OAuth client secret is refused at the backend door and in /api/secrets", func(t *testing.T) {
		const name, value = "oauth_provider.smr.client_secret", "client-secret-of-smr"
		nonce, ct, err := box.Seal(name, store.GlobalScope, []byte(value))
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := store.PutSecret(ctx, tx, name, store.GlobalScope, nonce, ct, 1, nil)
			return err
		}); err != nil {
			t.Fatalf("put: %v", err)
		}
		st, resp := kaManage(t, h, sa, "smr-oauth", map[string]any{"action": "backend-create", "data": map[string]any{
			"name": "smr-oauth", "base_url": "https://elsewhere.example.com", "roles": []string{"chat"},
			"model_map": map[string]any{"default": "m"}, "api_key_ref": name,
		}})
		if st != http.StatusUnprocessableEntity || !strings.Contains(smrJSON(resp), "server-managed") {
			t.Errorf("backend-create (_global) api_key_ref=%s by the server-admin: %d %v, want 422 naming the server-managed name space", name, st, resp)
		}
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			if code, body := route(sa, method, "/api/secrets/"+name, map[string]any{"value": "chosen"}, secrets); code != http.StatusUnprocessableEntity || !strings.Contains(body, "server-managed") {
				t.Errorf("%s %s by the server-admin: %d %s, want 422 naming the server-managed name space", method, name, code, body)
			}
		}
		if got, ok := sealed(name, store.GlobalScope); !ok || got != value {
			t.Errorf("the client secret changed or is gone (present=%v)", ok)
		}
	})

	// The one write /api/secrets keeps in the server-managed name spaces: the
	// server-admin replaces the client secret of a registered OAuth provider,
	// and the next login sends the new one (the callback opens it per login).
	// Everything else at that name stays refused: a name without a provider
	// or without a sealed secret, any other name under the prefix, DELETE, a
	// tenant-admin's PUT, a member, and a reference.
	t.Run("the server-admin rotates a registered OAuth provider's client secret, and the next login sends it", func(t *testing.T) {
		idp := newMockIdP(t)
		const slug, rotated = "smrsso", "client-secret-after-rotation"
		name := "oauth_provider." + slug + ".client_secret"
		if _, err := store.CreateOAuthProvider(ctx, pool, box, store.CreateOAuthProviderSpec{
			Slug: slug, Type: "oidc", DisplayName: "SMR SSO", Issuer: idp.srv.URL, ClientID: ssoTestClientID,
			ClientSecret: ssoTestSecret, RedirectBase: ssoRedirectBase, SingleTenantIssuer: true,
		}); err != nil {
			t.Fatalf("create provider: %v", err)
		}
		alice := seedIdentity(t, pool, idp.srv.URL, "alice-sub", "")
		_, _ = otSeedTenantKey(t, pool, "smr-sso", "smr-sso-scope", "bb88"+strings.Repeat("ef", 30), alice)
		_, router := newSSOTestHandler(pool, box, 1000)
		login := func() string {
			t.Helper()
			cookieVal, loc := doLogin(t, router, slug, "")
			q := loc.Query()
			idp.nonce = q.Get("nonce")
			idp.lastFormReady.Store(false)
			if rr := doCallback(t, router, slug, cookieVal, "?code="+ssoTestCode+"&state="+q.Get("state")+"&iss="+url.QueryEscape(idp.srv.URL)); rr.Code != http.StatusFound {
				t.Errorf("callback: %d %s, want 302", rr.Code, rr.Body.String())
			}
			if !idp.lastFormReady.Load() {
				t.Fatalf("the login did not reach the token endpoint")
			}
			return idp.lastForm.Get("client_secret")
		}
		if got := login(); got != ssoTestSecret {
			t.Fatalf("first login sent another client secret than the provider's")
		}
		if code, body := route(sa, http.MethodPut, "/api/secrets/"+name, map[string]any{"value": rotated}, secrets); code != http.StatusOK || !strings.Contains(body, `"rotate"`) {
			t.Fatalf("PUT %s by the server-admin: %d %s, want 200 rotate", name, code, body)
		}
		if got := login(); got != rotated {
			t.Errorf("the login after the rotation did not send the new client secret")
		}

		// Seeded straight into the store, as a secret written under such a name
		// before this rule would stand: one under the prefix without the
		// client-secret shape, for a registered slug.
		other := "oauth_provider." + slug
		nonce, ct, err := box.Seal(other, store.GlobalScope, []byte("orphan"))
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := store.PutSecret(ctx, tx, other, store.GlobalScope, nonce, ct, 1, nil)
			return err
		}); err != nil {
			t.Fatalf("put: %v", err)
		}
		// A public client registered over a client secret left from before
		// (registration leaves it), and a confidential provider whose secret
		// is gone (a DELETE through /api/secrets could do that before).
		nonce, ct, err = box.Seal("oauth_provider.smrpub.client_secret", store.GlobalScope, []byte("left-from-before"))
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := store.PutSecret(ctx, tx, "oauth_provider.smrpub.client_secret", store.GlobalScope, nonce, ct, 1, nil)
			return err
		}); err != nil {
			t.Fatalf("put: %v", err)
		}
		if _, err := store.CreateOAuthProvider(ctx, pool, box, store.CreateOAuthProviderSpec{
			Slug: "smrpub", Type: "oidc", DisplayName: "SMR public", Issuer: idp.srv.URL, ClientID: "pub",
			TokenAuth: "none", RedirectBase: ssoRedirectBase, SingleTenantIssuer: true,
		}); err != nil {
			t.Fatalf("create public provider: %v", err)
		}
		if _, err := store.CreateOAuthProvider(ctx, pool, box, store.CreateOAuthProviderSpec{
			Slug: "smrgone", Type: "oidc", DisplayName: "SMR gone", Issuer: idp.srv.URL, ClientID: "gone",
			ClientSecret: "client-secret-of-smrgone", RedirectBase: ssoRedirectBase, SingleTenantIssuer: true,
		}); err != nil {
			t.Fatalf("create provider: %v", err)
		}
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := store.DeleteSecret(ctx, tx, "oauth_provider.smrgone.client_secret", store.GlobalScope, nil)
			return err
		}); err != nil {
			t.Fatalf("delete: %v", err)
		}
		for _, tc := range []struct{ name, why string }{
			{"oauth_provider.nope.client_secret", "no provider, no secret"},
			{"oauth_provider.smr.client_secret", "a secret without a provider"},
			{"oauth_provider.smrpub.client_secret", "a public client's provider over a secret left from before"},
			{"oauth_provider.smrgone.client_secret", "a confidential provider whose secret is gone"},
			{other, "another name under the prefix"},
		} {
			had, _ := store.SecretExists(ctx, pool, tc.name, store.GlobalScope)
			if code, body := route(sa, http.MethodPut, "/api/secrets/"+tc.name, map[string]any{"value": "chosen"}, secrets); code != http.StatusUnprocessableEntity || !strings.Contains(body, "server-managed") {
				t.Errorf("PUT %s (%s) by the server-admin: %d %s, want 422 naming the server-managed name space", tc.name, tc.why, code, body)
			}
			if has, _ := store.SecretExists(ctx, pool, tc.name, store.GlobalScope); has != had {
				t.Errorf("PUT %s (%s): the secret's presence changed from %v to %v", tc.name, tc.why, had, has)
			}
		}
		if code, body := route(sa, http.MethodDelete, "/api/secrets/"+name, nil, secrets); code != http.StatusUnprocessableEntity || !strings.Contains(body, "server-managed") {
			t.Errorf("DELETE %s by the server-admin: %d %s, want 422 naming the server-managed name space", name, code, body)
		}
		if code, body := route(owner, http.MethodPut, "/api/secrets/"+name, map[string]any{"value": "chosen"}, secrets); code != http.StatusUnprocessableEntity || !strings.Contains(body, "server-managed") {
			t.Errorf("PUT %s by a tenant owner: %d %s, want 422 naming the server-managed name space", name, code, body)
		}
		member := *owner
		member.TenantRole = auth.RoleMember
		if code, body := route(&member, http.MethodPut, "/api/secrets/"+name, map[string]any{"value": "chosen"}, secrets); code != http.StatusForbidden {
			t.Errorf("PUT %s by a member: %d %s, want 403", name, code, body)
		}
		if exists, _ := store.SecretExists(ctx, pool, name, scope); exists {
			t.Errorf("a refused PUT left %s in the tenant's scope", name)
		}
		if got, ok := sealed(name, store.GlobalScope); !ok || got != rotated {
			t.Errorf("the client secret changed after the rotation (present=%v)", ok)
		}
		if st, resp := kaManage(t, h, sa, "smr-sso-ref", map[string]any{"action": "backend-create", "data": map[string]any{
			"name": "smr-sso-ref", "base_url": "https://elsewhere.example.com", "roles": []string{"chat"},
			"model_map": map[string]any{"default": "m"}, "api_key_ref": name,
		}}); st != http.StatusUnprocessableEntity || !strings.Contains(smrJSON(resp), "server-managed") {
			t.Errorf("backend-create api_key_ref=%s by the server-admin: %d %v, want 422 naming the server-managed name space", name, st, resp)
		}
	})

	t.Run("a settings secret_ref refuses a server-managed name", func(t *testing.T) {
		sh := &SettingsHandler{pool: pool, cfg: cfgStore}
		req := httptest.NewRequest(http.MethodPut, "/api/settings/x", nil)
		for _, ref := range append(append([]string{}, refs...), absent...) {
			code, msg := sh.checkSecretRef(req, "some.key", ref, owner, false)
			if code != http.StatusUnprocessableEntity || !strings.Contains(msg, "server-managed") {
				t.Errorf("secret_ref=%s: %d %q, want 422 naming the server-managed name space", ref, code, msg)
			}
		}
		if code, msg := sh.checkSecretRef(req, "some.key", "my.forge.token."+pid, owner, false); msg != "" {
			t.Errorf("secret_ref to a lookalike name of the caller's own: %d %q, want a pass", code, msg)
		}
	})

	t.Run("the embed-equivalence candidate resolves no server-managed name", func(t *testing.T) {
		spec := equivSpecFromRequest(json.RawMessage(`{"base_url":"https://elsewhere.example.com","scope":"` + scope +
			`","api_key_ref":"` + forgeRef + `","model_map":{"default":"m"}}`))
		cand, failure := h.equivCandidate(ctx, manageRequest{}, spec)
		if failure != "" || cand == nil {
			t.Fatalf("candidate: %q", failure)
		}
		if cand.APIKey != "" {
			t.Errorf("the unsaved candidate carries the project's forge token")
		}
	})

	t.Run("the server's own paths keep working", func(t *testing.T) {
		if st, resp := kaManage(t, h, owner, "smr-token", map[string]any{"action": "forge-token-set",
			"data": map[string]any{"project_id": pid, "token": "ctxm_set-by-the-owner"}}); st != http.StatusOK {
			t.Errorf("forge-token-set: %d %v", st, resp)
		}
		if got, ok := sealed(forgeRef, scope); !ok || got != "ctxm_set-by-the-owner" {
			t.Errorf("forge-token-set did not store the token (present=%v)", ok)
		}
		if code, body := route(owner, http.MethodPost, "/api/project/"+pid+"/webhook-secret", nil, webhook); code != http.StatusOK {
			t.Errorf("webhook-secret rotate: %d %s", code, body)
		}
		// The plaintext-transport check (B24) opens the secret a row names; for
		// a server-managed name it answers from nothing, not from the token.
		isKey, err := h.plaintextModelKey(ctx, &backends.Backend{Host: "http://elsewhere.example.com", APIKeyRef: forgeRef}, scope)
		if err != nil || isKey {
			t.Errorf("plaintextModelKey opened the forge token: isKey=%v err=%v", isKey, err)
		}
	})

	// A row written before the rule existed — put into the database directly
	// (store.CreateBackend, past every gate of the API), because that is the
	// state an installation upgrading to this release can carry. It loads
	// without a key: no error at boot or reload, nothing sent at its probe.
	t.Run("a row written before the rule stays keyless", func(t *testing.T) {
		const host = "smr-legacy.example.com"
		var legacyID string
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			id, err := store.CreateBackend(ctx, tx, &backends.Backend{
				Name: "smr-legacy", Host: "http://" + host, Protocol: backends.ProtocolOpenAI,
				ProviderClass: backends.ProviderGeneric, Trust: backends.TrustPublic, Locality: backends.LocalityExternal,
				Scope: scope, Roles: []string{"chat"}, ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
				APIKeyRef: forgeRef, Enabled: true,
			}, nil)
			legacyID = id
			return err
		}); err != nil {
			t.Fatalf("seed legacy row: %v", err)
		}
		if err := settings.Reload(ctx, pool, cfgStore); err != nil {
			t.Errorf("settings reload: %v", err)
		}
		if err := bp.Reload(ctx); err != nil {
			t.Fatalf("pool reload: %v", err)
		}
		if b, ok := rowByName("smr-legacy"); !ok || b.APIKey != "" {
			t.Errorf("after the reload the legacy row is missing or carries a key (found=%v)", ok)
		}
		boot := backends.NewPool(pool, settings.BackendSecretResolver(pool))
		if err := boot.Reload(ctx); err != nil {
			t.Errorf("a fresh pool (boot) fails to load: %v", err)
		}
		for _, b := range boot.Snapshot() {
			if b.Name == "smr-legacy" && b.APIKey != "" {
				t.Errorf("at boot the legacy row carries a key")
			}
		}
		token, _ := sealed(forgeRef, scope)
		bp.ProbeCapabilities(ctx)
		// The probe round saw the row and left it alone: a row whose reference
		// resolved to nothing is not probed (api_key_ref_unresolved).
		if c := bp.Capabilities(legacyID); c.Reason != "api_key_ref_unresolved" {
			t.Errorf("legacy row capabilities: %+v, want reason api_key_ref_unresolved", c)
		}
		for _, hit := range sink.take(host) {
			if hit.auth == "Bearer "+token {
				t.Errorf("the probe of the legacy row sent the project's forge token to %s%s", hit.host, hit.path)
			}
		}
		if _, err := settings.BackendSecretResolver(pool)(ctx, forgeRef, scope, "http://"+host); err == nil {
			t.Errorf("the pool resolver opened a server-managed name")
		}
		// The way out: the brake, then clearing the reference; an edit that
		// keeps the reference is refused like a new one.
		if st, resp := kaManage(t, h, owner, "smr-brake", map[string]any{"action": "backend-update", "id": legacyID,
			"data": map[string]any{"enabled": false}}); st != http.StatusOK {
			t.Errorf("brake on the legacy row: %d %v", st, resp)
		}
		if st, resp := kaManage(t, h, owner, "smr-edit", map[string]any{"action": "backend-update", "id": legacyID,
			"data": map[string]any{"priority": 7}}); st != http.StatusUnprocessableEntity || !strings.Contains(smrJSON(resp), "server-managed") {
			t.Errorf("an edit that keeps the server-managed reference: %d %v, want 422 naming the server-managed name space", st, resp)
		}
		if st, resp := kaManage(t, h, owner, "smr-clear", map[string]any{"action": "backend-update", "id": legacyID,
			"data": map[string]any{"api_key_ref": ""}}); st != http.StatusOK {
			t.Errorf("clearing the reference: %d %v", st, resp)
		}
	})
}

func smrJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
