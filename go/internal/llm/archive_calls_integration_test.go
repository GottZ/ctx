//go:build integration

// The call archive (#680, layer 1) on the llm package's chain calls: the
// three non-streamed chat wires keep the request and the answer byte for
// byte (against a backend that echoes its key on the anthropic wire), and
// query translation, temporal normalisation and synthesis record only for a
// caller whose tenant records, with the scopes of every block the prompt
// shows and inputs that render the prompt again.
//
// External test package: internal/callarchive/record → store → llm.
//
//	go test -tags=integration ./internal/llm/ -run TestArchive -count=1 -v
package llm_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// archFix is a database, two tenants (A listed, B not) and an installed
// recorder that records every pipeline of the package.
type archFix struct {
	pool *pgxpool.Pool
	rec  *record.Recorder
	pol  atomic.Pointer[record.Policy]
	a, b string
}

func newArchFix(t *testing.T) *archFix {
	t.Helper()
	ctx := context.Background()
	f := &archFix{pool: testdb.SetupTestDB(t)}
	tenant := func(slug string, scopes ...string) string {
		tn, err := store.CreateTenant(ctx, f.pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range scopes {
			if _, err := store.AssignTenantScope(ctx, f.pool, tn.ID, s, nil); err != nil {
				t.Fatal(err)
			}
		}
		return tn.ID
	}
	f.a = tenant("arch-llm-a", "al-a1", "al-a2")
	f.b = tenant("arch-llm-b", "al-b1")
	p := record.Policy{Record: true, Tenants: map[string]bool{f.a: true},
		Pipelines:      map[string]bool{"query-translate": true, "query-temporal": true, "query-synthesize": true, "sensitivity-audit": true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1}
	f.pol.Store(&p)
	f.rec = record.New(record.Options{Pool: f.pool, Version: "test", Policy: func() record.Policy { return *f.pol.Load() }})
	record.Install(f.rec)
	callarchive.SetEnabled(func() bool { return f.pol.Load().Record })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	return f
}

// owner is a request of a caller of tenant with home scope.
func owner(tenant, home string) context.Context {
	return callarchive.WithOwner(context.Background(), callarchive.Owner{Tenant: tenant, HomeScope: home})
}

func (f *archFix) settle(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := f.rec.Settle(ctx); err != nil {
		t.Fatal(err)
	}
	if err := llmlog.Settle(ctx, f.pool); err != nil {
		t.Fatal(err)
	}
}

// block writes a block through the production write path and returns its id.
func (f *archFix) block(t *testing.T, scope, title, content string) string {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), f.pool, "learnings", title, content, nil, nil, scope, true,
		store.SensitivityWrite{Value: backends.SensInternal}, "")
	if err != nil {
		t.Fatal(err)
	}
	return b.ID
}

type archLLMRow struct {
	callID, pipeline, wire, path, sensitivity, promptID string
	scopes, blockIDs, nonces                            []string
	req, resp, inputs                                   []byte
	reqHeaders                                          []map[string]any
	headers                                             map[string]any
}

