//go:build integration

// The call archive (#680, layer 1) on the query path: every model call of
// /api/query acts for its caller (callarchive.WithOwner), and the synthesis
// row names the scope of every source it shows. On the fixture of #253 and
// #372 the caller (the default tenant, home scope private) reads a block of
// a foreign tenant through a grant: while only the caller's tenant records,
// the synthesis over the granted block writes no row — the foreign tenant
// did not switch recording on —, and once both record, the row names both
// scopes and the block.
//
//	go test -tags=integration ./internal/handler/ -run TestQueryArchivesItsCallsForTheCaller -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

func TestQueryArchivesItsCallsForTheCaller(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	ctx := context.Background()
	f, rec := bfsSetup(t), ownfNewRecorder(t)
	granted := ownfGrantedCaller(t, f)
	f.write(t, f.foreignCtx, bfsForeignTitle)
	var foreign, blockID string
	if err := f.pool.QueryRow(ctx, `SELECT tenant_id::text FROM context_tenant_scopes WHERE scope = $1`, bfsForeignScope).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT id::text FROM context_blocks WHERE title = $1`, bfsForeignTitle).Scan(&blockID); err != nil {
		t.Fatal(err)
	}

	base := bw2Config()
	base.EmbedBackfill.SyncCap = 4
	base.EmbedBackfill.Interval = 15 * time.Second
	base.Pool.DefaultQuerySensitivity = backends.SensPublic // the question names public, no request goes below this
	cs := config.NewStore(base)
	cs.SetOverlay(settings.TenantOverlay(f.pool))
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{
		{ID: "e", Name: "qa-embed", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: backends.TrustNoCredentials, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleEmbed}},
		{ID: "t", Name: "qa-translate", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleTranslate}},
		{ID: "s", Name: "qa-synthesis", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1,
			NumCtx: 8192, Roles: []string{backends.RoleSynthesis}},
	})
	h := NewQueryHandler(f.pool, ownfConfigStore{Store: cs, request: base}, bpool, nil, f.reg, snapshotTestAdmitter(t))

	pol := record.Policy{Record: true, Tenants: map[string]bool{store.DefaultTenantID: true},
		Pipelines:      map[string]bool{"query-synthesize": true, "query-translate": true, "query-temporal": true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1}
	recorder := record.New(record.Options{Pool: f.pool, Version: "test", Policy: func() record.Policy { return pol }})
	record.Install(recorder)
	callarchive.SetEnabled(func() bool { return pol.Record })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})

	query := func() {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"query": bfsForeignTitle, "synthesize": true, "sensitivity": "public"})
		req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).WithContext(granted)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.HandleQuery(w, req)
		var body map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(w.Body.String())), &body); err != nil {
			t.Fatalf("decode %q: %v", w.Body.String(), err)
		}
		if srcs, _ := body["sources"].([]any); len(srcs) == 0 || body["error_code"] != nil {
			t.Fatalf("premise: the answer synthesizes over the granted block: %v", body)
		}
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := recorder.Settle(sctx); err != nil {
			t.Fatal(err)
		}
		if err := llmlog.Settle(sctx, f.pool); err != nil {
			t.Fatal(err)
		}
	}
	type row struct {
		pipeline, callID string
		scopes, blocks   []string
	}
	rows := func() []row {
		t.Helper()
		rs, err := f.pool.Query(ctx, `SELECT pipeline, call_id::text, scopes, coalesce(block_ids::text[], '{}') FROM context_call_archive ORDER BY created_at, id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []row
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.pipeline, &r.callID, &r.scopes, &r.blocks); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}

	// Only the caller's tenant records: the synthesis shows the foreign
	// tenant's block and writes no row; a call that shows no block (the
	// translation, the temporal check, when the query takes them) is the
	// caller's alone.
	query()
	for _, r := range rows() {
		if r.pipeline == "query-synthesize" {
			t.Fatalf("a synthesis row over a block of a tenant that does not record: %+v", r)
		}
		if !slices.Equal(r.scopes, []string{"private"}) || len(r.blocks) != 0 {
			t.Errorf("%s row %+v, want the caller's home scope only", r.pipeline, r)
		}
	}
	if recorder.Stats().SkippedTenant < 1 {
		t.Errorf("stats %+v, want the synthesis skipped for the foreign tenant", recorder.Stats())
	}

	// Both record: the synthesis row names the granted scope, the caller's
	// home scope and the block, and its call id is the llmlog row's.
	pol.Tenants = map[string]bool{store.DefaultTenantID: true, foreign: true}
	query()
	var synth []row
	for _, r := range rows() {
		if r.pipeline == "query-synthesize" {
			synth = append(synth, r)
		}
	}
	if len(synth) != 1 {
		t.Fatalf("%d synthesis rows, want 1", len(synth))
	}
	if want := []string{bfsForeignScope, "private"}; !slices.Equal(synth[0].scopes, want) || !slices.Equal(synth[0].blocks, []string{blockID}) {
		t.Errorf("synthesis row scopes %v blocks %v, want %v and the granted block", synth[0].scopes, synth[0].blocks, want)
	}
	var logged string
	if err := f.pool.QueryRow(ctx, `SELECT coalesce(metadata->>'call_id','') FROM context_llm_log WHERE pipeline = 'query-synthesize' ORDER BY created_at DESC LIMIT 1`).Scan(&logged); err != nil {
		t.Fatal(err)
	}
	if logged != synth[0].callID {
		t.Errorf("llmlog call_id %q, archive %q", logged, synth[0].callID)
	}
}
