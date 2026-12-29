//go:build integration

// The call archive (#680 layer 3) on the query path's embed calls. The
// question's embed (query-embed) acts for the caller: its row names the
// caller's home scope and no block, is attributed to the caller's key, and
// its inputs are the question on the query side. The read path's embed
// backfill (embed-backfill) embeds a block, not the caller's text: its row
// names the block's scope and id and no caller, also when the block is a
// foreign tenant's that the caller reads through a grant — and while that
// tenant does not record, its block's embed writes no row. A question the
// cache answers makes no wire call and no row.
//
//	go test -tags=integration ./internal/handler/ -run TestQueryArchivesItsEmbedCalls -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

func TestQueryArchivesItsEmbedCalls(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	ctx := context.Background()
	f, backend := bfsSetup(t), ownfNewRecorder(t)
	granted := ownfGrantedCaller(t, f)
	var foreign string
	if err := f.pool.QueryRow(ctx, `SELECT tenant_id::text FROM context_tenant_scopes WHERE scope = $1`, bfsForeignScope).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	callerKey := AuthResultFromContext(granted).ApiKeyID

	pol := record.Policy{Record: true, Tenants: map[string]bool{store.DefaultTenantID: true},
		Pipelines:      map[string]bool{"query-embed": true, "embed-backfill": true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1}
	rec := record.New(record.Options{Pool: f.pool, Version: "test", Policy: func() record.Policy { return pol }})
	record.Install(rec)
	callarchive.SetEnabled(func() bool { return pol.Record })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	query := func() {
		t.Helper()
		ownfQuery(t, f, backend, granted, nil, true)
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := rec.Settle(sctx); err != nil {
			t.Fatal(err)
		}
		if err := llmlog.Settle(sctx, f.pool); err != nil {
			t.Fatal(err)
		}
	}
	type row struct {
		pipeline, callID, caller string
		scopes, blocks           []string
		inputs                   embed.ArchiveInputs
		logged                   int // llmlog rows of the pipeline that carry the row's call id
	}
	rows := func() []row {
		t.Helper()
		rs, err := f.pool.Query(ctx, `SELECT a.pipeline, a.call_id::text, coalesce(l.api_key_id::text, ''), a.scopes,
		    coalesce(a.block_ids::text[], '{}'), a.inputs_z,
		    (SELECT count(*)::int FROM context_llm_log c WHERE c.pipeline = a.pipeline AND c.metadata->>'call_id' = a.call_id::text)
		  FROM context_call_archive a LEFT JOIN context_llm_log l ON l.metadata->>'call_id' = a.call_id::text
		 WHERE a.pipeline IN ('query-embed', 'embed-backfill') ORDER BY a.created_at, a.id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []row
		for rs.Next() {
			var r row
			var inZ []byte
			if err := rs.Scan(&r.pipeline, &r.callID, &r.caller, &r.scopes, &r.blocks, &inZ, &r.logged); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(qaeUnz(t, inZ), &r.inputs); err != nil {
				t.Fatal(err)
			}
			// The bridge (#680): the row's call id is on exactly one llmlog row
			// of its pipeline — for the backfill too, whose row names no caller.
			if r.logged != 1 {
				t.Errorf("%s row %s: %d llmlog rows carry its call id, want 1", r.pipeline, r.callID, r.logged)
			}
			out = append(out, r)
		}
		return out
	}
	idOf := func(title string) string {
		t.Helper()
		var id string
		if err := f.pool.QueryRow(ctx, `SELECT id::text FROM context_blocks WHERE title = $1`, title).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Only the caller's tenant records: the question's embed is the
	// caller's; the caller's own pending block is embedded under its scope;
	// the foreign tenant's block is embedded too, and writes no row.
	f.write(t, f.callerCtx, bfsCallerTitle)
	f.write(t, f.foreignCtx, bfsForeignTitle)
	query()
	if !f.embedded(t, bfsCallerTitle) || !f.embedded(t, bfsForeignTitle) {
		t.Fatal("premise: the read path's backfill embeds both blocks")
	}
	got := rows()
	var qe, bf []row
	for _, r := range got {
		if r.pipeline == "query-embed" {
			qe = append(qe, r)
		} else {
			bf = append(bf, r)
		}
	}
	if len(qe) != 1 || !slices.Equal(qe[0].scopes, []string{"private"}) || len(qe[0].blocks) != 0 || qe[0].caller != callerKey {
		t.Fatalf("query-embed rows %+v, want one of the caller's home scope, no block, the caller's key", qe)
	}
	if in := qe[0].inputs; in.Side != "query" || len(in.Texts) != 1 || in.Texts[0] != bw2GoldenQuery {
		t.Errorf("query-embed inputs %+v, want the question on the query side", in)
	}
	callerBlock := idOf(bfsCallerTitle)
	if len(bf) != 1 || !slices.Equal(bf[0].scopes, []string{"private"}) || !slices.Equal(bf[0].blocks, []string{callerBlock}) || bf[0].caller != "" {
		t.Fatalf("embed-backfill rows %+v, want the caller's block alone, under its scope, no caller", bf)
	}
	if in := bf[0].inputs; in.Side != "document" || !slices.Equal(in.BlockIDs, []string{callerBlock}) || len(in.Texts) != 1 {
		t.Errorf("embed-backfill inputs %+v", in)
	}

	// Both tenants record: a new foreign block's embed names the foreign
	// scope and the block — not the caller's home scope —, and the same
	// question again is a cache hit: no wire call, no row.
	pol.Tenants = map[string]bool{store.DefaultTenantID: true, foreign: true}
	f.write(t, f.foreignCtx, bfsForeignNewer)
	query()
	got = rows()
	newer := idOf(bfsForeignNewer)
	last := got[len(qe)+len(bf):]
	if len(last) != 1 || last[0].pipeline != "embed-backfill" || !slices.Equal(last[0].scopes, []string{bfsForeignScope}) ||
		!slices.Equal(last[0].blocks, []string{newer}) {
		t.Fatalf("rows of the second query %+v, want one embed-backfill row of the foreign block under its scope alone", last)
	}
}

func qaeUnz(t *testing.T, b []byte) []byte {
	t.Helper()
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	out, err := dec.DecodeAll(b, nil)
	if err != nil {
		t.Fatalf("zstd: %v", err)
	}
	return out
}

// qaeSpy is the recorder behind a tap that keeps the call context each wire
// attempt of the pipelines it watches reached the recorder with (nil: none).
type qaeSpy struct {
	rec *record.Recorder
	mu  sync.Mutex
	got []*callarchive.Call
}

func (s *qaeSpy) Begin(ctx context.Context, w httpx.Wire, path string, body []byte) httpx.TapAttempt {
	if w == httpx.WireOllamaEmbed || w == httpx.WireOpenAIEmbed {
		s.mu.Lock()
		s.got = append(s.got, callarchive.CallFrom(ctx))
		s.mu.Unlock()
	}
	return s.rec.Begin(ctx, w, path, body)
}

func (s *qaeSpy) take() []*callarchive.Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.got
	s.got = nil
	return out
}

// qaeQuery is ownfQuery with the question and its sensitivity as
// parameters: a new question is a new wire call (the cache answers a
// repeated one).
func qaeQuery(t *testing.T, f *bfsFixture, backend *ownfRecorder, keyCtx context.Context, question, sens string) {
	t.Helper()
	base := bw2Config()
	base.EmbedBackfill.SyncCap = 4
	base.Pool.DefaultQuerySensitivity = backends.SensPublic // the question names public, no request goes below this
	cs := config.NewStore(base)
	cs.SetOverlay(settings.TenantOverlay(f.pool))
	request := *base
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{
		{ID: "e", Name: "of-embed", Host: backend.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: backends.TrustNoCredentials, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleEmbed}},
	})
	h := NewQueryHandler(f.pool, ownfConfigStore{Store: cs, request: &request}, bpool, nil, f.reg, snapshotTestAdmitter(t))
	raw, _ := json.Marshal(map[string]any{"query": question, "synthesize": false, "sensitivity": sens})
	req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).WithContext(keyCtx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleQuery(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("query: status %d, body %s", w.Code, w.Body.String())
	}
}

// TestQueryEmbedRowIsTheCallersAndAdmittedFirst (#748): the question's
// embed (query-embed) carries the query's sensitivity — a row is written
// at it, and a query above archive.max_sensitivity writes none — and the
// caller it acts for, whose own row limit (archive.rows_per_minute) it
// counts against; a call the archive refuses (its pipeline or the caller's
// tenant not listed, above the ceiling) reaches the wire without a call
// context, so its question is not marshalled for one, and counts under its
// reason as before. The backend answers every question.
func TestQueryEmbedRowIsTheCallersAndAdmittedFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	ctx := context.Background()
	f, backend := bfsSetup(t), ownfNewRecorder(t)
	second := ownfGrantedCaller(t, f) // a second key of the caller's tenant
	var foreign string
	if err := f.pool.QueryRow(ctx, `SELECT tenant_id::text FROM context_tenant_scopes WHERE scope = $1`, bfsForeignScope).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	var pol atomic.Pointer[record.Policy]
	setPol := func(mod func(*record.Policy)) {
		p := record.Policy{Record: true, Tenants: map[string]bool{store.DefaultTenantID: true},
			Pipelines:      map[string]bool{"query-embed": true},
			MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1}
		if mod != nil {
			mod(&p)
		}
		pol.Store(&p)
	}
	setPol(nil)
	var rec *record.Recorder
	var spy *qaeSpy
	install := func() {
		rec = record.New(record.Options{Pool: f.pool, Version: "test", Policy: func() record.Policy { return *pol.Load() }})
		record.Install(rec)
		spy = &qaeSpy{rec: rec}
		httpx.SetTap(spy)
	}
	install()
	callarchive.SetEnabled(func() bool { return pol.Load().Record })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	n := 0
	query := func(t *testing.T, keyCtx context.Context, sens string) ([]*callarchive.Call, record.Stats, record.Stats) {
		t.Helper()
		n++
		backend.mu.Lock()
		hits := len(backend.inputs)
		backend.mu.Unlock()
		before := rec.Stats()
		qaeQuery(t, f, backend, keyCtx, fmt.Sprintf("qae question %d", n), sens)
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := rec.Settle(sctx); err != nil {
			t.Fatal(err)
		}
		if err := llmlog.Settle(sctx, f.pool); err != nil {
			t.Fatal(err)
		}
		backend.mu.Lock()
		wired := len(backend.inputs) - hits
		backend.mu.Unlock()
		if wired != 1 {
			t.Fatalf("the backend got %d embed calls for the question, want 1", wired)
		}
		return spy.take(), before, rec.Stats()
	}
	type qrow struct{ sensitivity, caller string }
	rows := func(t *testing.T) []qrow {
		t.Helper()
		rs, err := f.pool.Query(ctx, `SELECT coalesce(a.sensitivity, ''), coalesce(l.api_key_id::text, '')
		  FROM context_call_archive a LEFT JOIN context_llm_log l ON l.metadata->>'call_id' = a.call_id::text
		 WHERE a.pipeline = 'query-embed' ORDER BY a.created_at, a.id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []qrow
		for rs.Next() {
			var r qrow
			if err := rs.Scan(&r.sensitivity, &r.caller); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	clearRows := func(t *testing.T) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, `DELETE FROM context_call_archive`); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(t *testing.T, name string, got []*callarchive.Call, before, after record.Stats, counter func(record.Stats) int64) {
		t.Helper()
		if len(got) != 1 || got[0] != nil {
			t.Errorf("%s: attempts %v, want one without a call context (none is built for a call the archive refuses)", name, got)
		}
		if counter(after)-counter(before) != 1 || after.SkippedNoContext != before.SkippedNoContext || after.Recorded != before.Recorded {
			t.Errorf("%s: counters %+v → %+v, want the attempt under its reason, not as no context", name, before, after)
		}
		if r := rows(t); len(r) != 0 {
			t.Errorf("%s: rows %+v, want none", name, r)
		}
	}

	t.Run("the row has the query's sensitivity", func(t *testing.T) {
		defer clearRows(t)
		got, _, _ := query(t, f.callerCtx, "internal")
		if len(got) != 1 || got[0] == nil || len(got[0].Inputs) == 0 {
			t.Fatalf("attempts %v, want one with a call context and its inputs", got)
		}
		r := rows(t)
		if len(r) != 1 || r[0].sensitivity != string(backends.SensInternal) || r[0].caller != AuthResultFromContext(f.callerCtx).ApiKeyID {
			t.Fatalf("rows %+v, want one at internal, the caller's", r)
		}
	})

	t.Run("above archive.max_sensitivity", func(t *testing.T) {
		defer clearRows(t)
		setPol(func(p *record.Policy) { p.MaxSensitivity = string(backends.SensPublic) })
		defer setPol(nil)
		got, before, after := query(t, f.callerCtx, "internal")
		refused(t, "above the ceiling", got, before, after, func(s record.Stats) int64 { return s.SkippedSensitivity })
	})

	t.Run("pipeline not listed", func(t *testing.T) {
		defer clearRows(t)
		setPol(func(p *record.Policy) { p.Pipelines = map[string]bool{"embed-backfill": true} })
		defer setPol(nil)
		got, before, after := query(t, f.callerCtx, "public")
		refused(t, "pipeline not listed", got, before, after, func(s record.Stats) int64 { return s.SkippedUnlisted })
	})

	t.Run("the caller's tenant not listed", func(t *testing.T) {
		defer clearRows(t)
		setPol(func(p *record.Policy) { p.Tenants = map[string]bool{foreign: true} })
		defer setPol(nil)
		got, before, after := query(t, f.callerCtx, "public")
		refused(t, "tenant not listed", got, before, after, func(s record.Stats) int64 { return s.SkippedTenant })
	})

	// The row limit is the caller's: two keys of one tenant get a row each
	// in the same minute at one row a minute; a row counted as the
	// background's would leave the second key none.
	t.Run("the row limit is the caller's", func(t *testing.T) {
		defer clearRows(t)
		setPol(func(p *record.Policy) { p.RowsPerMinute = 1 })
		defer setPol(nil)
		install() // a fresh limit
		query(t, f.callerCtx, "public")
		query(t, second, "public")
		r := rows(t)
		if len(r) != 2 || r[0].caller == r[1].caller {
			t.Fatalf("rows %+v (skipped_budget %d), want one for each key", r, rec.Stats().SkippedBudget)
		}
	})
}
