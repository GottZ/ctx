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
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// The write budget of a tenant is read from the settings rows when a key
// spends it or asks for it (settings.ReadWriteBudget). It was part of the
// cached configuration of the key's home scope, which outlived a rename of
// the row, a scope that changed its owner and one that got one, on every
// instance; which fell back to the _global value when the read of the
// tenant's rows failed; and which followed the owner of the home scope
// instead of the tenant the key is bound to (review of PR #794).
//
//	go test -tags=integration ./internal/handler/ -run 'TestWriteBudget' -count=1 -v

// wbInstance is another ctxd on the database of a: its configuration and the
// routes over pool, and settle, which hands its settings listener every
// notification sent so far, in their order.
func wbInstance(t *testing.T, a *ssAPI, direct, pool *pgxpool.Pool) (inst *ssAPI, cfg *config.Store, settle func()) {
	t.Helper()
	ctx := context.Background()
	envCfg, issues := config.FromEnv()
	if config.HasErrors(append(issues, config.Validate(envCfg)...)) {
		t.Fatalf("env fixture invalid: %v", issues)
	}
	cfg = config.NewStore(envCfg)
	cfg.SetOverlay(settings.TenantOverlay(pool))
	if err := settings.Reload(ctx, direct, cfg); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Use(Auth(pool))
	MountSettings(router, NewSettingsHandler(pool, cfg))
	router.Get("/api/whoami", NewWhoamiHandler(pool, nil).WithConfig(cfg).HandleWhoami)
	router.Post("/api/store", NewStoreHandler(pool, cfg, v11Registry(t, direct)).HandleStore)

	listener := events.NewSettingsWriteHandler(direct, cfg, nil, nil)
	lc, err := direct.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lc.Release)
	if _, err := lc.Exec(ctx, "LISTEN ctx_settings_write; LISTEN wb_settled"); err != nil {
		t.Fatal(err)
	}
	return &ssAPI{t: a.t, router: router}, cfg, func() {
		t.Helper()
		if _, err := direct.Exec(ctx, "SELECT pg_notify('wb_settled', '')"); err != nil {
			t.Fatal(err)
		}
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for {
			n, err := lc.Conn().WaitForNotification(wctx)
			if err != nil {
				t.Fatalf("no end of the notifications: %v", err)
			}
			if n.Channel == "wb_settled" {
				return
			}
			if err := listener.HandleNotification(ctx, n, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// keyIDOf is the id of the key with the plaintext key.
func (a *ssAPI) keyIDOf(key string) string {
	a.t.Helper()
	_, body := a.do(key, http.MethodGet, "/api/whoami", nil)
	var resp struct {
		ID string `json:"api_key_id"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil || resp.ID == "" {
		a.t.Fatalf("whoami: %s", body)
	}
	return resp.ID
}

// TestWriteBudgetFollowsTheRowsOnEveryInstance: what decides a budget is the
// settings rows and who owns the scopes as they are now, on the instance that
// wrote them and on one that did not. Every change is one an operator makes in
// SQL (docs/multi-tenancy.md, docs/api.md), and the second instance's
// listener has handled every notification it sent before the budget is read.
func TestWriteBudgetFollowsTheRowsOnEveryInstance(t *testing.T) {
	a, base := newSSAPI(t)
	ctx := context.Background()
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	second, _, settle := wbInstance(t, a, base.pool, base.pool)
	exec := func(stmt string, args ...any) {
		t.Helper()
		if tag, err := base.pool.Exec(ctx, stmt, args...); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("%s: %v, %v", stmt, tag, err)
		}
		settle()
	}
	budgets := func(when string, want, foreign, atSide int) {
		t.Helper()
		for name, inst := range map[string]*ssAPI{"the writing instance": a, "a second instance": second} {
			if o, m, s, f := inst.budget(tn.owner), inst.budget(tn.member), inst.budget(tn.admin), inst.budget(other.owner); o != want || m != want || s != atSide || f != foreign {
				t.Errorf("%s, %s: owner %d, member %d, the key homed at the side scope %d, the other tenant %d; want %d, %d, %d and %d",
					when, name, o, m, s, f, want, want, atSide, foreign)
			}
		}
	}

	budgets("no row", 100, 100, 100)
	a.budgetOK(tn.admin, http.MethodPut, "", 2)
	settle()
	budgets("2 at the side scope", 2, 100, 2)

	const rename = `UPDATE context_settings SET key = $2 WHERE key = $1 AND scope = $3`
	exec(rename, settings.WriteBudgetKey, "query.rate_limit_read", tn.side)
	budgets("the row renamed to another key", 100, 100, 100)
	exec(rename, "query.rate_limit_read", settings.WriteBudgetKey, tn.side)
	budgets("the row renamed back", 2, 100, 2)

	const move = `UPDATE context_settings SET scope = $2 WHERE key = $3 AND scope = $1`
	exec(move, tn.side, other.side, settings.WriteBudgetKey)
	budgets("the row moved to a scope of the other tenant", 100, 2, 100)
	exec(move, other.side, tn.side, settings.WriteBudgetKey)
	budgets("the row moved back", 2, 100, 2)

	const owner = `UPDATE context_tenant_scopes SET tenant_id = $2::uuid WHERE scope = $1`
	exec(owner, tn.side, other.id)
	budgets("the side scope given to the other tenant", 100, 2, 2)
	exec(owner, tn.side, tn.id)
	budgets("the side scope given back", 2, 100, 2)

	exec(`DELETE FROM context_settings WHERE key = $1 AND scope = $2`, settings.WriteBudgetKey, tn.side)
	budgets("the row removed", 100, 100, 100)
	exec(`INSERT INTO context_settings (key, scope, value) VALUES ($1, 'wb-loose', '3')`, settings.WriteBudgetKey)
	budgets("a row at a scope no tenant owns", 100, 100, 100)
	exec(`INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ('wb-loose', $1::uuid)`, tn.id)
	budgets("that scope given to the tenant", 3, 100, 3)

	// The budget the second instance reports is the one it refuses at.
	write := func(key, title string) int {
		t.Helper()
		code, body := second.do(key, http.MethodPost, "/api/store", map[string]any{"category": "learnings", "title": title, "content": "c"})
		if code != http.StatusOK && !strings.Contains(body, "Rate limit exceeded: max 3 writes") {
			t.Errorf("store: %d %s", code, body)
		}
		return code
	}
	for _, key := range []string{tn.member, other.owner} {
		id := a.keyIDOf(key)
		for range 3 {
			if err := store.LogAccess(ctx, base.pool, id, "", "write"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if m, f := write(tn.member, "wb member"), write(other.owner, "wb other"); m != http.StatusTooManyRequests || f != http.StatusOK {
		t.Errorf("the fourth write of a member answers %d, of the other tenant's owner %d; want 429 and 200", m, f)
	}
	exec(`DELETE FROM context_tenant_scopes WHERE scope = 'wb-loose'`)
	if m := write(tn.member, "wb member"); m != http.StatusOK {
		t.Errorf("the member's write once the scope left the tenant: %d, want 200", m)
	}
}

// wbReadFails is a query tracer that ends the reads of a tenant's budget rows
// from the from-th on (0 = none): the statement gets a context that has
// ended, as one of a request whose deadline ran out does.
type wbReadFails struct{ from, seen atomic.Int64 }

func (f *wbReadFails) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(d.SQL, "FROM context_settings r") || !strings.Contains(d.SQL, "FROM context_tenant_scopes o") {
		return ctx
	}
	if n, from := f.seen.Add(1), f.from.Load(); from == 0 || n < from {
		return ctx
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	return ended
}

func (f *wbReadFails) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// failFrom sets the first read that fails, counted from here (0 = none).
func (f *wbReadFails) failFrom(n int64) {
	f.seen.Store(0)
	f.from.Store(n)
}

// wbSurface is one write surface: call makes one write as ar and answers what
// the client reads and whether it is a refusal.
type wbSurface struct {
	name   string
	action string // the bucket of context_access_log its limit counts
	call   func(ctx context.Context, title string) (text string, refused bool)
}

// wbSurfaces are the write surfaces that spend the write budget, over pool.
// block is a block of ar's home scope that the updates and the archive name.
func wbSurfaces(t *testing.T, pool *pgxpool.Pool, cfg ConfigStore, ar *auth.AuthResult, block string) []wbSurface {
	t.Helper()
	reg := v11Registry(t, pool)
	mcfg := MCPConfig{Pool: pool, Cfg: cfg, Blocktypes: reg}
	staged := *ar
	staged.ConfirmWrites = true
	rest := func(h http.HandlerFunc, body func(title string) any) func(context.Context, string) (string, bool) {
		return func(ctx context.Context, title string) (string, bool) {
			raw, err := json.Marshal(body(title))
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/wb", bytes.NewReader(raw))
			rec := httptest.NewRecorder()
			h(rec, req.WithContext(context.WithValue(ctx, authResultKey, ar)))
			var resp struct {
				Success bool `json:"success"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			return fmt.Sprintf("%d %s", rec.Code, rec.Body.String()), rec.Code != http.StatusOK
		}
	}
	tool := func(as *auth.AuthResult, call func(ctx context.Context, title string) (*mcp.CallToolResult, any, error)) func(context.Context, string) (string, bool) {
		return func(ctx context.Context, title string) (string, bool) {
			res, _, err := call(context.WithValue(ctx, authResultKey, as), title)
			if err != nil {
				t.Fatal(err)
			}
			text := res.Content[0].(*mcp.TextContent).Text
			return text, res.IsError && !strings.HasPrefix(text, "STAGED")
		}
	}
	chatTool := func(call func(ctx context.Context, title string) (*chat.StagedWrite, string, error)) func(context.Context, string) (string, bool) {
		return func(ctx context.Context, title string) (string, bool) {
			sw, rej, err := call(context.WithValue(ctx, authResultKey, ar), title)
			if err != nil {
				return "Internal server error", true
			}
			return rej, sw == nil
		}
	}
	one := func(title string) any {
		return map[string]any{"category": "learnings", "title": title, "content": "c " + title}
	}
	runner := &chatStageRunner{pool: pool, cfg: cfg, blocktypes: reg}
	issues := NewProjectIssuesHandler(pool, reg).WithConfig(cfg)
	storeTool := func(ctx context.Context, title string) (*mcp.CallToolResult, any, error) {
		return mcpStoreHandler(mcfg)(ctx, nil, storeInput{Category: "learnings", Title: title, Content: "c " + title})
	}
	batchTool := func(ctx context.Context, title string) (*mcp.CallToolResult, any, error) {
		category, content := "learnings", "c "+title
		return mcpStoreBatchHandler(mcfg)(ctx, nil, storeBatchInput{Items: []storeBatchItemInput{{Category: &category, Title: &title, Content: &content}}})
	}
	updateTool := func(ctx context.Context, title string) (*mcp.CallToolResult, any, error) {
		return mcpUpdateHandler(mcfg)(ctx, nil, updateInput{ID: block, Title: &title})
	}
	return []wbSurface{
		{"POST /api/store", "write", rest(NewStoreHandler(pool, cfg, reg).HandleStore, one)},
		{"POST /api/store/batch", "write", rest(NewStoreHandler(pool, cfg, reg).HandleStoreBatch, func(title string) any {
			return map[string]any{"items": []any{one(title)}}
		})},
		{"manage update", "write", rest(NewManageHandler(pool, cfg, nil, nil, nil, nil, nil, reg).HandleManage, func(title string) any {
			return map[string]any{"action": "update", "id": block, "data": map[string]any{"title": title}}
		})},
		{"POST /api/ingest", ingestBucket, rest(NewIngestHandler(pool, cfg, reg).HandleIngest, func(title string) any {
			return map[string]any{"source": "wb", "chunks": []any{one(title)}}
		})},
		{"POST /api/blob/store", store.ActionBlobWrite, rest(NewBlobHandler(pool, cfg).HandleBlobStore, func(title string) any {
			return map[string]any{"category": "wb", "title": title, "filename": "a.txt", "mime_type": "text/plain", "file": "Yg=="}
		})},
		{"POST /api/digest", "digest", rest(NewDigestHandler(pool, reg, cfg).HandleDigest, one)},
		{"the project issues", "write", rest(func(w http.ResponseWriter, r *http.Request) {
			if !issues.writeRateBlocked(w, r, ar) {
				writeJSON(w, http.StatusOK, map[string]any{"success": true})
			}
		}, one)},
		{"MCP store", "write", tool(ar, storeTool)},
		{"MCP store, staged", "write", tool(&staged, storeTool)},
		{"MCP store_batch", "write", tool(ar, batchTool)},
		{"MCP store_batch, staged", "write", tool(&staged, batchTool)},
		{"MCP update", "write", tool(ar, updateTool)},
		{"MCP update, staged", "write", tool(&staged, updateTool)},
		{"MCP archive, staged", "write", tool(&staged, func(ctx context.Context, _ string) (*mcp.CallToolResult, any, error) {
			return mcpArchiveHandler(mcfg)(ctx, nil, archiveInput{ID: block})
		})},
		{"MCP blob_store", store.ActionBlobWrite, tool(ar, func(ctx context.Context, title string) (*mcp.CallToolResult, any, error) {
			return mcpBlobStoreHandler(mcfg)(ctx, nil, blobStoreInput{Category: "wb", Title: title, Filename: "b.txt", MimeType: "text/plain", Text: "b"})
		})},
		{"the chat's ctx_store", "write", chatTool(func(ctx context.Context, title string) (*chat.StagedWrite, string, error) {
			return runner.StageWrite(ctx, "learnings", title, "c "+title, nil, nil)
		})},
		{"the chat's ctx_update", "write", chatTool(func(ctx context.Context, title string) (*chat.StagedWrite, string, error) {
			return runner.StageUpdate(ctx, block, nil, &title, nil, nil, nil)
		})},
	}
}

// wbWritten counts what a write leaves behind: blocks and their versions,
// blobs, cards and bookings.
func wbWritten(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), `SELECT concat_ws(' ', (SELECT count(*) FROM context_blocks),
		(SELECT max(updated_at) FROM context_blocks), (SELECT count(*) FROM context_blobs), (SELECT count(*) FROM context_pending_writes),
		(SELECT count(*) FROM context_access_log WHERE action IN ('write', 'ingest', 'digest', $1)))`, store.ActionBlobWrite).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// wbSurfaceFixture is a tenant whose owner's row lies at its own home scope, a
// member of it homed at another one, and an instance whose reads of the
// budget rows can be made to fail.
type wbSurfaceFixture struct {
	a        *ssAPI
	inst     *ssAPI
	direct   *pgxpool.Pool
	tn       ssTenant
	fails    *wbReadFails
	member   *auth.AuthResult
	surfaces []wbSurface
}

func newWBSurfaceFixture(t *testing.T, limit int) *wbSurfaceFixture {
	t.Helper()
	ctx := context.Background()
	a, base := newSSAPI(t)
	f := &wbSurfaceFixture{a: a, direct: base.pool, tn: a.tenant("ssa"), fails: &wbReadFails{}}
	// The blob budget falls back to the write budget.
	if code, body := a.do(ssOperatorKey, http.MethodPut, "/api/settings/pool.blob_rate_limit_write", map[string]any{"value": 0}); code != http.StatusOK {
		t.Fatalf("the blob budget: %d %s", code, body)
	}
	a.budgetOK(f.tn.owner, http.MethodPut, "", limit)
	pcfg := base.pool.Config().Copy()
	pcfg.ConnConfig.Tracer = f.fails
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var cfg *config.Store
	f.inst, cfg, _ = wbInstance(t, a, base.pool, pool)
	if f.member, err = auth.Authenticate(ctx, base.pool, f.tn.member); err != nil || !f.member.IsValid {
		t.Fatalf("authenticate: %v", err)
	}
	b, err := store.UpsertBlock(ctx, base.pool, "learnings", "wb target", "c", nil, nil, f.member.HomeScope, false, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatal(err)
	}
	f.surfaces = wbSurfaces(t, pool, cfg, f.member, b.ID)
	return f
}

// TestWriteBudgetHoldsOnEveryWriteSurface: the owner's limit refuses the
// write past it on every surface that spends the budget, for a key homed at
// another scope of the tenant, and nothing is written.
func TestWriteBudgetHoldsOnEveryWriteSurface(t *testing.T) {
	f := newWBSurfaceFixture(t, 1)
	ctx := context.Background()
	for _, action := range []string{"write", ingestBucket, "digest", store.ActionBlobWrite} {
		if err := store.LogAccess(ctx, f.direct, f.member.ApiKeyID, "", action); err != nil {
			t.Fatal(err)
		}
	}
	before := wbWritten(t, f.direct)
	for i, s := range f.surfaces {
		text, refused := s.call(ctx, fmt.Sprintf("wb limit %d", i))
		if !refused || !strings.Contains(strings.ToLower(text), "rate limit exceeded") {
			t.Errorf("%s past the owner's limit answers %q, want the refusal of the limit", s.name, text)
		}
		if now := wbWritten(t, f.direct); now != before {
			t.Errorf("%s past the owner's limit wrote: %s, was %s", s.name, now, before)
			before = now
		}
	}
}

// TestWriteBudgetThatCannotBeReadIsNoBudget: when the read of the tenant's
// rows fails, the limit is not known. Every write surface refuses the write as
// it does when its count fails, with nothing written; whoami and the settings
// API fail instead of showing another value, the _global one, as the limit;
// a PUT that wrote its row does not answer success. The next request that
// reads the rows has the limit again.
func TestWriteBudgetThatCannotBeReadIsNoBudget(t *testing.T) {
	f := newWBSurfaceFixture(t, 7)
	ctx := context.Background()
	if got := f.inst.budget(f.tn.member); got != 7 {
		t.Fatalf("fixture: the member's budget is %d, want 7", got)
	}

	f.fails.failFrom(1)
	before := wbWritten(t, f.direct)
	for i, s := range f.surfaces {
		text, refused := s.call(ctx, fmt.Sprintf("wb unread %d", i))
		if !refused || !strings.Contains(strings.ToLower(text), "internal") && !strings.Contains(text, "could not persist") {
			t.Errorf("%s without a limit it can read answers %q, want a refusal", s.name, text)
		}
		if now := wbWritten(t, f.direct); now != before {
			t.Errorf("%s without a limit it can read wrote: %s, was %s", s.name, now, before)
			before = now
		}
	}
	for _, c := range []struct{ who, key, method, path string }{
		{"a member", f.tn.member, http.MethodGet, "/api/whoami"},
		{"the owner", f.tn.owner, http.MethodGet, "/api/whoami"},
		{"the owner", f.tn.owner, http.MethodGet, ssBudgetPath},
		{"the owner", f.tn.owner, http.MethodGet, "/api/settings"},
		{"the owner", f.tn.owner, http.MethodPut, ssBudgetPath},
		{"the owner", f.tn.owner, http.MethodGet, "/api/settings/" + settings.OptOutKey},
		{"the owner", f.tn.owner, http.MethodGet, "/api/settings/" + settings.ScopeFloorKey},
		{"the owner", f.tn.owner, http.MethodGet, "/api/settings/" + settings.AuditMinKey},
	} {
		if code, body := f.inst.do(c.key, c.method, c.path, map[string]any{"value": 9}); code != http.StatusInternalServerError || strings.Contains(body, "100") {
			t.Errorf("%s, %s %s without a limit to read: %d %s, want 500 and no value", c.who, c.method, c.path, code, body)
		}
	}
	if v, _ := scopeRowValue(t, f.direct, settings.WriteBudgetKey, f.tn.home); v != "7" {
		t.Errorf("a PUT that could not read the value it replaces wrote %q", v)
	}
	if code, body := f.inst.do(f.tn.owner, http.MethodGet, "/api/settings/rerank.blend_weight", nil); code != http.StatusOK {
		t.Errorf("another key: %d %s, want 200", code, body)
	}

	// Written, and only then not readable.
	f.fails.failFrom(2)
	if code, body := f.inst.do(f.tn.owner, http.MethodPut, ssBudgetPath, map[string]any{"value": 8}); code != http.StatusInternalServerError || strings.Contains(body, `"success":true`) {
		t.Errorf("a PUT whose effect could not be read: %d %s, want 500", code, body)
	}
	f.fails.failFrom(0)
	if v, _ := scopeRowValue(t, f.direct, settings.WriteBudgetKey, f.tn.home); v != "8" {
		t.Errorf("the row after it is %q, want the 8 written", v)
	}
	if got := f.inst.budget(f.tn.member); got != 8 {
		t.Errorf("the next read has %d, want 8", got)
	}
	f.fails.failFrom(1)
	if code, body := f.inst.do(f.tn.owner, http.MethodDelete, ssBudgetPath, nil); code != http.StatusInternalServerError {
		t.Errorf("a DELETE whose effect could not be read: %d %s, want 500", code, body)
	}
}

// TestWriteBudgetOfAKeyHomedInAnotherTenantsScope: the budget is that of the
// tenant a key is bound to. Of the tenant that owns its home scope only the
// row at that scope counts, as every setting there does for the key, and the
// key neither sets nor lifts that tenant's limit.
func TestWriteBudgetOfAKeyHomedInAnotherTenantsScope(t *testing.T) {
	a, base := newSSAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	const home = "ssa:memb"
	made := a.manage(ssOperatorKey, "api-key-create", map[string]any{"label": "ss-cross", "home_scope": home})
	if _, err := base.pool.Exec(context.Background(), `UPDATE context_api_keys SET tenant_id = $2::uuid, tenant_role = 'owner' WHERE id = $1::uuid`, made["id"], other.id); err != nil {
		t.Fatal(err)
	}
	cross := made["api_key"].(string)
	budgets := func(when string, wantCross, wantTenant, wantOther int) {
		t.Helper()
		if c, m, o := a.budget(cross), a.budget(tn.member), a.budget(other.owner); c != wantCross || m != wantTenant || o != wantOther {
			t.Errorf("%s: the key %d, the scope's tenant %d, the key's tenant %d; want %d, %d and %d", when, c, m, o, wantCross, wantTenant, wantOther)
		}
	}

	a.budgetOK(tn.admin, http.MethodPut, "", 1)
	budgets("the scope's tenant sets 1 at another scope", 100, 1, 100)
	a.budgetOK(other.owner, http.MethodPut, "", 7)
	budgets("the key's tenant sets 7", 7, 1, 7)
	a.budgetOK(tn.owner, http.MethodPut, "?scope="+home, 5)
	budgets("the scope's tenant sets 5 at the home scope", 5, 1, 7)
	if got := a.budgetOK(cross, http.MethodGet, "", nil); fmt.Sprint(got.Setting.Value) != "5" ||
		string(got.Setting.TenantRows) != fmt.Sprintf(`[{"scope":"%s","value":5,"in_effect":true},{"scope":"%s","value":7,"in_effect":false}]`, home, other.home) {
		t.Errorf("the key reads %v and the rows %s, want its 5, the row at its home scope and the one of its tenant", got.Setting.Value, got.Setting.TenantRows)
	}

	// Its own level is the row that holds for every key of the other tenant.
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		for _, query := range []string{"", "?scope=" + home} {
			code, body := a.do(cross, method, ssBudgetPath+query, map[string]any{"value": 300})
			if code != http.StatusForbidden || !strings.Contains(body, "belongs to another tenant") {
				t.Errorf("%s%s of the other tenant's limit: %d %s, want 403", method, query, code, body)
			}
		}
	}
	if v, _ := scopeRowValue(t, base.pool, settings.WriteBudgetKey, home); v != "5" {
		t.Errorf("the row at %s is %q, want the 5 of its tenant", home, v)
	}
	// It owns its tenant, whose rows it writes by name, and its other settings
	// stay the ones at its home scope.
	a.budgetOK(cross, http.MethodPut, "?scope="+other.home, 4)
	budgets("the key lowers its own tenant's limit", 4, 1, 4)
	if code, body := a.do(cross, http.MethodPut, "/api/settings/rerank.blend_weight", map[string]any{"value": 0.6}); code != http.StatusOK {
		t.Errorf("another key at the home scope: %d %s, want 200", code, body)
	}
}