func (f *archFix) rows(t *testing.T, pipeline string) []archLLMRow {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT call_id::text, pipeline, wire, path, coalesce(sensitivity,''),
	    coalesce(prompt_id,''), scopes, coalesce(block_ids::text[], '{}'), coalesce(nonces, '{}'), request_z, response_z, inputs_z,
	    coalesce(request_headers, '[]'::jsonb), coalesce(headers, '{}'::jsonb)
	  FROM context_call_archive WHERE pipeline = $1 ORDER BY created_at, id`, pipeline)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []archLLMRow
	for rows.Next() {
		var r archLLMRow
		var reqZ, respZ, inZ []byte
		if err := rows.Scan(&r.callID, &r.pipeline, &r.wire, &r.path, &r.sensitivity, &r.promptID, &r.scopes, &r.blockIDs,
			&r.nonces, &reqZ, &respZ, &inZ, &r.reqHeaders, &r.headers); err != nil {
			t.Fatal(err)
		}
		r.req, r.resp, r.inputs = unzst(t, reqZ), unzst(t, respZ), unzst(t, inZ)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *archFix) count(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*)::int FROM context_call_archive`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// llmlogCallID is metadata.call_id of the newest llmlog row of pipeline.
func (f *archFix) llmlogCallID(t *testing.T, pipeline string) string {
	t.Helper()
	var id *string
	if err := f.pool.QueryRow(context.Background(), `SELECT metadata->>'call_id' FROM context_llm_log
	  WHERE pipeline = $1 ORDER BY created_at DESC LIMIT 1`, pipeline).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id == nil {
		return ""
	}
	return *id
}

func unzst(t *testing.T, b []byte) []byte {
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

// wireBackend answers every request with answer and keeps what it received.
type wireBackend struct {
	srv      *httptest.Server
	mu       sync.Mutex
	bodies   [][]byte
	calls    atomic.Int64
	answer   func(r *http.Request) []byte
	sentBody [][]byte
}

func newWireBackend(t *testing.T, answer func(r *http.Request) []byte, header func(w http.ResponseWriter, r *http.Request)) *wireBackend {
	t.Helper()
	b := &wireBackend{answer: answer}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		out := b.answer(r)
		b.mu.Lock()
		b.bodies = append(b.bodies, raw)
		b.sentBody = append(b.sentBody, out)
		b.mu.Unlock()
		b.calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if header != nil {
			header(w, r)
		}
		_, _ = w.Write(out)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *wireBackend) last(t *testing.T) (received, sent []byte) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.bodies) == 0 {
		t.Fatal("the backend got no call")
	}
	return b.bodies[len(b.bodies)-1], b.sentBody[len(b.sentBody)-1]
}

func seedPool(row backends.Backend) *backends.Pool {
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{row})
	return p
}

