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

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestWriteBudgetReachesEveryKeyOfTheTenant (issue #597): the owner of a
// tenant lowers query.rate_limit_write through the settings API, and a member
// key keyset-provision created, homed in a scope of its own, gets that limit:
// whoami reports it and the write past it is refused. Another tenant's key
// keeps the default. An admin homed in another scope that sets a laxer value is
// told which one holds.
//
//	go test -tags=integration ./internal/handler/ -run TestWriteBudgetReachesEveryKeyOfTheTenant -count=1 -v
func TestWriteBudgetReachesEveryKeyOfTheTenant(t *testing.T) {
	resetRegistryEnv(t)
	t.Setenv(settings.EnvDisable, "")
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	api := newTenantAPI(t, pool)
	reg := v11Registry(t, pool)

	// Two tenants, each with its main scope; the first with a key set of one
	// group, whose scope sorts before the owner's.
	member := func(tenant, scope string) *auth.AuthResult {
		t.Helper()
		set, err := store.ProvisionKeyset(ctx, pool, tenant, []string{scope},
			[]store.KeysetKey{{Label: scope + "-key", HomeScope: scope, ScopeNarrowing: auth.ScopeNarrowingOptional}}, store.AuditStamp{})
		if err != nil {
			t.Fatal(err)
		}
		ar, err := auth.Authenticate(ctx, pool, set.Keys[0].Plaintext)
		if err != nil || !ar.IsValid {
			t.Fatalf("authenticate: %v", err)
		}
		return ar
	}
	var tenants [2]string
	for i, slug := range []string{"wbt-a", "wbt-b"} {
		tn, err := store.CreateTenant(ctx, pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		tenants[i] = tn.ID
	}
	group, foreign := member(tenants[0], "wbt-a:c1"), member(tenants[1], "wbt-b:c1")
	owner := member(tenants[0], "wbt-a:main")
	owner.TenantRole = auth.RoleOwner

	whoami := func(ar *auth.AuthResult) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/whoami", nil)
		rec := httptest.NewRecorder()
		NewWhoamiHandler(pool, nil).WithConfig(api.cfg).HandleWhoami(rec, req.WithContext(context.WithValue(req.Context(), authResultKey, ar)))
		var resp struct {
			RateLimitWrite int `json:"rate_limit_write"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("whoami %q: %v", rec.Body.String(), err)
		}
		return resp.RateLimitWrite
	}
	put := func(ar *auth.AuthResult, value int) map[string]any {
		t.Helper()
		api.ar = ar
		req := httptest.NewRequest(http.MethodPut, "/api/settings/"+settings.WriteBudgetKey, strings.NewReader(fmt.Sprintf(`{"value":%d}`, value)))
		rec := httptest.NewRecorder()
		api.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", rec.Code, rec.Body.String())
		}
		return api.envelope(t, rec)
	}
	write := func(ar *auth.AuthResult, title string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"category": "learnings", "title": title, "content": "c"})
		req := httptest.NewRequest(http.MethodPost, "/api/store", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		booked, err := store.CheckRateLimit(ctx, pool, ar.ApiKeyID)
		if err != nil {
			t.Fatal(err)
		}
		NewStoreHandler(pool, api.cfg, reg).HandleStore(rec, req.WithContext(context.WithValue(req.Context(), authResultKey, ar)))
		// A single store books its write after the answer: the next one counts
		// it only once it is there.
		for deadline := time.Now().Add(10 * time.Second); rec.Code == http.StatusOK; time.Sleep(5 * time.Millisecond) {
			n, err := store.CheckRateLimit(ctx, pool, ar.ApiKeyID)
			if err != nil {
				t.Fatal(err)
			}
			if n > booked {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the write %q was not booked", title)
			}
		}
		return rec.Code
	}

	if g, f := whoami(group), whoami(foreign); g != 100 || f != 100 {
		t.Fatalf("before: %d and %d, want the default 100", g, f)
	}
	if resp := put(owner, 2); fmt.Sprint(resp["value"]) != "2" || len(resp["warnings"].([]any)) != 0 {
		t.Errorf("the owner's PUT answers %v", resp)
	}
	if o, g, f := whoami(owner), whoami(group), whoami(foreign); o != 2 || g != 2 || f != 100 {
		t.Errorf("whoami: owner %d, group %d, other tenant %d; want 2, 2 and 100", o, g, f)
	}
	codes := []int{write(group, "one"), write(group, "two"), write(group, "three"), write(foreign, "one"), write(foreign, "two"), write(foreign, "three")}
	if want := []int{200, 200, 429, 200, 200, 200}; fmt.Sprint(codes) != fmt.Sprint(want) {
		t.Errorf("three writes of the group's key and three of the other tenant's: %v, want %v", codes, want)
	}

	admin := *group
	admin.TenantRole = auth.RoleAdmin
	resp := put(&admin, 50)
	if w := fmt.Sprint(resp["warnings"]); fmt.Sprint(resp["value"]) != "2" || !strings.Contains(w, "50 is stored, 2 is in effect") {
		t.Errorf("a laxer value at another scope answers %v, want the 2 that holds and why", resp)
	}
}
