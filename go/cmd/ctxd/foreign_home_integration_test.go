//go:build integration

// A key homed in a scope of another tenant configures nothing there
// (handler.administersHome). This is the census over the production router:
// every route that writes answers such a key with that refusal, or stands
// below with the reason why its write is none at the caller's home scope. The
// actions of /api/manage have their own, TestForeignHomeManageCensus in
// internal/handler, where the table is.
//
//	go test -tags=integration ./cmd/ctxd/ -run TestForeignHomeCensus -count=1 -v
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// foreignHomeRefusal is the part of handler's foreignHomeText the census looks
// for.
const foreignHomeRefusal = "the home scope of this key belongs to another tenant"

// routesPastTheHome are the routes that are no GET and do not configure the
// caller's home scope, with the reason.
var routesPastTheHome = map[string]string{
	// No key of ctx, or none yet.
	"POST /authorize":                    "the sign-in",
	"POST /auth/logout":                  "the sign-in",
	"POST /register":                     "an OAuth client",
	"POST /auth/login":                   "the sign-in",
	"POST /auth/refresh":                 "the sign-in",
	"POST /token":                        "the sign-in",
	"POST /webhooks/github/{project_id}": "a delivery, held to the project's secret",
	"POST /api/session/select-key":       "the caller's own session",
	// Blocks, blobs and chats, as for every key homed there.
	"POST /api/store":                                   "blocks",
	"POST /api/store/batch":                             "blocks",
	"POST /api/ingest":                                  "blocks",
	"POST /api/confirm":                                 "blocks",
	"POST /api/digest":                                  "the topic map, a block",
	"POST /api/synthesize/daily":                        "the daily report, a block",
	"POST /api/project/{id}/issues":                     "a block",
	"PATCH /api/project/{id}/issues/{block_id}":         "a block",
	"POST /api/project/{id}/issues/{block_id}/comments": "a block",
	"POST /api/project/{id}/sync":                       "blocks, for a key that writes the project's scope",
	"POST /api/blob/store":                              "a blob",
	"POST /api/blob/manage":                             "a blob",
	"POST /api/chat/stream":                             "a chat session at the home scope",
	"DELETE /api/chat/sessions/{id}":                    "a chat session at the home scope",
	// Reads.
	"POST /api/query": "reads", "POST /api/search": "reads", "POST /api/recent": "reads",
	"POST /api/blob/fetch": "reads", "POST /api/blob/search": "reads", "POST /api/img/sign": "signs an address",
	// A project of the key's own tenant, wherever the key is homed.
	"POST /api/project":                       "a scope under the own tenant's slug",
	"PATCH /api/project/{id}":                 "a project of the own tenant",
	"DELETE /api/project/{id}":                "a project of the own tenant",
	"POST /api/project/{id}/webhook-secret":   "a project of the own tenant",
	"DELETE /api/project/{id}/webhook-secret": "a project of the own tenant",
	// It reads and configures nothing: it asks for an admin of the tenant
	// that owns the scope it exports (TestPackExportMount_Integration).
	"POST /api/pack/export": "a read of one scope, whose tenant's admin it asks for",
	// One route, many writes.
	"POST /api/manage": "per action: TestForeignHomeManageCensus",
}

// noSuchID is the id of no row.
const noSuchID = "019a0000-0000-7000-8000-000000000812"

// toolsPastTheHome are the tools of /mcp. None configures a scope: they read
// and write blocks, blobs and issues, where the key's scope lists decide. A new
// one belongs here if that holds for it; one that writes configuration asks
// handler.administersHome first.
var toolsPastTheHome = []string{
	"archive", "blob_fetch", "blob_link", "blob_store", "confirm", "get", "guard_list", "guard_resolve",
	"issue_comment", "issue_create", "issue_state", "query", "recent", "search", "store", "store_batch", "update",
}