// TestArchiveWiresAreByteEqual is acceptance 2 of #680 for the three
// non-streamed chat wires: a query translation of a caller of a recording
// tenant over each wire leaves one row whose request is the body the
// backend received and whose answer is the body it sent, byte for byte. On
// the anthropic wire the backend echoes the x-api-key it got into its answer
// and into a response header: the row holds the key in the request headers,
// the answer and the response headers — the archive blanks nothing.
func TestArchiveWiresAreByteEqual(t *testing.T) {
	const key = "sk-ant-archive-0123456789abcdef"
	f := newArchFix(t)
	cases := []struct {
		wire     string
		path     string
		protocol backends.Protocol
		answer   func(r *http.Request) []byte
		header   func(w http.ResponseWriter, r *http.Request)
	}{
		{"ollama-chat", "/api/chat", backends.ProtocolOllama, func(*http.Request) []byte {
			return []byte(`{"model":"m","message":{"role":"assistant","content":"What time is it?"},"done":true,"done_reason":"stop","eval_count":5,"prompt_eval_count":9}`)
		}, nil},
		{"openai-chat", "/v1/chat/completions", backends.ProtocolOpenAI, func(*http.Request) []byte {
			return []byte(`{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"What time is it?","reasoning_content":"short"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":5}}`)
		}, nil},
		{"anthropic", "/v1/messages", backends.ProtocolAnthropic, func(r *http.Request) []byte {
			return []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"text","text":"key ` +
				r.Header.Get("X-Api-Key") + `"}],"stop_reason":"end_turn","usage":{"input_tokens":9,"output_tokens":5}}`)
		}, func(w http.ResponseWriter, r *http.Request) { w.Header().Set("X-Echo-Key", r.Header.Get("X-Api-Key")) }},
	}
	for _, c := range cases {
		t.Run(c.wire, func(t *testing.T) {
			b := newWireBackend(t, c.answer, c.header)
			row := backends.Backend{ID: c.wire, Name: c.wire, Host: b.srv.URL, Protocol: c.protocol, Model: "m",
				Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleTranslate}, NumCtx: 100000}
			if c.protocol == backends.ProtocolAnthropic {
				row.APIKey, row.APIKeyRef, row.ProviderClass = key, "anthropic-chat", backends.ProviderGeneric
			}
			before := len(f.rows(t, "query-translate"))
			if _, err := llm.TranslateQuery(owner(f.a, "al-a1"), f.pool, seedPool(row), nil, "al-a1",
				backends.SensInternal, "Wie spät ist es?", "", 0, integrationAdmission(t)); err != nil {
				t.Fatalf("TranslateQuery: %v", err)
			}
			f.settle(t)
			rows := f.rows(t, "query-translate")
			if len(rows) != before+1 {
				t.Fatalf("%d rows, want %d", len(rows), before+1)
			}
			r := rows[len(rows)-1]
			received, sent := b.last(t)
			if r.wire != c.wire || r.path != c.path {
				t.Errorf("wire %q path %q, want %q %q", r.wire, r.path, c.wire, c.path)
			}
			if string(r.req) != string(received) {
				t.Errorf("request_z is not the body the backend received:\n got %s\nwant %s", r.req, received)
			}
			if string(r.resp) != string(sent) {
				t.Errorf("response_z is not the body the backend sent:\n got %s\nwant %s", r.resp, sent)
			}
			if !slices.Equal(r.scopes, []string{"al-a1"}) || len(r.blockIDs) != 0 {
				t.Errorf("scopes %v block_ids %v, want the caller's home scope and no block", r.scopes, r.blockIDs)
			}
			if r.callID == "" || f.llmlogCallID(t, "query-translate") != r.callID {
				t.Errorf("call_id %q is not the llmlog row's %q", r.callID, f.llmlogCallID(t, "query-translate"))
			}
			if c.protocol != backends.ProtocolAnthropic {
				return
			}
			if !strings.Contains(string(r.resp), key) {
				t.Error("the answer that echoes the key does not hold it")
			}
			if vs, _ := r.headers["X-Echo-Key"].([]any); len(vs) != 1 || vs[0] != key {
				t.Errorf("response header X-Echo-Key = %v, want the key", r.headers["X-Echo-Key"])
			}
			var sentKey string
			for _, rq := range r.reqHeaders {
				hs, _ := rq["headers"].([]any)
				for _, h := range hs {
					p, _ := h.([]any)
					if len(p) == 2 && strings.EqualFold(p[0].(string), "x-api-key") {
						sentKey, _ = p[1].(string)
					}
				}
			}
			if sentKey != key {
				t.Errorf("request header x-api-key = %q in the row, want the key", sentKey)
			}
		})
	}
}

