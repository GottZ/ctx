//go:build integration

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestIssueMilestoneRefusalOnEverySurface (issue #508): a local change of an
// issue's milestone answers 422 with the code reserved_metadata on every
// surface that writes an issue's metadata, REST, manage and MCP, and leaves
// the milestone as the pull wrote it.
//
//	go test -tags=integration ./internal/handler/ -run TestIssueMilestoneRefusalOnEverySurface -count=1 -v
func TestIssueMilestoneRefusalOnEverySurface(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}
	pid, scope := w6SeedProject(t, pool, "i508")
	ar := w7Writer(scope)
	key, _, err := store.CreateApiKey(ctx, pool, "i508-writer", scope, []string{scope}, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	ar.ApiKeyID = key.ID
	h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, reg)
	mcpCfg := MCPConfig{Pool: pool, Blocktypes: reg}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.PullCreateIssueBlock(ctx, tx, scope, store.ForgeIssueContent{Number: 41, Title: "Crane", Body: "forge body", ForgeState: "open", Milestone: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	v2 := map[string]any{"milestone": "v2"}

	type answer struct {
		status    int // 0 on MCP
		code, msg string
	}
	manage := func(action string, id string, data map[string]any) func(t *testing.T) answer {
		return func(t *testing.T) answer {
			code, resp := callManage(t, h, ar, action, id, data)
			c, _ := resp["code"].(string)
			m, _ := resp["error"].(string)
			return answer{code, c, m}
		}
	}
	rest := func(serve func(w http.ResponseWriter, r *http.Request), path string, body any) func(t *testing.T) answer {
		return func(t *testing.T) answer {
			raw, _ := json.Marshal(body)
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw)).WithContext(w12Ctx(ar))
			rec := httptest.NewRecorder()
			serve(rec, req)
			resp := w6DecodeBody(t, rec)
			c, _ := resp["code"].(string)
			m, _ := resp["error"].(string)
			return answer{rec.Code, c, m}
		}
	}
	project := func(method, path, body string) func(t *testing.T) answer {
		return func(t *testing.T) answer {
			rec := w7Do(t, pool, reg, nil, ar, method, path, body)
			resp := w6DecodeBody(t, rec)
			c, _ := resp["code"].(string)
			m, _ := resp["error"].(string)
			return answer{rec.Code, c, m}
		}
	}
	tool := func(call func() (*mcp.CallToolResult, any, error)) func(t *testing.T) answer {
		return func(t *testing.T) answer {
			res, _, err := call()
			if err != nil {
				t.Fatalf("transport error: %v", err)
			}
			a := answer{msg: mcpText(res)}
			if env, ok := res.StructuredContent.(mcpErrorEnvelope); ok && res.IsError {
				a.code = env.Code
			}
			return a
		}
	}
	cfg := testCfgStore(t)
	mcpCfg.Cfg = cfg
	storeH := NewStoreHandler(pool, cfg, reg)

	for _, tc := range []struct {
		name   string
		status int
		prefix string
		write  func(t *testing.T) answer
	}{
		{"manage update, metadata", 422, "", manage("update", b.ID, map[string]any{"metadata": v2})},
		{"manage update, metadata_merge", 422, "", manage("update", b.ID, map[string]any{"metadata_merge": v2})},
		{"manage issue-update", 422, "", manage("issue-update", b.ID, map[string]any{"metadata": v2})},
		{"manage issue-create", 422, "", manage("issue-create", "", map[string]any{"title": "local", "metadata": v2})},
		{"PATCH issue", 422, "", project(http.MethodPatch, "/api/project/"+pid+"/issues/"+b.ID, `{"metadata":{"milestone":"v2"}}`)},
		{"POST issue", 422, "", project(http.MethodPost, "/api/project/"+pid+"/issues", `{"title":"local","metadata":{"milestone":"v2"}}`)},
		{"POST /api/store", 422, "", rest(storeH.HandleStore, "/api/store",
			map[string]any{"category": "issue", "title": "#41 Crane", "content": "local body"})},
		{"POST /api/store/batch", 422, "items[0]: ", rest(storeH.HandleStoreBatch, "/api/store/batch",
			sbItems(map[string]any{"id": b.ID, "metadata_merge": v2}))},
		{"mcp update", 0, "", tool(func() (*mcp.CallToolResult, any, error) {
			return mcpUpdateHandler(mcpCfg)(w12Ctx(ar), nil, updateInput{ID: b.ID, MetadataMerge: v2})
		})},
		{"mcp store", 0, "", tool(func() (*mcp.CallToolResult, any, error) {
			return mcpStoreHandler(mcpCfg)(w12Ctx(ar), nil, storeInput{Category: "issue", Title: "#41 Crane", Content: "local body"})
		})},
		{"mcp issue_create", 0, "", tool(func() (*mcp.CallToolResult, any, error) {
			return mcpIssueCreateHandler(mcpCfg)(w12Ctx(ar), nil, issueCreateInput{Title: "local", Metadata: v2})
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := answer{tc.status, "reserved_metadata", tc.prefix + issueMilestoneMsg}
			if got := tc.write(t); got != want {
				t.Errorf("answer %+v\nwant   %+v", got, want)
			}
			var milestone, content string
			var issues int
			if err := pool.QueryRow(ctx, `SELECT metadata->>'milestone', content, (SELECT count(*)::int FROM context_blocks WHERE scope = $2)
				FROM context_blocks WHERE id = $1::uuid`, b.ID, scope).Scan(&milestone, &content, &issues); err != nil {
				t.Fatal(err)
			}
			if milestone != "v1" || content != "forge body" || issues != 1 {
				t.Errorf("after the refusal: milestone %q, content %q, %d blocks; want it as pulled, alone", milestone, content, issues)
			}
		})
	}
}

// TestIssueMilestoneRefusalOfAConfirmedCard: a staged change of the milestone
// is decided by the store when the card is confirmed, over MCP and over HTTP,
// with the same class and text behind the confirm's own prefix.
func TestIssueMilestoneRefusalOfAConfirmedCard(t *testing.T) {
	f := newSBFixture(t)
	ctx := context.Background()
	k := f.key(t, true)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.PullCreateIssueBlock(ctx, tx, "private", store.ForgeIssueContent{Number: 41, Title: "Crane", Body: "forge body", ForgeState: "open", Milestone: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	stage := func(milestone string) string {
		t.Helper()
		a := f.mcpCall(t, k, "update", map[string]any{"id": b.ID, "metadata": map[string]any{"milestone": milestone}})
		m := sbHashRe.FindStringSubmatch(a.Text)
		if m == nil {
			t.Fatalf("stage: %+v, want a card", a)
		}
		return m[1]
	}
	if a := f.mcpCall(t, k, "confirm", map[string]any{"payload_hash": stage("v2")}); !a.IsError || a.Code != "reserved_metadata" || !strings.HasSuffix(a.Text, issueMilestoneMsg) {
		t.Errorf("MCP confirm: %+v, want reserved_metadata with the refusal", a)
	}
	raw, _ := json.Marshal(map[string]any{"payload_hash": stage("v3")})
	rec := httptest.NewRecorder()
	NewConfirmHandler(f.pool, f.reg).HandleConfirm(rec, httptest.NewRequest(http.MethodPost, "/api/confirm", bytes.NewReader(raw)).WithContext(k.ctx))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"reserved_metadata"`) {
		t.Errorf("HTTP confirm: %d %s, want 422 reserved_metadata", rec.Code, rec.Body.String())
	}
	var milestone string
	if err := f.pool.QueryRow(ctx, `SELECT metadata->>'milestone' FROM context_blocks WHERE id = $1::uuid`, b.ID).Scan(&milestone); err != nil || milestone != "v1" {
		t.Errorf("milestone after the refusals: %q (%v), want v1", milestone, err)
	}
}

// TestIssueMilestoneRefusalOfAnIngestedBlock: a block of /api/ingest onto an
// issue's identity is reported failed with the refusal, and the issue stays
// as the pull wrote it.
func TestIssueMilestoneRefusalOfAnIngestedBlock(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	keyCtx, _ := ingestKey(t, pool, "i508-ingest")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.PullCreateIssueBlock(ctx, tx, "private", store.ForgeIssueContent{Number: 41, Title: "Crane", Body: "forge body", ForgeState: "open", Milestone: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	code, resp := postIngest(t, NewIngestHandler(pool, nil, nil), keyCtx, map[string]any{
		"chunks": []map[string]any{{"category": "issue", "title": "#41 Crane", "content": "ingested body"}}})
	results, _ := resp["results"].([]any)
	if code != http.StatusOK || len(results) != 1 {
		t.Fatalf("ingest: %d %v", code, resp)
	}
	if r, _ := results[0].(map[string]any); r["status"] != "failed" || r["error"] != issueMilestoneMsg {
		t.Errorf("result %v, want failed with the refusal", r)
	}
	var milestone, content string
	if err := pool.QueryRow(ctx, `SELECT metadata->>'milestone', content FROM context_blocks WHERE id = $1::uuid`, b.ID).Scan(&milestone, &content); err != nil || milestone != "v1" || content != "forge body" {
		t.Errorf("after the refusal: %q %q (%v), want the issue as pulled", milestone, content, err)
	}
}
