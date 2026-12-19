//go:build integration

// The call archive (#680 layer 3) on the cross-encoder rerank: the rerank
// wire keeps the request and the answer byte for byte, also from a backend
// that echoes the key it got; the row acts for the caller (the home scope
// joins the documents' scopes and anchors the call), names every scored
// document, and its inputs render the request again. A document of a tenant
// that does not record, one without a known scope, and a caller without an
// owner keep the call out — and the backend is called each time.
//
// External test package: internal/callarchive/record → store → rrf.
//
//	go test -tags=integration ./internal/rrf/ -run TestArchiveCrossEncoder -count=1 -v
package rrf_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestArchiveCrossEncoderIsByteEqualAndTheCallers(t *testing.T) {
	const key = "sk-rerank-archive-0123456789abcdef"
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tenant := func(slug string, scopes ...string) string {
		tn, err := store.CreateTenant(ctx, pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range scopes {
			if _, err := store.AssignTenantScope(ctx, pool, tn.ID, s, nil); err != nil {
				t.Fatal(err)
			}
		}
		return tn.ID
	}
	a := tenant("arch-ce-a", "ce-a1", "ce-a2", "ce-a3")
	tenant("arch-ce-b", "ce-b1")
	doc := func(scope, title, content string) rrf.SearchResult {
		b, err := store.UpsertBlock(ctx, pool, "learnings", title, content, nil, nil, scope, true,
			store.SensitivityWrite{Value: backends.SensInternal}, "")
		if err != nil {
			t.Fatal(err)
		}
		return rrf.SearchResult{ID: b.ID, Scope: scope, Title: title, Category: "learnings", Content: content, RRFScore: 0.5}
	}
	long := strings.Repeat("Ein langer Absatz über Ports. ", 100) // past the builder's cut
	docsA := []rrf.SearchResult{doc("ce-a1", "Port", "Der Dienst lauscht auf Port 8080."),
		doc("ce-a2", "Host", "Er läuft auf dem Host gottz."), doc("ce-a1", "Lang", long)}

	var mu sync.Mutex
	var received, sent [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Documents []string `json:"documents"`
		}
		_ = json.Unmarshal(raw, &req)
		results := make([]string, len(req.Documents))
		for i := range req.Documents {
			results[i] = fmt.Sprintf(`{"index":%d,"relevance_score":%g}`, i, 2.5-float64(i))
		}
		out := []byte(`{"model":"m","results":[` + strings.Join(results, ",") + `],"usage":{"prompt_tokens":11},"echo":"` +
			r.Header.Get("Authorization") + `"}`)
		mu.Lock()
		received, sent = append(received, raw), append(sent, out)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Echo-Key", r.Header.Get("Authorization"))
		_, _ = w.Write(out)
	}))
	defer srv.Close()
	row := backends.Backend{ID: "ce", Name: "ce", Host: srv.URL, Protocol: backends.Protocol("rerank"), APIKey: key,
		ProviderClass: backends.ProviderLlamaCpp, Scope: backends.GlobalScope,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}

	pol := record.Policy{Record: true, Tenants: map[string]bool{a: true}, Pipelines: map[string]bool{"query-rerank": true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1}
	rec := record.New(record.Options{Pool: pool, Policy: func() record.Policy { return pol }})
	record.Install(rec)
	callarchive.SetEnabled(func() bool { return true })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := llm.Admission{Admitter: d, Class: dispatch.ClassInteractive}
	caller := callarchive.WithOwner(ctx, callarchive.Owner{Tenant: a, HomeScope: "ce-a3"}) // a home scope none of the documents is in
	rerankOnce := func(ctx context.Context, docs []rrf.SearchResult, timeout time.Duration) rrf.RerankWire {
		t.Helper()
		_, tel, _, err := rrf.RerankCrossEncoderChain(ctx, []backends.Backend{row}, 50, 1, timeout, "Welcher Port?", docs, adm,
			backends.SensPersonal, "key-a")
		if err != nil {
			t.Fatalf("RerankCrossEncoderChain: %v", err)
		}
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := rec.Settle(sctx); err != nil {
			t.Fatal(err)
		}
		return tel
	}
	type ceRow struct {
		callID, wire, path, backend, model, sensitivity string
		scopes, blockIDs                                []string
		req, resp, inputs                               []byte
		decode                                          map[string]any
		reqHeaders                                      []map[string]any
		headers                                         map[string]any
	}
	rows := func() []ceRow {
		t.Helper()
		rs, err := pool.Query(ctx, `SELECT call_id::text, wire, path, coalesce(backend_name,''), coalesce(model,''), coalesce(sensitivity,''),
		    scopes, coalesce(block_ids::text[], '{}'), request_z, response_z, inputs_z, coalesce(decode,'{}'::jsonb),
		    coalesce(request_headers,'[]'::jsonb), coalesce(headers,'{}'::jsonb)
		  FROM context_call_archive WHERE pipeline = 'query-rerank' ORDER BY created_at, id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []ceRow
		for rs.Next() {
			var r ceRow
			var reqZ, respZ, inZ []byte
			if err := rs.Scan(&r.callID, &r.wire, &r.path, &r.backend, &r.model, &r.sensitivity, &r.scopes, &r.blockIDs,
				&reqZ, &respZ, &inZ, &r.decode, &r.reqHeaders, &r.headers); err != nil {
				t.Fatal(err)
			}
			r.req, r.resp, r.inputs = unzstCE(t, reqZ), unzstCE(t, respZ), unzstCE(t, inZ)
			out = append(out, r)
		}
		return out
	}

	// A configured deadline below rerank.Timeout (rerank.timeout) lays its
	// own context over the wire's: the attempt context stays on it.
	tel := rerankOnce(caller, docsA, 60*time.Second)
	got := rows()
	if len(got) != 1 {
		t.Fatalf("%d rows, want 1", len(got))
	}
	r := got[0]
	if r.callID == "" || r.callID != tel.CallID {
		t.Errorf("call_id %q, RerankWire.CallID %q: want the same", r.callID, tel.CallID)
	}
	mu.Lock()
	lastReq, lastSent := received[len(received)-1], sent[len(sent)-1]
	mu.Unlock()
	if r.wire != "rerank" || r.path != "/v1/rerank" || r.backend != "ce" || r.model != "m" || r.sensitivity != "personal" {
		t.Errorf("row %q %q %q %q %q", r.wire, r.path, r.backend, r.model, r.sensitivity)
	}
	if !bytes.Equal(r.req, lastReq) {
		t.Errorf("request_z is not the body the backend received:\n got %s\nwant %s", r.req, lastReq)
	}
	if !bytes.Equal(r.resp, lastSent) || !strings.Contains(string(r.resp), key) {
		t.Errorf("response_z is not the body the backend sent (with its echo of the key):\n got %s\nwant %s", r.resp, lastSent)
	}
	if vs, _ := r.headers["X-Echo-Key"].([]any); len(vs) != 1 || vs[0] != "Bearer "+key {
		t.Errorf("response header X-Echo-Key = %v, want the key", r.headers["X-Echo-Key"])
	}
	var sentKey string
	for _, rq := range r.reqHeaders {
		hs, _ := rq["headers"].([]any)
		for _, h := range hs {
			if p, _ := h.([]any); len(p) == 2 && strings.EqualFold(p[0].(string), "authorization") {
				sentKey, _ = p[1].(string)
			}
		}
	}
	if sentKey != "Bearer "+key {
		t.Errorf("request header Authorization = %q in the row, want the key", sentKey)
	}
	if !slices.Equal(r.scopes, []string{"ce-a1", "ce-a2", "ce-a3"}) {
		t.Errorf("scopes %v, want the documents' and the caller's home scope", r.scopes)
	}
	want := []string{docsA[0].ID, docsA[1].ID, docsA[2].ID}
	slices.Sort(want)
	if !slices.Equal(r.blockIDs, want) {
		t.Errorf("block_ids %v, want %v", r.blockIDs, want)
	}
	if r.decode["score_domain"] != backends.ScoreDomainAuto {
		t.Errorf("decode %v, want the row's score domain", r.decode)
	}
	// The inputs render the request again: the documents as the builder
	// builds them (title, newline, content cut at the inputs' limit).
	var in struct {
		Query        string `json:"query"`
		ContentLimit int    `json:"content_limit"`
		Docs         []struct {
			ID, Scope, Title, Content string
		} `json:"docs"`
	}
	if err := json.Unmarshal(r.inputs, &in); err != nil {
		t.Fatal(err)
	}
	if in.Docs[2].Content != long {
		t.Error("the inputs do not hold a document's whole content")
	}
	docs := make([]string, len(in.Docs))
	for i, dd := range in.Docs {
		c := []rune(dd.Content)
		if len(c) > in.ContentLimit {
			c = c[:in.ContentLimit]
		}
		docs[i] = dd.Title + "\n" + string(c)
	}
	var sentBody struct {
		Query     string   `json:"query"`
		Documents []string `json:"documents"`
	}
	if err := json.Unmarshal(lastReq, &sentBody); err != nil {
		t.Fatal(err)
	}
	if in.Query != sentBody.Query || !slices.Equal(docs, sentBody.Documents) {
		t.Errorf("the inputs render %q %q, the request carried %q %q", in.Query, docs, sentBody.Query, sentBody.Documents)
	}

	// A document of the tenant that does not record; a document without a
	// known scope; a call without an owner: no row, the backend called.
	mu.Lock()
	before := len(received)
	mu.Unlock()
	foreign := append(slices.Clone(docsA[:2]), doc("ce-b1", "Fremd", "Ein Block des Mandanten B."))
	unknown := slices.Clone(docsA)
	unknown[1].Scope = ""
	rerankOnce(caller, foreign, 0)
	if tel := rerankOnce(caller, unknown, 0); tel.CallID != "" {
		t.Errorf("a document without a known scope: call id %q, want none", tel.CallID)
	}
	if tel := rerankOnce(ctx, docsA, 0); tel.CallID != "" {
		t.Errorf("a call without an owner: call id %q, want none", tel.CallID)
	}
	if n := len(rows()); n != 1 {
		t.Errorf("%d rows, want still 1", n)
	}
	mu.Lock()
	after := len(received)
	mu.Unlock()
	if after-before != 3 {
		t.Errorf("%d backend calls, want 3 — recording must not change a call", after-before)
	}
}

func unzstCE(t *testing.T, b []byte) []byte {
	t.Helper()
	if b == nil {
		return nil
	}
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

// TestMeasureCrossEncoderArchiveRow measures what one cross-encoder call
// stores in the call archive (#680 layer 3): a full window of
// RerankCrossEncoderMaxDocs documents of 6 752 bytes each (an upper case:
// the blocks a query returned in December 2026 have a median of 2 571 and a
// mean of 5 516 bytes) cut on rune boundaries from a fixed snapshot
// of docs/operations.md (internal/callarchive/testdata/measure-corpus.txt:
// text of a natural language's compressibility that does not move with the
// documentation), against a local backend answering in llama.cpp's form
// (one index and relevance_score per document). Skipped without
// CTX_ARCHIVE_MEASURE.
//
//	CTX_ARCHIVE_MEASURE=1 go test -tags=integration ./internal/rrf/ -run TestMeasureCrossEncoderArchiveRow -count=1 -v
func TestMeasureCrossEncoderArchiveRow(t *testing.T) {
	if os.Getenv("CTX_ARCHIVE_MEASURE") == "" {
		t.Skip("CTX_ARCHIVE_MEASURE not set")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tn, err := store.CreateTenant(ctx, pool, "arch-cem", "arch-cem")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, pool, tn.ID, "cem-a1", nil); err != nil {
		t.Fatal(err)
	}
	corpus, err := os.ReadFile(filepath.Join("..", "callarchive", "testdata", "measure-corpus.txt"))
	if err != nil {
		t.Fatal(err)
	}
	docs := make([]rrf.SearchResult, rrf.RerankCrossEncoderMaxDocs)
	for i := range docs {
		content := runeWindow(corpus, i*7000, 6752)
		title := fmt.Sprintf("Block %02d of the measurement window", i)
		b, err := store.UpsertBlock(ctx, pool, "learnings", title, content, nil, nil, "cem-a1", true,
			store.SensitivityWrite{Value: backends.SensInternal}, "")
		if err != nil {
			t.Fatal(err)
		}
		docs[i] = rrf.SearchResult{ID: b.ID, Scope: "cem-a1", Title: title, Content: content, RRFScore: 0.5}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Documents []string `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		results := make([]string, len(req.Documents))
		for i := range req.Documents {
			results[i] = fmt.Sprintf(`{"index":%d,"relevance_score":%.8f}`, i, 3.1-0.137*float64(i))
		}
		w.Header().Set("Server", "llama.cpp")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, `{"model":"bge-reranker-v2-m3","object":"list","usage":{"prompt_tokens":31337,"total_tokens":31337},"results":[`+
			strings.Join(results, ",")+`]}`)
	}))
	defer srv.Close()
	row := backends.Backend{ID: "ce", Name: "herbert-rerank", Host: srv.URL, Protocol: backends.Protocol("rerank"),
		ProviderClass: backends.ProviderLlamaCpp, Scope: backends.GlobalScope,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "bge-reranker-v2-m3"}}}
	pol := record.Policy{Record: true, Tenants: map[string]bool{tn.ID: true}, Pipelines: map[string]bool{"query-rerank": true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1}
	rec := record.New(record.Options{Pool: pool, Policy: func() record.Policy { return pol }})
	record.Install(rec)
	callarchive.SetEnabled(func() bool { return true })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	caller := callarchive.WithOwner(ctx, callarchive.Owner{Tenant: tn.ID, HomeScope: "cem-a1"})
	_, tel, _, err := rrf.RerankCrossEncoderChain(caller, []backends.Backend{row}, rrf.RerankCrossEncoderMaxDocs, 1, 0,
		"wie lange hält das Archiv seine Zeilen", docs, llm.Admission{Admitter: d, Class: dispatch.ClassInteractive}, backends.SensInternal, "k")
	if err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := rec.Settle(sctx); err != nil {
		t.Fatal(err)
	}
	var reqRaw, respRaw, reqZ, respZ, inZ, hdr, reqHdr, stored int
	if err := pool.QueryRow(ctx, `SELECT request_bytes, response_bytes, octet_length(request_z), octet_length(response_z),
	    coalesce(octet_length(inputs_z),0), coalesce(octet_length(headers::text),0), coalesce(octet_length(request_headers::text),0), stored_bytes
	  FROM context_call_archive WHERE call_id = $1`, tel.CallID).Scan(&reqRaw, &respRaw, &reqZ, &respZ, &inZ, &hdr, &reqHdr, &stored); err != nil {
		t.Fatalf("the row: %v", err)
	}
	t.Logf("cross-encoder, %d documents of %d B: request %d → %d B, answer %d → %d B, inputs %d B, headers %d + %d B | stored_bytes %d",
		len(docs), len(docs[0].Content), reqRaw, reqZ, respRaw, respZ, inZ, reqHdr, hdr, stored)
}

