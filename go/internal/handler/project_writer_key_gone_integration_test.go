//go:build integration

// The three writers of a project — PATCH /api/project/{id}, DELETE
// /api/project/{id} and the forge-token-set action — answer a request whose
// key was deleted while it ran (store.ErrRequestKeyGone: the tenant-delete's
// key step deletes the tenant's keys) alike: 401 with the unauthorized code,
// nothing written. Before, PATCH and DELETE did (internalError maps it) and
// forge-token-set answered 500 "failed to set token".
//
// The request's context comes out of the production Auth middleware with a
// real key; the key row is then deleted as the key step deletes it, and the
// writers run on that context through MountProject and HandleManage with a
// real SyncManager.
//
//	go test -tags=integration ./internal/handler/ -run TestAProjectWriterWhoseKeyIsGoneIsRefused -count=1 -v
package handler

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/forge"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestAProjectWriterWhoseKeyIsGoneIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv(sealbox.EnvKey, hex.EncodeToString([]byte(strings.Repeat("k", 32))))
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	sm := forge.NewSyncManager(pool, func(context.Context, string) (string, bool, error) { return "active", true, nil },
		func(context.Context, string) (bool, string) { return true, "" })

	tn := be5SeedTenant(t, pool, "kgone")
	creator := w4TenantAdmin(tn, "kgone:repo")
	rec := w4Do(t, pool, creator, http.MethodPost, "/api/project", map[string]any{
		"identity": "github:o/kgone", "scope": "repo",
		"forge": map[string]any{"kind": "github", "owner": "o", "repo": "kgone"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	id := w4ProjectField(t, rec, "id")

	// A tenant-admin key of the project's tenant, and the context the
	// production middleware builds for a request with it.
	key, plain, err := store.MintKeyWithQuota(ctx, pool, "kgone-admin", "kgone:repo", nil, nil, tn,
		string(auth.RoleAdmin), auth.ScopeNarrowingOptional, nil, store.APIStamp("", "kgone"))
	if err != nil {
		t.Fatalf("mint key: %v", err)
	}
	probe := httptest.NewRequest(http.MethodPost, "/probe", nil)
	probe.Header.Set("Authorization", "Bearer "+plain)
	var authed context.Context
	Auth(pool)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { authed = r.Context() })).
		ServeHTTP(httptest.NewRecorder(), probe)
	if authed == nil || AuthResultFromContext(authed) == nil || AuthResultFromContext(authed).ApiKeyID != key.ID {
		t.Fatal("the auth probe resolved no request for the key")
	}

	// The key step of a tenant-delete deletes the key while the request runs.
	if _, err := pool.Exec(ctx, `DELETE FROM context_api_keys WHERE id = $1::uuid`, key.ID); err != nil {
		t.Fatal(err)
	}

	project := func(method string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, "/api/project/"+id, bytes.NewReader(raw)).WithContext(authed)
		req.Header.Set("Content-Type", "application/json")
		r := chi.NewRouter()
		MountProject(r, NewProjectHandler(pool))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	tokenSet := func() *httptest.ResponseRecorder {
		h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil)
		h.SetForgeController(sm)
		raw, _ := json.Marshal(map[string]any{"action": "forge-token-set", "data": map[string]any{"project_id": id, "token": "pat-of-a-deleted-key"}})
		req := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(raw)).WithContext(authed)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.HandleManage(rec, req)
		return rec
	}

	for _, c := range []struct {
		name string
		do   func() *httptest.ResponseRecorder
	}{
		{"forge-token-set", tokenSet},
		{"PATCH", func() *httptest.ResponseRecorder {
			return project(http.MethodPatch, map[string]any{"forge": map[string]any{"kind": "github", "owner": "o", "repo": "other"}})
		}},
		{"DELETE", func() *httptest.ResponseRecorder { return project(http.MethodDelete, nil) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := c.do()
			var body map[string]any
			_ = json.Unmarshal(r.Body.Bytes(), &body)
			if r.Code != http.StatusUnauthorized || body["code"] != classUnauthorized.code || body["error"] != requestKeyGoneMsg {
				t.Errorf("%s with a deleted key: %d %s — want 401, code %q and the key-gone refusal", c.name, r.Code, r.Body.String(), classUnauthorized.code)
			}
		})
	}

	// Nothing was written: the project, its forge and its token are as before.
	p, err := store.GetProjectByID(ctx, pool, id)
	if err != nil || p == nil {
		t.Fatalf("project after the refused writes: %v %v, want it unchanged", p, err)
	}
	if !store.SameForgeTarget(p.Forge, json.RawMessage(`{"kind":"github","owner":"o","repo":"kgone"}`)) || p.TokenSecret != nil {
		t.Errorf("project after the refused writes: forge %s, token ref %v — want the forge it was created with and no token", p.Forge, p.TokenSecret)
	}
}
