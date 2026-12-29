//go:build integration

package handler

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// What /token takes from a request it refuses is taken from a client that
// leaves before the answer too: the authorization code, for every check that
// runs after the take, and the token family of a replayed or capped-out
// refresh token. The client leaves once the statement the refusal is decided
// on has answered, so before the COMMIT. Only a grant is undone with its client.
//
//	go test -tags=integration ./internal/handler/ -run TestRefusalOutlivesItsClient -count=1 -v
func TestRefusalOutlivesItsClient(t *testing.T) {
	side, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := testdb.HangGuard(t)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	const (
		take  = "DELETE FROM context_oauth_codes"
		probe = "AND revoked_at IS NOT NULL"
		capAt = "SELECT min(created_at) FROM context_access_tokens"
	)
	var at string
	hook := &sgEndHook{match: func(sql string) bool { return strings.Contains(sql, at) }}
	cfg.ConnConfig.Tracer = hook
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	one := func(sql string, args ...any) (s string) {
		t.Helper()
		if err := side.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}
	key, _, err := store.CreateApiKey(ctx, side, "refusal", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	principal := one(`SELECT principal_id::text FROM context_api_keys WHERE id = $1`, key.ID)
	const redirect = "https://claude.ai/api/mcp/auth_callback"
	client, _, err := store.RegisterOAuthClient(ctx, side, store.RegisterOAuthClientSpec{
		Label: "refusal", TokenEndpointAuthMethod: "none", Source: "admin", RedirectURIs: []string{redirect},
	})
	if err != nil {
		t.Fatal(err)
	}
	oh := NewOAuthHandler(pool)
	// post answers form; the client leaves once a statement that contains leave
	// has answered ("": it stays).
	post := func(form url.Values, leave string) string {
		t.Helper()
		rctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if at = leave; leave != "" {
			fn := func() { cancel() }
			hook.hook.Store(&fn)
		}
		req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode())).WithContext(rctx)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		oh.Token(rec, req)
		if leave != "" && rctx.Err() == nil {
			t.Fatalf("the client never left: no statement contains %q", leave)
		}
		return rec.Body.String()
	}

	verifier := strings.Repeat("r", 64)
	challenge := sha256.Sum256([]byte(verifier))
	for _, tc := range []struct {
		name  string
		code  func(*store.OAuthCode)
		form  map[string]string
		stays string
	}{
		{name: "wrong code_verifier", form: map[string]string{"code_verifier": strings.Repeat("w", 64)}, stays: "0"},
		{name: "expired", code: func(c *store.OAuthCode) { c.ExpiresAt = time.Now().Add(-time.Minute) }, stays: "0"},
		{name: "code of another client", code: func(c *store.OAuthCode) { c.ClientID = "another" }, stays: "0"},
		{name: "another redirect_uri", form: map[string]string{"redirect_uri": redirect + "/other"}, stays: "0"},
		{name: "unknown resource", form: map[string]string{"resource": "https://elsewhere.example/mcp"}, stays: "0"},
		{name: "granted", stays: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := store.OAuthCode{APIKeyID: key.ID, PrincipalID: principal, ClientID: client.ClientID, RedirectURI: redirect,
				CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]), ExpiresAt: time.Now().Add(time.Minute)}
			if tc.code != nil {
				tc.code(&c)
			}
			if err := store.PutOAuthCode(ctx, side, codeHash(tc.name), c); err != nil {
				t.Fatal(err)
			}
			form := url.Values{"grant_type": {"authorization_code"}, "code": {tc.name}, "code_verifier": {verifier}, "client_id": {client.ClientID}}
			for k, v := range tc.form {
				form.Set(k, v)
			}
			answer := post(form, take)
			if n := one(`SELECT count(*)::text FROM context_oauth_codes WHERE code_hash = $1`, codeHash(tc.name)); n != tc.stays {
				t.Errorf("%s codes left by a client that left before the COMMIT, want %s; answer %s", n, tc.stays, answer)
			}
			if n := one(`SELECT count(*)::text FROM context_access_tokens`); n != "0" {
				t.Errorf("%s tokens minted for a client that left", n)
			}
		})
	}

	mint := func() *store.TokenPair {
		t.Helper()
		pair, err := store.MintTokenPair(ctx, side, store.OAuthToken{APIKeyID: key.ID, PrincipalID: principal, ClientID: client.ClientID,
			Audiences: []string{"a"}, IssuedVia: "oauth"}, time.Hour, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}
	live := func(pair *store.TokenPair) string {
		t.Helper()
		return one(`SELECT count(*)::text FROM context_access_tokens WHERE revoked_at IS NULL AND refresh_family =
			(SELECT refresh_family FROM context_access_tokens WHERE token_hash = $1)`, store.TokenHash(pair.RefreshToken))
	}
	refresh := func(pair *store.TokenPair) url.Values {
		return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {pair.RefreshToken}, "client_id": {client.ClientID}}
	}
	t.Run("replayed refresh token", func(t *testing.T) {
		pair := mint()
		if a := post(refresh(pair), ""); !strings.Contains(a, `"refresh_token"`) {
			t.Fatalf("the rotation: %s", a)
		}
		answer := post(refresh(pair), probe)
		if n := live(pair); n != "0" {
			t.Errorf("%s tokens of the family live after a replay whose client left; answer %s", n, answer)
		}
	})
	t.Run("capped-out family", func(t *testing.T) {
		pair := mint()
		if _, err := side.Exec(ctx, `UPDATE context_access_tokens SET created_at = now() - interval '91 days'`); err != nil {
			t.Fatal(err)
		}
		answer := post(refresh(pair), capAt)
		if n := live(pair); n != "0" {
			t.Errorf("%s tokens of the capped-out family live after its client left; answer %s", n, answer)
		}
	})
}