// ceSpy is the recorder behind a tap that keeps the call context each wire
// attempt reached the recorder with (nil: none).
type ceSpy struct {
	rec *record.Recorder
	mu  sync.Mutex
	got []*callarchive.Call
}

func (s *ceSpy) Begin(ctx context.Context, w httpx.Wire, path string, body []byte) httpx.TapAttempt {
	s.mu.Lock()
	s.got = append(s.got, callarchive.CallFrom(ctx))
	s.mu.Unlock()
	return s.rec.Begin(ctx, w, path, body)
}

func (s *ceSpy) take() []*callarchive.Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.got
	s.got = nil
	return out
}

// TestArchiveCrossEncoderAdmitsBeforeItReadsTheDocuments (#748, the rule of
// #680 layer 2): a cross-encoder call the archive would refuse — its
// pipeline not listed, the caller's tenant not listed, a document of a
// tenant the recorder knows does not record, the call above
// archive.max_sensitivity — reaches the wire without a call context, so
// none of its documents is copied or marshalled for one, and its attempt
// counts under the reason as before (not as skipped_no_context); the
// backend is called each time, and an admitted call still writes its row.
func TestArchiveCrossEncoderAdmitsBeforeItReadsTheDocuments(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tenant := func(slug string, scopes ...string) string {
		tn, err := store.CreateTenant(ctx, pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range scopes {
			if _, err := store.AssignTenantScope(ctx, pool, tn.ID, s, nil); err != nil {
				t.Fatal(err)
			}
		}
		return tn.ID
	}
	a, b := tenant("arch-cea-a", "cea-a1", "cea-a2"), tenant("arch-cea-b", "cea-b1")
	doc := func(scope, title string) rrf.SearchResult {
		blk, err := store.UpsertBlock(ctx, pool, "learnings", title, "Inhalt von "+title+".", nil, nil, scope, true,
			store.SensitivityWrite{Value: backends.SensInternal}, "")
		if err != nil {
			t.Fatal(err)
		}
		return rrf.SearchResult{ID: blk.ID, Scope: scope, Title: title, Content: blk.Content, RRFScore: 0.5}
	}
	docsA := []rrf.SearchResult{doc("cea-a1", "Port"), doc("cea-a1", "Host"), doc("cea-a2", "Dienst")}
	docsB := []rrf.SearchResult{doc("cea-a1", "Port, wieder"), doc("cea-b1", "Fremd"), doc("cea-a2", "Dienst, wieder")}

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var req struct {
			Documents []string `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		results := make([]string, len(req.Documents))
		for i := range req.Documents {
			results[i] = fmt.Sprintf(`{"index":%d,"relevance_score":%g}`, i, 2.5-float64(i))
		}
		_, _ = io.WriteString(w, `{"model":"m","results":[`+strings.Join(results, ",")+`]}`)
	}))
	defer srv.Close()
	row := backends.Backend{ID: "ce", Name: "ce", Host: srv.URL, Protocol: backends.Protocol("rerank"),
		ProviderClass: backends.ProviderLlamaCpp, Scope: backends.GlobalScope,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}

	var pol atomic.Pointer[record.Policy]
	setPol := func(pipelines map[string]bool, tenants ...string) {
		p := record.Policy{Record: true, Tenants: map[string]bool{}, Pipelines: pipelines,
			MaxSensitivity: string(backends.SensPersonal), MaxBytes: 1 << 30, PipelineShare: 1}
		for _, tn := range tenants {
			p.Tenants[tn] = true
		}
		pol.Store(&p)
	}
	setPol(map[string]bool{"query-rerank": true}, a)
	rec := record.New(record.Options{Pool: pool, Policy: func() record.Policy { return *pol.Load() }})
	record.Install(rec)
	spy := &ceSpy{rec: rec}
	httpx.SetTap(spy)
	callarchive.SetEnabled(func() bool { return true })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := llm.Admission{Admitter: d, Class: dispatch.ClassInteractive}
	ownerA := callarchive.WithOwner(ctx, callarchive.Owner{Tenant: a, HomeScope: "cea-a2"})
	ownerB := callarchive.WithOwner(ctx, callarchive.Owner{Tenant: b, HomeScope: "cea-b1"})
	rows := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive WHERE pipeline = 'query-rerank'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// call reranks docs at required for the caller of cctx and reports the
	// call contexts its attempts carried and the counters' change.
	call := func(cctx context.Context, docs []rrf.SearchResult, required backends.Sensitivity) (string, []*callarchive.Call, record.Stats, record.Stats) {
		t.Helper()
		before, wired := rec.Stats(), hits.Load()
		_, tel, _, err := rrf.RerankCrossEncoderChain(cctx, []backends.Backend{row}, 50, 1, 0, "Welcher Port?", docs, adm, required, "key-a")
		if err != nil {
			t.Fatalf("RerankCrossEncoderChain: %v", err)
		}
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := rec.Settle(sctx); err != nil {
			t.Fatal(err)
		}
		if hits.Load() != wired+1 {
			t.Fatalf("the backend got %d calls, want 1 — recording must not change a call", hits.Load()-wired)
		}
		return tel.CallID, spy.take(), before, rec.Stats()
	}
	refused := func(name string, got []*callarchive.Call, id string, before, after record.Stats, counter func(record.Stats) int64) {
		t.Helper()
		for i, c := range got {
			if c != nil {
				t.Errorf("%s: attempt %d reached the wire with a call context (inputs %d B) — it was built for a call the archive refuses", name, i, len(c.Inputs))
			}
		}
		if len(got) != 1 || id != "" {
			t.Errorf("%s: %d attempts, call id %q; want one and none", name, len(got), id)
		}
		if counter(after)-counter(before) != 1 || after.SkippedNoContext != before.SkippedNoContext || after.Recorded != before.Recorded {
			t.Errorf("%s: counters %+v → %+v, want the attempt under its reason, not as no context", name, before, after)
		}
	}

	id, got, before, after := call(ownerA, docsA, backends.SensInternal)
	if len(got) != 1 || got[0] == nil || len(got[0].Inputs) == 0 || id == "" || after.Recorded != before.Recorded+1 || rows() != 1 {
		t.Fatalf("admitted: %d attempts (call %v), id %q, recorded %d → %d, %d rows; want one call with its inputs and a row",
			len(got), got, id, before.Recorded, after.Recorded, rows())
	}

	setPol(map[string]bool{"query-embed": true}, a)
	id, got, before, after = call(ownerA, docsA, backends.SensInternal)
	refused("pipeline not listed", got, id, before, after, func(s record.Stats) int64 { return s.SkippedUnlisted })
	setPol(map[string]bool{"query-rerank": true}, a)

	id, got, before, after = call(ownerA, docsA, backends.SensCredentials)
	refused("above archive.max_sensitivity", got, id, before, after, func(s record.Stats) int64 { return s.SkippedSensitivity })

	id, got, before, after = call(ownerB, docsA, backends.SensInternal)
	refused("the caller's tenant not listed", got, id, before, after, func(s record.Stats) int64 { return s.SkippedTenant })

	// A document of a tenant that does not record: the first call reads
	// its scope's tenant (the writer refuses the row), the next one knows it.
	_, _, before, after = call(ownerA, docsB, backends.SensInternal)
	if after.SkippedTenant != before.SkippedTenant+1 {
		t.Fatalf("a foreign document's first call: skipped_tenant %d → %d", before.SkippedTenant, after.SkippedTenant)
	}
	id, got, before, after = call(ownerA, docsB, backends.SensInternal)
	refused("a document of a tenant known not to record", got, id, before, after, func(s record.Stats) int64 { return s.SkippedTenant })

	if n := rows(); n != 1 {
		t.Errorf("%d rows, want still the admitted one", n)
	}
}

// runeWindow is about n bytes of b from off, both ends moved forward to the
// start of a rune: valid UTF-8 whatever the offsets.
func runeWindow(b []byte, off, n int) string {
	start := off
	for start < len(b) && !utf8.RuneStart(b[start]) {
		start++
	}
	end := min(off+n, len(b))
	for end < len(b) && !utf8.RuneStart(b[end]) {
		end++
	}
	return string(b[start:end])
}
