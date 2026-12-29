//go:build integration

// The writers of a project answer one whose tenant's delete has begun with 409
// and the offboarding refusal — the forge PATCH, DELETE /api/project/{id},
// forge-token-set, forge-conflict-resolve and forge-stamp-reset, here by the
// server-admin, whose key the delete's key step does not wait for. The store refuses them
// at the project tenant's gate (store.ErrTenantOffboarding); without the
// mapping they would answer 500.
//
//	go test -tags=integration ./internal/handler/ -run TestAProjectWriterOfAnOffboardingTenantAnswers409 -count=1 -v
package handler

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/forge"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestAProjectWriterOfAnOffboardingTenantAnswers409(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv(sealbox.EnvKey, hex.EncodeToString([]byte(strings.Repeat("o", 32))))
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	sm := forge.NewSyncManager(pool, func(context.Context, string) (string, bool, error) { return "active", true, nil },
		func(context.Context, string) (bool, string) { return true, "" })
	sa, _ := kaServerAdmin(ctx, t, pool)
	manage := func(action string, data map[string]any) (int, string) {
		h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil)
		h.SetForgeResolver(forge.NewResolver(pool, blocktype.NewRegistry().SnapshotForTenant))
		code, _, body := (&fcmEnv{}).do(t, h, sa, action, data)
		return code, body
	}

	forgeOf := func(base string) map[string]any {
		return map[string]any{"kind": "github", "owner": "o", "repo": "r", "api_base": base}
	}
	tn := be5SeedTenant(t, pool, "offb")
	rec := w4Do(t, pool, w4TenantAdmin(tn, "offb:repo"), http.MethodPost, "/api/project", map[string]any{
		"identity": "github:o/offb", "scope": "repo", "forge": forgeOf("https://forge-a.example.com/api/v3"),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	id := w4ProjectField(t, rec, "id")
	// The delete's first step (markTenantOffboarding) sets this status.
	if _, err := pool.Exec(ctx, `UPDATE context_tenants SET status = 'offboarding', updated_at = now() WHERE id = $1::uuid`, tn); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name string
		do   func() (int, string)
	}{
		{"forge PATCH", func() (int, string) {
			r := w4Do(t, pool, sa, http.MethodPatch, "/api/project/"+id, map[string]any{"forge": forgeOf("https://forge-b.example.com/api/v3")})
			return r.Code, r.Body.String()
		}},
		{"forge-token-set", func() (int, string) {
			r := forgeManageDo(t, pool, sm, sa, map[string]any{"action": "forge-token-set", "data": map[string]any{"project_id": id, "token": "pat"}})
			return r.Code, r.Body.String()
		}},
		{"forge-conflict-resolve", func() (int, string) {
			return manage("forge-conflict-resolve", map[string]any{"project_id": id, "block_id": uuid.NewString(), "direction": "local"})
		}},
		{"forge-stamp-reset", func() (int, string) {
			return manage("forge-stamp-reset", map[string]any{"project_id": id, "all": true})
		}},
		{"DELETE", func() (int, string) {
			r := w4Do(t, pool, sa, http.MethodDelete, "/api/project/"+id, nil)
			return r.Code, r.Body.String()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, body := c.do()
			var resp map[string]any
			_ = json.Unmarshal([]byte(body), &resp)
			if code != http.StatusConflict || resp["error"] != tenantOffboardingMsg {
				t.Errorf("%s of a project whose tenant is being deleted: %d %s — want 409 %q", c.name, code, body, tenantOffboardingMsg)
			}
		})
	}
	p, err := store.GetProjectByID(ctx, pool, id)
	if err != nil || p == nil || p.TokenSecret != nil || !store.SameForgeTarget(p.Forge, json.RawMessage(`{"kind":"github","owner":"o","repo":"r","api_base":"https://forge-a.example.com/api/v3"}`)) {
		t.Errorf("project after the refused writes: %+v %v, want it unchanged", p, err)
	}
}