func TestForeignHomeCensus(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := nulSweepRouter(t, nil)
	send := func(key, method, path string, body any) (int, string) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.router.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	manage := func(action string, data map[string]any) map[string]any {
		t.Helper()
		code, body := send(f.keys["admin"], http.MethodPost, "/api/manage", map[string]any{"action": action, "data": data})
		var resp map[string]any
		if err := json.Unmarshal([]byte(body), &resp); err != nil || code != http.StatusOK {
			t.Fatalf("%s: %d %s", action, code, body)
		}
		return resp
	}
	host := manage("tenant-create", map[string]any{"slug": "fha", "display_name": "host"})
	guest := manage("tenant-create", map[string]any{"slug": "fhb", "display_name": "guest"})
	made := manage("api-key-create", map[string]any{"label": "fh-cross", "home_scope": host["scope"]})
	if _, err := f.pool.Exec(context.Background(), `UPDATE context_api_keys SET tenant_id = $2::uuid, tenant_role = 'owner' WHERE id = $1::uuid`,
		made["id"], guest["tenant"].(map[string]any)["id"]); err != nil {
		t.Fatal(err)
	}
	cross := made["api_key"].(string)

	refused, seen := []string{}, map[string]bool{}
	err := chi.Walk(f.router.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.ReplaceAll(route, "/*/", "/")
		switch {
		case slices.Contains([]string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodConnect, http.MethodTrace}, method),
			route == "/mcp",                                                    // its tools, below
			strings.HasPrefix(route, "/v1/"), strings.HasPrefix(route, "/v2/"): // a model key has no home
			return nil
		}
		name := method + " " + route
		reason, named := routesPastTheHome[name]
		path := strings.NewReplacer("{key}", "query.score_threshold", "{name}", "fh-probe", "{category}", "fh-probe",
			"{id}", noSuchID, "{block_id}", noSuchID, "{project_id}", noSuchID).Replace(route)
		code, body := send(cross, method, path, map[string]any{"value": "0.5"})
		if code == http.StatusMethodNotAllowed {
			return nil // a handler for every method, /authorize
		}
		seen[name] = true
		asked := code == http.StatusForbidden && strings.Contains(body, foreignHomeRefusal)
		if named {
			if asked {
				t.Errorf("%s is refused for the home, and named as a write past it: %s", name, reason)
			}
			return nil
		}
		if !asked {
			t.Errorf("%s answers a key homed in a scope of another tenant with %d %s: if it writes configuration at the caller's home scope, mount it behind handler's configuresHome; if not, name it here with the reason", name, code, body)
			return nil
		}
		// The owner of that scope's tenant gets past the refusal.
		if code, body := send(host["owner_key"].(string), method, path, map[string]any{"value": "0.5"}); strings.Contains(body, foreignHomeRefusal) {
			t.Errorf("%s answers the owner of the scope's tenant with %d %s", name, code, body)
		}
		refused = append(refused, name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, reason := range routesPastTheHome {
		if !seen[name] {
			t.Errorf("%s is named here (%s) and not mounted", name, reason)
		}
	}
	slices.Sort(refused)
	if want := []string{
		"DELETE /api/graph/category-hues/{category}", "DELETE /api/secrets/{name}", "DELETE /api/settings/{key}", "DELETE /api/types/{name}",
		"PUT /api/graph/category-hues/{category}", "PUT /api/secrets/{name}", "PUT /api/settings/{key}", "PUT /api/types/{name}",
	}; !slices.Equal(refused, want) {
		t.Errorf("routes refused for the home = %v, want %v", refused, want)
	}
	var tools []string
	for _, tool := range nulSweepTools(t, f) {
		tools = append(tools, tool.Name)
	}
	slices.Sort(tools)
	if !slices.Equal(tools, toolsPastTheHome) {
		t.Errorf("tools of /mcp = %v, want %v: does the new one configure the caller's home scope?", tools, toolsPastTheHome)
	}
	t.Logf("%d routes and %d tools: %d refused for the home", len(seen), len(tools), len(refused))
}
