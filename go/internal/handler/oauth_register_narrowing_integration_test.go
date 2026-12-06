//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestDCRRegisterAdminModeKeepsTheNarrowingRules (Achse 02 C-1/C-2): /register
// in admin mode resolves its key itself, outside the Auth middleware, so it
// applies the narrowing rules itself: a key that requires narrowing registers
// nothing (403 scope_narrowing_required), and a narrowed request is refused
// like on any route outside the narrowing's list (403 scope_narrowing_route).
// The same admin key registers once the requirement is lifted (control).
func TestDCRRegisterAdminModeKeepsTheNarrowingRules(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := NewOAuthHandler(pool)
	t.Setenv(EnvDCRMode, "admin")

	key, plain, err := store.CreateApiKey(ctx, pool, "dcr-narrowing-admin", "private", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_api_keys SET is_admin = true, scope_narrowing = 'required' WHERE id = $1::uuid`, key.ID); err != nil {
		t.Fatal(err)
	}
	post := func(hdr map[string]string) (int, string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/register", strings.NewReader(`{"redirect_uris":["https://client.example/cb"]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+plain)
		req.RemoteAddr = dcrTestAddr()
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.Register(rec, req)
		var doc map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &doc)
		code, _ := doc["code"].(string)
		return rec.Code, code
	}
	clients := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_oauth_clients WHERE created_by = $1::uuid`, key.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if status, code := post(nil); status != 403 || code != "scope_narrowing_required" {
		t.Errorf("admin key with required narrowing, unnarrowed: %d %q, want 403 scope_narrowing_required", status, code)
	}
	if status, code := post(map[string]string{HeaderReadScopes: "private"}); status != 403 || code != "scope_narrowing_route" {
		t.Errorf("admin key with required narrowing, narrowed: %d %q, want 403 scope_narrowing_route", status, code)
	}
	if n := clients(); n != 0 {
		t.Errorf("the refused requests registered %d client(s)", n)
	}

	if _, err := pool.Exec(ctx, `UPDATE context_api_keys SET scope_narrowing = 'optional' WHERE id = $1::uuid`, key.ID); err != nil {
		t.Fatal(err)
	}
	if status, _ := post(map[string]string{HeaderReadScopes: "private"}); status != 403 {
		t.Errorf("optional admin key, narrowed: %d, want 403 (no narrowed request registers)", status)
	}
	if status, _ := post(nil); status != 201 {
		t.Errorf("control: optional admin key, unnarrowed: %d, want 201", status)
	}
}
