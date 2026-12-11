package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// --- secret name format (Go-side validation, no DB CHECK) ---.

func TestValidSecretName_Accepts(t *testing.T) {
	for _, name := range []string{
		"openrouter-main",
		"a",
		"0key",
		"with.dots_and-dashes",
		strings.Repeat("a", 128),
	} {
		if !ValidSecretName(name) {
			t.Errorf("ValidSecretName(%q) = false, want true", name)
		}
	}
}

func TestValidSecretName_Rejects(t *testing.T) {
	for _, name := range []string{
		"",
		"Upper",
		"-leading-dash",
		".leading-dot",
		"_leading-underscore",
		"has space",
		"has:colon", // ':' is the break-glass stdin field separator
		strings.Repeat("a", 129),
	} {
		if ValidSecretName(name) {
			t.Errorf("ValidSecretName(%q) = true, want false", name)
		}
	}
}

// --- validation early-returns (nil tx/pool, no DB touch) ---.

func TestPutSecret_InvalidName(t *testing.T) {
	_, err := PutSecret(context.Background(), nil, "Bad Name", GlobalScope, []byte{1}, []byte{2}, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid name") {
		t.Errorf("expected 'invalid name' error, got: %v", err)
	}
}

func TestPutSecret_EmptyScope(t *testing.T) {
	_, err := PutSecret(context.Background(), nil, "ok-name", "", []byte{1}, []byte{2}, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "scope is required") {
		t.Errorf("expected 'scope is required' error, got: %v", err)
	}
}

func TestPutSecret_MissingSealedBytes(t *testing.T) {
	if _, err := PutSecret(context.Background(), nil, "ok-name", GlobalScope, nil, []byte{2}, 1, nil); err == nil {
		t.Error("expected error for empty nonce, got nil")
	}
	if _, err := PutSecret(context.Background(), nil, "ok-name", GlobalScope, []byte{1}, nil, 1, nil); err == nil {
		t.Error("expected error for empty ciphertext, got nil")
	}
}

func TestPutSecret_KeyVersionFloor(t *testing.T) {
	_, err := PutSecret(context.Background(), nil, "ok-name", GlobalScope, []byte{1}, []byte{2}, 0, nil)
	if err == nil || !strings.Contains(err.Error(), "key_version") {
		t.Errorf("expected key_version error, got: %v", err)
	}
}

func TestDeleteSecret_EmptyName(t *testing.T) {
	_, err := DeleteSecret(context.Background(), nil, "", GlobalScope, nil)
	if err == nil || !strings.Contains(err.Error(), "name is required") {
		t.Errorf("expected 'name is required' error, got: %v", err)
	}
}

func TestListSecretMeta_EmptyScope(t *testing.T) {
	_, err := ListSecretMeta(context.Background(), nil, "")
	if err == nil || !strings.Contains(err.Error(), "scope is required") {
		t.Errorf("expected 'scope is required' error, got: %v", err)
	}
}

// --- server-managed name spaces (ServerManagedSecretName) ---.

// The name spaces are prefixes ending in '.', compared exactly: a name the
// server builds lies in one, a name that only looks like one does not. A
// spelling in other case is no valid secret name at all, so it can neither
// be stored nor meet one of the server's rows.
func TestServerManagedSecretName(t *testing.T) {
	const id = "01a2632e-b1a6-7a54-a0f4-c6fe7ffbeff4"
	for _, name := range []string{
		ForgeTokenSecretName(id),
		WebhookSecretName(id),
		OAuthProviderSecretName("sso"),
		"forge.token.",
		"forge.token.x.y",
		"webhook.github.",
		"webhook.github.x.v2",
		"oauth_provider.",
		"oauth_provider.x",
	} {
		if !ServerManagedSecretName(name) {
			t.Errorf("ServerManagedSecretName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		"openrouter-main",
		"forge.token",
		"forge.tokens." + id,
		"forge-token." + id,
		"forge_token." + id,
		"my.forge.token." + id,
		"xforge.token." + id,
		"webhook.github",
		"webhook.githubx." + id,
		"webhook.gitlab." + id,
		"my.webhook.github." + id,
		"oauth_provider",
		"oauth-provider.sso.client_secret",
		"oauthprovider.sso.client_secret",
		"my.oauth_provider.sso.client_secret",
	} {
		if ServerManagedSecretName(name) {
			t.Errorf("ServerManagedSecretName(%q) = true, want false", name)
		}
		if !ValidSecretName(name) {
			t.Errorf("lookalike %q is no valid secret name — the case would test nothing", name)
		}
	}
	for _, name := range []string{"FORGE.TOKEN." + id, "Webhook.Github." + id, "OAuth_Provider.sso.client_secret"} {
		if ServerManagedSecretName(name) || ValidSecretName(name) {
			t.Errorf("%q: server-managed=%v valid=%v, want neither", name, ServerManagedSecretName(name), ValidSecretName(name))
		}
	}
}

// ResolveRefSecret refuses a server-managed name before it reads anything
// (nil pool and box: no DB touch), with an error that names neither the
// secret nor a value; any other name goes on to ResolveSecret.
func TestResolveRefSecret_RefusesServerManagedNames(t *testing.T) {
	_, err := ResolveRefSecret(context.Background(), nil, nil, ForgeTokenSecretName("p1"), "t:main")
	if !errors.Is(err, errServerManagedRef) || strings.Contains(err.Error(), "p1") {
		t.Errorf("server-managed name: err = %v, want errServerManagedRef without the name", err)
	}
	if _, err := ResolveRefSecret(context.Background(), nil, nil, "my.forge.token.p1", "t:main"); err == nil || errors.Is(err, errServerManagedRef) {
		t.Errorf("lookalike name: err = %v, want ResolveSecret's own (no sealbox)", err)
	}
}