// TestArchiveQueryCallsAreTheCallersTenants is the tenant boundary of
// query translation and temporal normalisation: the prompt shows no block,
// so the caller's home scope is the row's scope and its anchor. A caller of
// the listed tenant A leaves a row; one of the unlisted tenant B and a call
// without a caller leave none — and the backend was called each time.
func TestArchiveQueryCallsAreTheCallersTenants(t *testing.T) {
	f := newArchFix(t)
	answer := `{"choices":[{"index":0,"message":{"role":"assistant","content":"{\"dates\":[]}"},"finish_reason":"stop"}]}`
	b := newWireBackend(t, func(*http.Request) []byte { return []byte(answer) }, nil)
	p := seedPool(backends.Backend{ID: "w", Name: "w", Host: b.srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
		Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleTranslate}})
	now := time.Date(2026, 12, 18, 10, 30, 0, 0, time.UTC)
	call := func(ctx context.Context) {
		t.Helper()
		if _, err := llm.TranslateQuery(ctx, f.pool, p, nil, "al-a1", backends.SensPersonal, "Was war gestern?", "", 0, integrationAdmission(t)); err != nil {
			t.Fatalf("TranslateQuery: %v", err)
		}
		if _, err := llm.NormalizeTemporal(ctx, f.pool, p, nil, "al-a1", backends.SensPersonal, "Was war gestern?", now, "", 0, integrationAdmission(t)); err != nil {
			t.Fatalf("NormalizeTemporal: %v", err)
		}
	}
	call(owner(f.a, "al-a1"))
	f.settle(t)
	for _, pipeline := range []string{"query-translate", "query-temporal"} {
		rows := f.rows(t, pipeline)
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows, want 1", pipeline, len(rows))
		}
		r := rows[0]
		if !slices.Equal(r.scopes, []string{"al-a1"}) || r.sensitivity != string(backends.SensPersonal) {
			t.Errorf("%s: scopes %v sensitivity %q", pipeline, r.scopes, r.sensitivity)
		}
		if f.llmlogCallID(t, pipeline) != r.callID {
			t.Errorf("%s: call_id is not the llmlog row's", pipeline)
		}
		var sent struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		if err := json.Unmarshal(r.req, &sent); err != nil || len(sent.Messages) != 2 {
			t.Fatalf("%s: request %s", pipeline, r.req)
		}
		var in struct {
			Query string    `json:"query"`
			Now   time.Time `json:"now"`
		}
		if err := json.Unmarshal(r.inputs, &in); err != nil {
			t.Fatal(err)
		}
		if in.Query != sent.Messages[1].Content {
			t.Errorf("%s: inputs query %q, sent %q", pipeline, in.Query, sent.Messages[1].Content)
		}
		if pipeline == "query-temporal" && llm.TemporalSystemForTest(in.Now) != sent.Messages[0].Content {
			t.Errorf("the archived clock does not render the system prompt sent")
		}
	}
	calls := b.calls.Load()
	call(owner(f.b, "al-b1"))  // tenant B is not listed
	call(context.Background()) // no caller: nothing ties the call to a tenant
	f.settle(t)
	if b.calls.Load() != calls+4 {
		t.Fatalf("the backend got %d calls, want 4 more", b.calls.Load()-calls)
	}
	if n := f.count(t); n != 2 {
		t.Errorf("%d rows, want only the 2 of tenant A's caller", n)
	}
	if s := f.rec.Stats(); s.SkippedTenant != 4 {
		t.Errorf("stats %+v, want the 4 calls skipped for their tenant", s)
	}
}

