//go:build integration

// Issue #708 point 8: /health answered `chat: ok` and `status: ok` over a
// synthesis row without a context window, while every question asked of it
// ended in `synthesis failed`. The row is written through backend-create, the
// pool reloads it from the table, and /health and /api/status read it.
//
//	go test -tags=integration ./internal/handler/ -run TestHealthNamesAChainWithoutAWindow -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/schemacontract"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestHealthNamesAChainWithoutAWindow(t *testing.T) {
	schemacontract.StoreReport(schemacontract.Report{Status: schemacontract.StatusOK, Mode: schemacontract.ModeWarn})
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(up.Close)
	bp := backends.NewPool(pool, nil)
	cs := config.NewStore(config.Defaults())
	h := NewManageHandler(pool, cs, nil, bp, nil, nil, nil, nil)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	h.SetAdmitter(d)
	admin, _ := kaServerAdmin(ctx, t, pool)
	manage := func(body map[string]any) map[string]any {
		t.Helper()
		status, out := kaManage(t, h, admin, "i708", body)
		if status != http.StatusOK {
			t.Fatalf("%v: status %d, %v", body["action"], status, out)
		}
		return out
	}
	create := func(name string, roles ...string) string {
		out := manage(map[string]any{"action": "backend-create", "data": map[string]any{
			"name": name, "base_url": up.URL, "protocol": "openai", "roles": roles,
			"model_map": map[string]any{"default": map[string]any{"model": "m"}},
		}})
		b, _ := out["backend"].(map[string]any)
		id, _ := b["id"].(string)
		if id == "" {
			t.Fatalf("create %s: %v", name, out)
		}
		return id
	}
	create("embed-primary", "embed")
	chat := create("chat-primary", "synthesis", "chat")

	type health struct {
		Status     string            `json:"status"`
		ChatWindow string            `json:"chat_window"`
		Services   map[string]string `json:"services"`
	}
	read := func() (health, health, int) {
		t.Helper()
		if err := bp.Reload(ctx); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		NewHealthHandler(pool, cs, bp, nil).Health(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		var public health
		if err := json.Unmarshal(rec.Body.Bytes(), &public); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(NewStatusCollector(pool, bp, fakeDreamMode{}, cs, nil, nil).refreshForBroadcast(ctx))
		if err != nil {
			t.Fatal(err)
		}
		var frame struct {
			Health health `json:"health"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatal(err)
		}
		return public, frame.Health, rec.Code
	}

	public, status, code := read()
	if public.Status != "degraded" || public.ChatWindow != "undeclared" || public.Services["chat"] != "ok" || code != http.StatusOK {
		t.Errorf("/health over a chat row without a window: %+v, HTTP %d; want degraded, undeclared, chat ok, 200", public, code)
	}
	if status.Status != "degraded" || status.ChatWindow != "undeclared" {
		t.Errorf("/api/status health: %+v, want what /health says", status)
	}

	manage(map[string]any{"action": "backend-update", "id": chat, "data": map[string]any{"num_ctx": 32768}})
	if public, status, _ = read(); public.Status != "ok" || public.ChatWindow != "ok" || status.ChatWindow != "ok" {
		t.Errorf("after num_ctx: /health %+v, /api/status %+v; want ok", public, status)
	}
}