// TestWriteBudgetRowOfAScopeThatMoves: a write of the budget at a scope that
// is being given to another tenant waits for the move and then writes
// nothing: the row holds for every key of the tenant that owns the scope now
// (review of PR #794). The move is the UPDATE an operator makes in SQL, and it
// is open when the request finds the owner. The caller names the scope (the
// owner, a server-admin) or is homed there (an admin). The same on a floor and
// on the archive's opt-out, whose rows hold for the whole tenant too. The
// answer names the move; the tenant is not being deleted.
func TestWriteBudgetRowOfAScopeThatMoves(t *testing.T) {
	a, base := newSSAPI(t)
	ctx := context.Background()
	other := a.tenant("ssb")
	const budget = settings.WriteBudgetKey
	for i, c := range []struct {
		who, method, key string
		value            any
	}{
		{"owner", http.MethodPut, budget, 5}, {"owner", http.MethodDelete, budget, 5},
		{"operator", http.MethodPut, budget, 5}, {"operator", http.MethodDelete, budget, 5},
		{"admin", http.MethodPut, budget, 5}, {"admin", http.MethodDelete, budget, 5},
		{"owner", http.MethodDelete, settings.ScopeFloorKey, `{"ssm:x":"personal"}`}, {"admin", http.MethodPut, settings.ScopeFloorKey, `{"ssm:x":"personal"}`},
		{"admin", http.MethodDelete, settings.AuditMinKey, "internal"}, {"admin", http.MethodPut, settings.OptOutKey, true},
		{"admin", http.MethodPut, "scheduler.home_scope", "ssm"}, {"admin", http.MethodDelete, "webhook.rate_limit", 5},
	} {
		tn := a.tenant(fmt.Sprintf("ssm%d", i))
		a.setting(tn.admin, http.MethodPut, c.key, "", c.value)
		held, _ := scopeRowValue(t, base.pool, c.key, tn.side)
		key, query := map[string]string{"owner": tn.owner, "operator": ssOperatorKey, "admin": tn.admin}[c.who], "?scope="+tn.side
		if c.who == "admin" {
			query = ""
		}
		tx, err := base.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE context_tenant_scopes SET tenant_id = $2::uuid WHERE scope = $1`, tn.side, other.id); err != nil {
			t.Fatal(err)
		}
		type answer struct {
			code int
			body string
		}
		done := make(chan answer, 1)
		go func() {
			code, body := a.do(key, c.method, "/api/settings/"+c.key+query, map[string]any{"value": c.value})
			done <- answer{code, body}
		}()
		// Until the write waits for the move, or answered without it.
		var got *answer
		for deadline := time.Now().Add(20 * time.Second); got == nil; time.Sleep(5 * time.Millisecond) {
			var waiting int
			if err := base.pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting > 0 {
				break
			}
			select {
			case g := <-done:
				got = &g
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s %s neither waits nor answers", c.who, c.method)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if got == nil {
			g := <-done
			got = &g
		}
		if got.code != http.StatusConflict || !strings.Contains(got.body, scopeLeftTenantMsg) || strings.Contains(got.body, "deleted") {
			t.Errorf("%s %s of %s into a scope that moved: %d %s, want 409 naming the move", c.who, c.method, c.key, got.code, got.body)
		}
		if v, _ := scopeRowValue(t, base.pool, c.key, tn.side); v != held {
			t.Errorf("%s %s of %s into a scope that moved: the row is %q, want the %s it held", c.who, c.method, c.key, v, held)
		}
	}
}

// wbBeforeAudit is a query tracer that runs then once, right before the
// history of a setting is read.
type wbBeforeAudit struct {
	then func()
	ran  atomic.Bool
}

func (h *wbBeforeAudit) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "FROM context_settings_audit a") && h.ran.CompareAndSwap(false, true) {
		h.then()
	}
	return ctx
}

func (h *wbBeforeAudit) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A GET of a named scope answers with what the tenant wrote that owned the
// scope when the caller was checked: one that moves before its history is
// read is refused, and nothing its new owner wrote is shown.
func TestWriteBudgetHistoryOfAScopeThatMoves(t *testing.T) {
	a, base := newSSAPI(t)
	ctx := context.Background()
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	a.budgetOK(tn.admin, http.MethodPut, "", 5)
	moved := &wbBeforeAudit{then: func() {
		if _, err := base.pool.Exec(ctx, `UPDATE context_tenant_scopes SET tenant_id = $2::uuid WHERE scope = $1`, tn.side, other.id); err != nil {
			t.Error(err)
		}
		a.budgetOK(other.owner, http.MethodPut, "?scope="+tn.side, 7777)
	}}
	pcfg := base.pool.Config().Copy()
	pcfg.ConnConfig.Tracer = moved
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	inst, _, _ := wbInstance(t, a, base.pool, pool)
	code, body := inst.do(tn.owner, http.MethodGet, ssBudgetPath+"?scope="+tn.side, nil)
	if !moved.ran.Load() {
		t.Fatal("fixture: the scope did not move before the history was read")
	}
	if code != http.StatusForbidden || strings.Contains(body, "7777") || !strings.Contains(body, scopeRefusedText) {
		t.Errorf("GET of a scope that moved: %d %s, want the one 403", code, body)
	}
}