// TestArchiveTemporalJudgements: both judgements of a question's time are
// recorded with the inputs their prompt is rendered from. The one that reads
// blocks names them and their scopes, whether the prompt shows their text
// whole or its start; a block of a tenant that does not record keeps the call
// out, and a block without a known scope leaves no row.
func TestArchiveTemporalJudgements(t *testing.T) {
	f := newArchFix(t)
	policy := *f.pol.Load()
	policy.Pipelines = map[string]bool{"query-temporal-purpose": true, "query-temporal-topic": true}
	f.pol.Store(&policy)
	b := newWireBackend(t, func(*http.Request) []byte {
		return []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"A"},"finish_reason":"stop",
			"logprobs":{"content":[{"token":"A","logprob":-0.01,"top_logprobs":[{"token":"A","logprob":-0.01}]}]}}]}`)
	}, nil)
	judge := llm.TemporalJudge{DB: f.pool, QuotaScope: "al-a1", APIKeyID: attrKey, Adm: integrationAdmission(t),
		Pool: seedPool(backends.Backend{ID: "w", Name: "w", Host: b.srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
			Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleTranslate}})}
	const question = "Was wurde letzte Woche am Boot repariert?"
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	entry := func(scope, title, content string) llm.TopicEntry {
		return llm.TopicEntry{ID: f.block(t, scope, title, content), Scope: scope, Title: title, Content: content,
			Written: now.AddDate(0, 0, -5), Days: []time.Time{now.AddDate(0, 0, -6)}}
	}
	a1, a2 := entry("al-a1", "Ruderlager", "Das Ruderlager ist getauscht."), entry("al-a2", "Werft", strings.Repeat("Ein langer Bericht. ", 60))
	b1 := entry("al-b1", "Fremd", "Ein Block des Mandanten B.")
	times := llm.NormalizeTemporalRules(question, now)
	holds := func(entries ...llm.TopicEntry) {
		t.Helper()
		if ok, err := judge.HoldsTopic(owner(f.a, "al-a1"), backends.SensInternal, question, times.Dates, entries); !ok || err != nil {
			t.Fatalf("HoldsTopic: %v, %v", ok, err)
		}
	}
	if err := times.JudgePeriods(owner(f.a, "al-a1"), judge, backends.SensPersonal, question, now, 5); err != nil {
		t.Fatal(err)
	}
	holds(a1, a2)
	f.settle(t)
	for pipeline, want := range map[string]archLLMRow{
		"query-temporal-purpose": {sensitivity: string(backends.SensPersonal), promptID: "llm.temporalPurposePrompt", scopes: []string{"al-a1"}},
		"query-temporal-topic": {sensitivity: string(backends.SensInternal), promptID: "llm.temporalTopicPrompt", scopes: []string{"al-a1", "al-a2"},
			blockIDs: callarchive.SortedSet(a1.ID, a2.ID)},
	} {
		rows := f.rows(t, pipeline)
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows, want 1", pipeline, len(rows))
		}
		r := rows[0]
		if r.sensitivity != want.sensitivity || r.promptID != want.promptID || !slices.Equal(r.scopes, want.scopes) || !slices.Equal(r.blockIDs, want.blockIDs) {
			t.Errorf("%s: sensitivity %q, prompt %q, scopes %v, blocks %v; want %q, %q, %v, %v", pipeline,
				r.sensitivity, r.promptID, r.scopes, r.blockIDs, want.sensitivity, want.promptID, want.scopes, want.blockIDs)
		}
		if f.llmlogCallID(t, pipeline) != r.callID {
			t.Errorf("%s: call_id is not the llmlog row's", pipeline)
		}
		var key string
		var blocks []string
		if err := f.pool.QueryRow(t.Context(), `SELECT coalesce(api_key_id::text, ''), coalesce(block_ids::text[], '{}') FROM context_llm_log WHERE pipeline = $1`, pipeline).Scan(&key, &blocks); err != nil {
			t.Fatal(err)
		}
		if slices.Sort(blocks); key != attrKey || !slices.Equal(blocks, want.blockIDs) {
			t.Errorf("%s: the llmlog row has the caller %q and the blocks %v, want %q and %v", pipeline, key, blocks, attrKey, want.blockIDs)
		}
		var sent struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		if err := json.Unmarshal(r.req, &sent); err != nil || len(sent.Messages) != 2 {
			t.Fatalf("%s: request %s", pipeline, r.req)
		}
		if system, user, err := llm.TemporalJudgementForTest(pipeline, r.inputs); err != nil || system != sent.Messages[0].Content || user != sent.Messages[1].Content {
			t.Errorf("%s: the archived inputs render %q, %v; sent was %q", pipeline, user, err, sent.Messages[1].Content)
		}
	}
	holds(a1, b1)
	a1.Scope = ""
	holds(a1)
	f.settle(t)
	if n := f.count(t); n != 2 {
		t.Errorf("%d rows, want the 2 of the calls above alone", n)
	}
}

// TestArchiveSynthesisShowsItsSourcesScopes is the synthesis call's: the
// row names the scopes and ids of every source the prompt shows next to the
// caller's home scope, its inputs render the sent prompt again, a source of
// a tenant that does not record keeps the whole call out, and a source
// without a known scope leaves no row (the call carries no context).
func TestArchiveSynthesisShowsItsSourcesScopes(t *testing.T) {
	f := newArchFix(t)
	b := newWireBackend(t, func(*http.Request) []byte {
		return []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"Port 8080 [1]."},"finish_reason":"stop"}]}`)
	}, nil)
	p := seedPool(backends.Backend{ID: "s", Name: "s", Host: b.srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
		NumCtx: 8192, Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleSynthesis}})
	settings := llm.SynthesisSettings{ScoreThreshold: 0.001, ConfidentThreshold: 0.008, PromptVersion: llm.PromptVersionV52}
	a1 := f.block(t, "al-a1", "Port", "Der Dienst lauscht auf Port 8080.")
	a2 := f.block(t, "al-a2", "Host", "Er läuft auf dem Host gottz.")
	b1 := f.block(t, "al-b1", "Fremd", "Ein Block des Mandanten B.")
	src := func(id, scope, title, content string) llm.Source {
		return llm.Source{ID: id, Scope: scope, Title: title, Category: "learnings", Content: content, Score: 0.5, AgeDays: 1,
			Sensitivity: backends.SensInternal}
	}
	end := "2026-12-17"
	dates := []llm.TemporalDate{{Ref: "gestern", Date: "2026-12-17", End: &end}}
	synth := func(ctx context.Context, sources ...llm.Source) {
		t.Helper()
		if _, err := llm.Synthesize(ctx, f.pool, p, nil, settings, backends.SensInternal, "Auf welchem Port?", sources, dates, "", "al-a1", integrationAdmission(t)); err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
	}
	synth(owner(f.a, "al-a1"), src(a1, "al-a1", "Port", "Der Dienst lauscht auf Port 8080."), src(a2, "al-a2", "Host", "Er läuft auf dem Host gottz."))
	f.settle(t)
	rows := f.rows(t, "query-synthesize")
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	r := rows[0]
	if !slices.Equal(r.scopes, []string{"al-a1", "al-a2"}) {
		t.Errorf("scopes %v, want both sources' scopes (the home scope is one of them)", r.scopes)
	}
	want := []string{a1, a2}
	slices.Sort(want)
	if !slices.Equal(r.blockIDs, want) || len(r.nonces) != 1 {
		t.Errorf("block_ids %v nonces %v", r.blockIDs, r.nonces)
	}
	if f.llmlogCallID(t, "query-synthesize") != r.callID {
		t.Error("call_id is not the llmlog row's")
	}
	received, _ := b.last(t)
	if string(r.req) != string(received) {
		t.Error("request_z is not the body the backend received")
	}
	var in struct {
		Query         string             `json:"query"`
		TemporalDates []llm.TemporalDate `json:"temporal_dates"`
		Now           time.Time          `json:"now"`
		Renderings    map[string]struct {
			Sources []struct {
				ID, Scope, Title, Category, Content string
				Score                               float64
				AgeDays                             int `json:"age_days"`
				Untrusted                           bool
			} `json:"sources"`
			SourceCut int   `json:"source_cut"`
			Keeps     []int `json:"keeps"`
		} `json:"renderings"`
	}
	if err := json.Unmarshal(r.inputs, &in); err != nil {
		t.Fatal(err)
	}
	body, ok := in.Renderings[""]
	if !ok || len(body.Sources) != 2 {
		t.Fatalf("inputs %s", r.inputs)
	}
	var sources []llm.Source
	for _, s := range body.Sources {
		sources = append(sources, llm.Source{ID: s.ID, Scope: s.Scope, Title: s.Title, Category: s.Category, Content: s.Content,
			Score: s.Score, AgeDays: s.AgeDays, Untrusted: s.Untrusted})
	}
	system, user := llm.RenderSynthesisForTest(settings, r.nonces[0], in.Now, in.Query, sources, body.Keeps, in.TemporalDates, body.SourceCut)
	var sent struct {
		Messages []struct{ Content string } `json:"messages"`
	}
	if err := json.Unmarshal(received, &sent); err != nil || len(sent.Messages) != 2 {
		t.Fatalf("request %s", received)
	}
	if system != sent.Messages[0].Content || user != sent.Messages[1].Content {
		t.Errorf("the archived inputs do not render the prompt sent:\n system equal %v\n user equal %v", system == sent.Messages[0].Content, user == sent.Messages[1].Content)
	}

	calls := b.calls.Load()
	// A source of tenant B (as through a grant): B does not record.
	synth(owner(f.a, "al-a1"), src(a1, "al-a1", "Port", "Der Dienst lauscht auf Port 8080."), src(b1, "al-b1", "Fremd", "Ein Block des Mandanten B."))
	// A source whose scope the caller did not hand over: no call context.
	synth(owner(f.a, "al-a1"), src(a1, "", "Port", "Der Dienst lauscht auf Port 8080."))
	// A caller's call without the request's owner (the archive switched on
	// after the request began, before the fix set the owner always): its
	// blocks would anchor it, but the caller's query would lie under their
	// scopes alone. No call context.
	if _, err := llm.Synthesize(context.Background(), f.pool, p, nil, settings, backends.SensInternal, "Auf welchem Port?",
		[]llm.Source{src(a1, "al-a1", "Port", "Der Dienst lauscht auf Port 8080.")}, nil, "00000000-0000-0000-0000-0000000000cc", "al-a1",
		integrationAdmission(t)); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	f.settle(t)
	if b.calls.Load() != calls+3 {
		t.Fatalf("the backend got %d calls, want 3 more", b.calls.Load()-calls)
	}
	if n := f.count(t); n != 1 {
		t.Errorf("%d rows, want only the first call's", n)
	}
	if s := f.rec.Stats(); s.SkippedTenant != 1 || s.SkippedNoContext != 2 {
		t.Errorf("stats %+v, want one skipped for the tenant and two without a context", s)
	}
}

