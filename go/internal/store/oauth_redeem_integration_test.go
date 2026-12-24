//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// A tenant-delete that starts between the take of a code and the mint of its
// token waits for the grant and ends after it. It locks the key and then, by
// the cascade, the key's codes; a grant that held the code and only then
// asked for the key would close a lock cycle with it.
func TestRedeemBesideTheTenantDelete(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(testdb.HangGuard(t), time.Minute)
	defer cancel()
	tenant, keyID := pwPruneTenantKey(t, pool, "redeem-tenant", "redeem")
	var principal string
	if err := pool.QueryRow(ctx, `SELECT principal_id::text FROM context_api_keys WHERE id = $1`, keyID).Scan(&principal); err != nil {
		t.Fatal(err)
	}
	put := func(hash string) {
		t.Helper()
		if err := store.PutOAuthCode(ctx, pool, hash, store.OAuthCode{APIKeyID: keyID, PrincipalID: principal, ClientID: "c", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	put("beside")
	pruned := make(chan error, 1)
	pair, err := store.RedeemOAuthCode(ctx, pool, "beside", true, time.Hour, time.Hour, func(c *store.OAuthCode) (store.OAuthToken, error) {
		if c == nil {
			t.Error("the code is not there")
			return store.OAuthToken{}, errors.New("no code")
		}
		go func() { pruned <- store.PruneTenant(ctx, pool, tenant, store.AuditStamp{}) }()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			var waits bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'DELETE FROM context_api_keys%')`).Scan(&waits); err != nil {
				return store.OAuthToken{}, err
			}
			if waits {
				return store.OAuthToken{APIKeyID: c.APIKeyID, PrincipalID: c.PrincipalID, ClientID: c.ClientID, Audiences: []string{"a"}, IssuedVia: "oauth"}, nil
			}
			if time.Now().After(deadline) {
				return store.OAuthToken{}, errors.New("the tenant-delete does not wait for the grant")
			}
		}
	})
	if err != nil || pair == nil {
		t.Errorf("the grant: %v", err)
	}
	if err := <-pruned; err != nil {
		t.Errorf("the tenant-delete: %v", err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM context_oauth_codes) + (SELECT count(*) FROM context_access_tokens)`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d codes and tokens of the deleted tenant left (%v)", left, err)
	}
}

// A refusal spends the code, as the take before it did.
func TestRedeemRefusedSpendsTheCode(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := testdb.HangGuard(t)
	_, keyID := pwPruneTenantKey(t, pool, "redeem-refused", "redeem")
	if err := store.PutOAuthCode(ctx, pool, "refused", store.OAuthCode{APIKeyID: keyID,
		PrincipalID: func() (p string) {
			if err := pool.QueryRow(ctx, `SELECT principal_id::text FROM context_api_keys WHERE id = $1`, keyID).Scan(&p); err != nil {
				t.Fatal(err)
			}
			return p
		}(), ClientID: "c", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	wrong := errors.New("wrong verifier")
	for i, want := range []bool{true, false} {
		pair, err := store.RedeemOAuthCode(ctx, pool, "refused", true, time.Hour, time.Hour, func(c *store.OAuthCode) (store.OAuthToken, error) {
			if (c != nil) != want {
				t.Errorf("try %d: the code is there: %v, want %v", i, c != nil, want)
			}
			return store.OAuthToken{}, wrong
		})
		if pair != nil || err != wrong { //nolint:errorlint // unchanged is the promise
			t.Errorf("try %d: %v, %v", i, pair, err)
		}
	}
}
