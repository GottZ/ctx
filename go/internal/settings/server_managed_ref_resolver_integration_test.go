//go:build integration

package settings

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"

	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// The secret_ref resolvers (tenant scope with the opt-in fallback, _global)
// and the pool's api_key_ref resolver open no server-managed name — a
// project's forge token or webhook key in the tenant scope, an OAuth client
// secret in _global — while a name that only looks like one resolves. The
// secrets are sealed with store.PutSecret, the write every server path of
// these names ends in (forge.SyncManager.SetToken, the webhook lifecycle,
// store.CreateOAuthProvider).
func TestServerManagedNamesResolveForNoReference(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	raw := make([]byte, sealbox.KeySize)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("rand: %v", err)
	}
	keyHex := hex.EncodeToString(raw)
	t.Setenv(sealbox.EnvKey, keyHex)
	t.Setenv(sealbox.EnvKeyPrev, "")
	box, err := sealbox.New(keyHex, "")
	if err != nil {
		t.Fatalf("sealbox: %v", err)
	}

	const tenant = "tenanta"
	putSecretIT(t, pool, box, "forge.token.p1", tenant, "forge-token-of-p1")
	putSecretIT(t, pool, box, "webhook.github.p1", tenant, "webhook-key-of-p1")
	putSecretIT(t, pool, box, "oauth_provider.sso.client_secret", store.GlobalScope, "client-secret-of-sso")
	putSecretIT(t, pool, box, "my.forge.token.p1", tenant, "own-key")
	putSecretIT(t, pool, box, "oauth-provider.sso", store.GlobalScope, "operator-key")

	withFallback, issue := tenantSecretResolver(ctx, pool, tenant, true)
	if issue != nil || withFallback == nil {
		t.Fatalf("tenant resolver: issue=%v nil=%v", issue, withFallback == nil)
	}
	for _, name := range []string{"forge.token.p1", "webhook.github.p1", "oauth_provider.sso.client_secret"} {
		if got, err := withFallback(name); err == nil || got != "" {
			t.Errorf("tenant resolver (with the _global fallback) opened %s", name)
		}
	}
	if got, err := withFallback("my.forge.token.p1"); err != nil || got != "own-key" {
		t.Errorf("tenant resolver, lookalike name: got=%q err=%v, want the tenant's own key", got, err)
	}

	global, issue := poolResolver(ctx, pool)
	if issue != nil || global == nil {
		t.Fatalf("_global resolver: issue=%v nil=%v", issue, global == nil)
	}
	if got, err := global("oauth_provider.sso.client_secret"); err == nil || got != "" {
		t.Errorf("_global resolver opened the OAuth client secret")
	}
	if got, err := global("oauth-provider.sso"); err != nil || got != "operator-key" {
		t.Errorf("_global resolver, lookalike name: got=%q err=%v, want the operator's key", got, err)
	}

	resolve := BackendSecretResolver(pool)
	if got, err := resolve(ctx, "forge.token.p1", tenant, "https://elsewhere.example.com"); err == nil || got != "" {
		t.Errorf("pool resolver opened the forge token for a row")
	}
	if got, err := resolve(ctx, "my.forge.token.p1", tenant, "https://elsewhere.example.com"); err != nil || got != "own-key" {
		t.Errorf("pool resolver, lookalike name: got=%q err=%v, want the tenant's own key", got, err)
	}
}