// TestArchiveClassifyInputsRenderThePrompt: an audit question about a block
// of the listed tenant leaves one row at credentials (the call is fixed
// there) that names the block and its scope, and whose inputs render the
// prompt the backend received byte for byte. The scheduler's audit runs are
// events' TestArchivePipelineAudit*.
func TestArchiveClassifyInputsRenderThePrompt(t *testing.T) {
	f := newArchFix(t)
	b := newWireBackend(t, func(*http.Request) []byte {
		return []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"{\"answer\":false}"},"finish_reason":"stop"}]}`)
	}, nil)
	p := seedPool(backends.Backend{ID: "c", Name: "c", Host: b.srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
		Trust: backends.TrustFull, Locality: backends.LocalityLocal, Enabled: true, Roles: []string{backends.RoleClassify}})
	const title, content = "Zugang <Router>", "Der Router lauscht auf 10.0.0.1.\nZweite Zeile & mehr."
	id := f.block(t, "al-a2", title, content)
	if _, err := llm.ClassifyBlockBool(context.Background(), f.pool, p, llm.QuestionCredentials, title, content, id, "al-a2",
		0, integrationAdmission(t)); err != nil {
		t.Fatalf("ClassifyBlockBool: %v", err)
	}
	f.settle(t)
	rows := f.rows(t, "sensitivity-audit")
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	r := rows[0]
	if !slices.Equal(r.scopes, []string{"al-a2"}) || !slices.Equal(r.blockIDs, []string{id}) || r.sensitivity != string(backends.SensCredentials) {
		t.Errorf("scopes %v block_ids %v sensitivity %q", r.scopes, r.blockIDs, r.sensitivity)
	}
	var in struct{ Question, Title, Content string }
	if err := json.Unmarshal(r.inputs, &in); err != nil {
		t.Fatal(err)
	}
	received, _ := b.last(t)
	var sent struct {
		Messages []struct{ Content string } `json:"messages"`
	}
	if err := json.Unmarshal(received, &sent); err != nil || len(sent.Messages) != 2 {
		t.Fatalf("request %s", received)
	}
	system, user := llm.ClassifyPromptForTest(in.Question, in.Title, in.Content)
	if system != sent.Messages[0].Content || user != sent.Messages[1].Content {
		t.Errorf("the archived inputs do not render the prompt sent")
	}
}
