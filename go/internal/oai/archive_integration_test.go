//go:build integration

package oai_test

// The call archive's backend side of /v1 (#680 layer 4) on the real routes:
// a consumer whose requests are recorded (record_bodies) leaves one archive
// row per wire call — what ctx sent the backend and what the backend sent,
// byte for byte, against a backend that echoes its key — grouped with the
// request's recording; a consumer without the switch leaves none, also for
// a stream and a failover; a switch-off during a request leaves no row
// after it; a long stream's copy stops at the archive's memory account
// while the client gets every frame. The database is real (testdb), the
// recorder is the production one (callarchive/record), the recording store
// too (llmlog.Recordings). Tenants and consumers are written with the SQL
// of their store functions (depguard oai-isolation keeps internal/store out
// of internal/oai, tests included).
//
//	go test -tags=integration ./internal/oai/ -run 'TestArchiveGateway|TestMeasureGatewayArchive' -count=1 -v

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/testdb"
)

// archKey is the backend key every row of these tests carries; the backends
// echo it.
const archKey = "sk-gateway-archive-0123456789abcdef"

// v1Consumer is one consumer of the fixture.
type v1Consumer struct {
	id, tenant, scope string
	records           bool
}

// auth is the consumer as the door reads it (the rig's door puts it into
// the request's context).
func (c v1Consumer) auth() *auth.ConsumerAuth {
	return &auth.ConsumerAuth{ConsumerID: c.id, TenantID: c.tenant, TenantScope: c.scope, Kind: auth.KindApp, IsValid: true,
		AllModels: true, PromptSensitivity: string(backends.SensPublic), FairWeight: 1, AdmissionLane: handler.LaneUrgent,
		RecordBodies: c.records}
}

// v1Arch is a database with two tenants (A listed in archive.tenants, B
// not), four consumers and an installed recorder for the four /v1
// pipelines.
type v1Arch struct {
	pool                         *pgxpool.Pool
	rec                          *record.Recorder
	pol                          atomic.Pointer[record.Policy]
	a, b                         string
	scoped, wide, quiet, foreign v1Consumer
}

func newV1Arch(t *testing.T, opts record.Options) *v1Arch {
	t.Helper()
	ctx := context.Background()
	f := &v1Arch{pool: testdb.SetupTestDB(t)}
	tenant := func(slug string, scopes ...string) string {
		var id string
		if err := f.pool.QueryRow(ctx, `INSERT INTO context_tenants (slug, display_name) VALUES ($1, $2) RETURNING id::text`, slug, slug).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for _, s := range scopes {
			if _, err := f.pool.Exec(ctx, `INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid)`, s, id); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	consumer := func(tenant, label, scope string, records bool) v1Consumer {
		var id string
		var sc *string
		if scope != "" {
			sc = &scope
		}
		if err := f.pool.QueryRow(ctx, `INSERT INTO context_model_consumers
		    (tenant_id, label, all_models, prompt_sensitivity, fair_weight, admission_lane, tenant_scope, record_bodies)
		    VALUES ($1::uuid, $2, true, 'public', 1, 'urgent', $3, $4) RETURNING id::text`, tenant, label, sc, records).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return v1Consumer{id: id, tenant: tenant, scope: scope, records: records}
	}
	f.a = tenant("gw-arch-a", "gwa-1", "gwa-2")
	f.b = tenant("gw-arch-b", "gwb-1")
	f.scoped = consumer(f.a, "scoped", "gwa-1", true)
	f.wide = consumer(f.a, "wide", "", true)
	f.quiet = consumer(f.a, "quiet", "gwa-1", false)
	f.foreign = consumer(f.b, "foreign", "gwb-1", true)
	p := record.Policy{Record: true, Tenants: map[string]bool{f.a: true},
		Pipelines:      map[string]bool{"gateway-chat": true, "gateway-embeddings": true, "gateway-rerank": true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1}
	f.pol.Store(&p)
	opts.Pool, opts.Version = f.pool, "test"
	opts.Policy = func() record.Policy { return *f.pol.Load() }
	f.rec = record.New(opts)
	record.Install(f.rec)
	callarchive.SetEnabled(func() bool { return f.pol.Load().Record })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	return f
}

func (f *v1Arch) settle(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := f.rec.Settle(ctx); err != nil {
		t.Fatal(err)
	}
}

// switchOff sets the consumer's record_bodies off the way store.UpdateConsumer
// does: the consumer's archive gate exclusively, the row FOR UPDATE, then
// the UPDATE, in one transaction.
func (f *v1Arch) switchOff(t *testing.T, c v1Consumer) {
	t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:archive-consumer'), hashtext($1::uuid::text))`, c.id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM context_model_consumers WHERE id = $1::uuid FOR UPDATE`, c.id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE context_model_consumers SET record_bodies = false, updated_at = now() WHERE id = $1::uuid`, c.id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// archRow is one row of context_call_archive.
type archRow struct {
	callID, groupID, pipeline, wire, path, backend, model string
	try                                                   int // the attempt column
	status                                                int
	complete                                              bool
	scopes                                                []string
	req, resp, inputs                                     []byte
	decode                                                map[string]any
	reqHeaders                                            []map[string]any
	headers                                               map[string]any
}

func (f *v1Arch) rows(t *testing.T) []archRow {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT call_id::text, coalesce(group_id::text, ''), pipeline, wire, path,
	    coalesce(backend_name, ''), coalesce(model, ''), coalesce(attempt, -1), coalesce(status, 0), response_complete, scopes,
	    request_z, response_z, inputs_z, coalesce(decode, '{}'::jsonb), coalesce(request_headers, '[]'::jsonb), coalesce(headers, '{}'::jsonb)
	  FROM context_call_archive ORDER BY created_at, attempt, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []archRow
	for rows.Next() {
		var r archRow
		var try, status int16
		var reqZ, respZ, inZ []byte
		if err := rows.Scan(&r.callID, &r.groupID, &r.pipeline, &r.wire, &r.path, &r.backend, &r.model, &try, &status,
			&r.complete, &r.scopes, &reqZ, &respZ, &inZ, &r.decode, &r.reqHeaders, &r.headers); err != nil {
			t.Fatal(err)
		}
		r.try, r.status = int(try), int(status)
		r.req, r.resp, r.inputs = unzstd(t, reqZ), unzstd(t, respZ), unzstd(t, inZ)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func unzstd(t *testing.T, b []byte) []byte {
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

// recording is the newest recording of consumer c: its id and its request
// body.
func (f *v1Arch) recording(t *testing.T, c v1Consumer) (id string, body []byte, state string) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT id::text, request_body, state FROM context_llm_recordings
	  WHERE consumer_id = $1::uuid ORDER BY created_at DESC LIMIT 1`, c.id).Scan(&id, &body, &state); err != nil {
		t.Fatalf("the consumer's recording: %v", err)
	}
	return id, body, state
}

// capture is a backend that hands every request to answer, keeps what it
// received and what it sent, and echoes the key it got in a header.
type capture struct {
	srv        *httptest.Server
	mu         sync.Mutex
	got, sent  [][]byte
	hits       atomic.Int64
	answerWith func(w http.ResponseWriter, r *http.Request, body []byte) []byte
}

func newCapture(t *testing.T, answer func(w http.ResponseWriter, r *http.Request, body []byte) []byte) *capture {
	t.Helper()
	c := &capture{answerWith: answer}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.got = append(c.got, raw)
		c.mu.Unlock()
		w.Header().Set("X-Echo-Key", r.Header.Get("Authorization"))
		out := c.answerWith(w, r, raw)
		c.mu.Lock()
		c.sent = append(c.sent, out)
		c.mu.Unlock()
	}))
	t.Cleanup(c.srv.Close)
	return c
}

// of wraps a fake engine's handler: the engine answers, the capture keeps
// its bytes.
func captureOf(t *testing.T, h http.Handler) *capture {
	t.Helper()
	return newCapture(t, func(w http.ResponseWriter, r *http.Request, body []byte) []byte {
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		for k, vs := range rec.Header() {
			w.Header()[k] = vs
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return rec.Body.Bytes()
	})
}

// exchange is request i and its answer; a stream's handler returns once
// the client has left, so it waits for that (5 s at most).
func (c *capture) exchange(t *testing.T, i int) (got, sent []byte) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		c.mu.Lock()
		if i < len(c.got) && i < len(c.sent) {
			defer c.mu.Unlock()
			return c.got[i], c.sent[i]
		}
		n := len(c.sent)
		c.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("exchange %d of %d answered", i, n)
		}
	}
}

// keyed is row r with the fixture's key and its host on c.
func keyed(r backends.Backend, c *capture) backends.Backend {
	r.Host, r.APIKey = c.srv.URL, archKey
	return r
}

// chatAnswerEcho is a chat answer that carries the key it was sent.
func chatAnswerEcho(_ http.ResponseWriter, r *http.Request) []byte {
	return []byte(`{"id":"ID-CANARY","object":"chat.completion","created":1700000000,"model":"MODEL-CANARY","choices":[{"index":0,"message":{"role":"assistant","content":"key ` +
		r.Header.Get("Authorization") + `","reasoning_content":"a trace"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`)
}

// sseFrames is a stream of n content chunks, a usage chunk and [DONE].
func sseFrames(n int, pad string) []string {
	out := make([]string, 0, n+2)
	for i := range n {
		fin := "null"
		if i == n-1 {
			fin = `"stop"`
		}
		out = append(out, fmt.Sprintf(`data: {"id":"s1","object":"chat.completion.chunk","created":1700000000,"model":"MODEL-CANARY","choices":[{"index":0,"delta":{"content":"tok%d%s"},"finish_reason":%s}]}`+"\n\n", i, pad, fin))
	}
	out = append(out, `data: {"id":"s1","object":"chat.completion.chunk","created":1700000000,"model":"MODEL-CANARY","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":`+fmt.Sprint(n)+`,"total_tokens":`+fmt.Sprint(11+n)+`}}`+"\n\n",
		"data: [DONE]\n\n")
	return out
}

// sseAnswer writes frames, flushing after each, then holds the body open
// until the client leaves: a reader that reads to [DONE] has to say where
// the stream ended (httpx.StreamEnded). Before frame at, when hold is not
// nil, it signals entered and waits for hold.
func sseAnswer(frames []string, at int, entered chan<- struct{}, hold <-chan struct{}) func(w http.ResponseWriter, r *http.Request, body []byte) []byte {
	return func(w http.ResponseWriter, r *http.Request, _ []byte) []byte {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		var sent bytes.Buffer
		for i, fr := range frames {
			if hold != nil && i == at {
				entered <- struct{}{}
				select {
				case <-hold:
				case <-r.Context().Done():
					return sent.Bytes()
				}
			}
			_, _ = io.WriteString(w, fr)
			sent.WriteString(fr)
			fl.Flush()
		}
		<-r.Context().Done()
		return sent.Bytes()
	}
}

// sentHeader is the value of header name in a row's request headers.
func sentHeader(r archRow, name string) string {
	for _, rq := range r.reqHeaders {
		hs, _ := rq["headers"].([]any)
		for _, h := range hs {
			p, _ := h.([]any)
			if len(p) == 2 && strings.EqualFold(p[0].(string), name) {
				v, _ := p[1].(string)
				return v
			}
		}
	}
	return ""
}

// checkKeyed: the row holds the key in its request headers and in the
// response header the backend echoed it in — the archive blanks nothing.
func checkKeyed(t *testing.T, r archRow) {
	t.Helper()
	if v := sentHeader(r, "Authorization"); v != "Bearer "+archKey {
		t.Errorf("request header Authorization = %q in the row, want the key", v)
	}
	if vs, _ := r.headers["X-Echo-Key"].([]any); len(vs) != 1 || vs[0] != "Bearer "+archKey {
		t.Errorf("response header X-Echo-Key = %v, want the key", r.headers["X-Echo-Key"])
	}
}

// rerender is acceptance 2's other half for a chat row: the recording's
// request body (the client side: its keys and messages, parsed again) and
// the row's inputs render, over the row the attempt went to, the request
// the backend received.
func rerender(t *testing.T, recBody []byte, r archRow, row backends.Backend) {
	t.Helper()
	var client map[string]json.RawMessage
	if err := json.Unmarshal(recBody, &client); err != nil {
		t.Fatal(err)
	}
	var in struct {
		Role         string `json:"role"`
		Stream       bool   `json:"stream"`
		MaxTokens    int    `json:"max_tokens"`
		ReasoningOff bool   `json:"reasoning_off"`
		Thinking     string `json:"thinking"`
	}
	if err := json.Unmarshal(r.inputs, &in); err != nil {
		t.Fatalf("inputs %q: %v", r.inputs, err)
	}
	messages := client["messages"]
	delete(client, "messages")
	body, err := llm.BuildUpstreamBody(llm.UpstreamSpec{Client: client, Messages: messages, Role: in.Role, Stream: in.Stream,
		MaxTokens: in.MaxTokens, ReasoningOff: in.ReasoningOff, Thinking: in.Thinking}, &row)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, r.req) {
		t.Errorf("the recording and the inputs render another request:\n got %s\nwant %s", body, r.req)
	}
}

// TestArchiveGatewayWiresAreByteEqual is acceptance 2 of #680 for the /v1
// wires: a request of a recording consumer leaves one row per wire call
// whose request is the body the backend received and whose answer is the
// body the backend sent, byte for byte — a non-streamed and a streamed chat
// answer, an embeddings request of two blocks over the openai and the
// ollama wire, a rerank of two blocks — with the key the backend got and
// echoed. The rows are the consumer's (its tenant scope), grouped with the
// request's recording, under one call id the llmlog row carries; a chat
// row's inputs and the recording render the request again.
func TestArchiveGatewayWiresAreByteEqual(t *testing.T) {
	f := newV1Arch(t, record.Options{})
	rec := withRecordings(llmlog.Recordings{Pool: f.pool})

	t.Run("openai-chat-raw", func(t *testing.T) {
		c := newCapture(t, func(w http.ResponseWriter, r *http.Request, _ []byte) []byte {
			out := chatAnswerEcho(w, r)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(out)
			return out
		})
		up := newUpstream(t, "")
		row := keyed(up.row("gw-chat", backends.TrustFull, 10), c)
		rig := newChatRig(t, []backends.Backend{row}, 4, 1, rec)
		rig.ca.Store(f.scoped.auth())
		before := len(f.rows(t))
		ans := rig.post(t, `{"model":"chat","messages":[{"role":"user","content":"hello archive"}],"temperature":0.3}`)
		if ans.status != http.StatusOK {
			t.Fatalf("status %d: %s", ans.status, ans.body)
		}
		f.settle(t)
		rows := f.rows(t)[before:]
		if len(rows) != 1 {
			t.Fatalf("%d rows, want 1", len(rows))
		}
		r := rows[0]
		got, sent := c.exchange(t, 0)
		if r.wire != "openai-chat-raw" || r.path != "/v1/chat/completions" || r.pipeline != "gateway-chat" || r.try != 0 ||
			r.backend != "gw-chat" || r.model != "MODEL-CANARY" || r.status != 200 || !r.complete {
			t.Errorf("row %+v", r)
		}
		if !bytes.Equal(r.req, got) || !bytes.Equal(r.resp, sent) {
			t.Errorf("the row is not the wire:\n req  %s\n got  %s\n resp %s\n sent %s", r.req, got, r.resp, sent)
		}
		if !bytes.Contains(r.resp, []byte(archKey)) {
			t.Error("the answer that echoes the key does not hold it")
		}
		checkKeyed(t, r)
		if !slices.Equal(r.scopes, []string{"gwa-1"}) {
			t.Errorf("scopes %v, want the consumer's tenant scope", r.scopes)
		}
		recID, recBody, _ := f.recording(t, f.scoped)
		if r.groupID != recID || !strings.Contains(string(ans.body), `"chatcmpl-`+recID+`"`) {
			t.Errorf("group_id %q, recording %q: the row is not grouped with the request's recording", r.groupID, recID)
		}
		llmRows := rig.rows.all()
		if len(llmRows) == 0 || llmRows[len(llmRows)-1].Telemetry.Metadata["call_id"] != r.callID {
			t.Errorf("call_id %q is not the llmlog row's metadata.call_id", r.callID)
		}
		if r.decode["reasoning_view"] == nil {
			t.Errorf("decode %v, want the reasoning view", r.decode)
		}
		rerender(t, recBody, r, row)
	})

	t.Run("openai-chat-raw-stream", func(t *testing.T) {
		c := newCapture(t, sseAnswer(sseFrames(5, ""), -1, nil, nil))
		up := newUpstream(t, "")
		row := keyed(up.row("gw-stream", backends.TrustFull, 10), c)
		rig := newChatRig(t, []backends.Backend{row}, 4, 1, rec, withStreamSettings)
		rig.ca.Store(f.scoped.auth())
		before := len(f.rows(t))
		ans := rig.post(t, chatBody("chat", `"stream":true`, `"stream_options":{"include_usage":true}`))
		if ans.status != http.StatusOK || !strings.Contains(string(ans.body), "[DONE]") {
			t.Fatalf("status %d: %s", ans.status, ans.body)
		}
		f.settle(t)
		rows := f.rows(t)[before:]
		if len(rows) != 1 {
			t.Fatalf("%d rows, want 1", len(rows))
		}
		r := rows[0]
		got, sent := c.exchange(t, 0)
		if r.wire != "openai-chat-raw-stream" || r.status != 200 || !r.complete {
			t.Errorf("row wire %q status %d complete %v, want the stream wire, 200, whole (read to [DONE])", r.wire, r.status, r.complete)
		}
		if !bytes.Equal(r.req, got) || !bytes.Equal(r.resp, sent) {
			t.Errorf("the row is not the wire:\n resp %q\n sent %q", r.resp, sent)
		}
		checkKeyed(t, r)
		if r.decode["include_usage"] != true {
			t.Errorf("decode %v, want include_usage", r.decode)
		}
		_, recBody, _ := f.recording(t, f.scoped)
		rerender(t, recBody, r, row)
	})

	t.Run("stream-cut-short", func(t *testing.T) {
		// The relay stops at a chunk that is no JSON: the row holds the bytes
		// the reader read up to there — every byte the server sent — and says
		// it is not whole.
		frames := append(sseFrames(3, "")[:2], "data: {not json\n\n")
		c := newCapture(t, sseAnswer(frames, -1, nil, nil))
		up := newUpstream(t, "")
		rig := newChatRig(t, []backends.Backend{keyed(up.row("gw-cut", backends.TrustFull, 10), c)}, 4, 1, rec, withStreamSettings)
		rig.ca.Store(f.scoped.auth())
		before := len(f.rows(t))
		rig.post(t, chatBody("chat", `"stream":true`))
		f.settle(t)
		rows := f.rows(t)[before:]
		if len(rows) != 1 {
			t.Fatalf("%d rows, want 1", len(rows))
		}
		_, sent := c.exchange(t, 0)
		if r := rows[0]; !bytes.Equal(r.resp, sent) || r.complete {
			t.Errorf("a stream cut short: resp %q complete %v, want the bytes sent and not whole (sent %q)", r.resp, r.complete, sent)
		}
	})

	for _, p := range []struct {
		wire, path string
		protocol   backends.Protocol
	}{{"openai-embed", "/v1/embeddings", backends.ProtocolOpenAI}, {"ollama-embed", "/api/embed", backends.ProtocolOllama}} {
		t.Run(p.wire, func(t *testing.T) {
			e := newEmbedEngine(t, 8)
			c := captureOf(t, e.srv.Config.Handler)
			row := keyed(e.row("gw-"+p.wire, p.protocol, 10), c)
			rig := newEmbedRig(t, []backends.Backend{row}, 4, 1, rec)
			rig.ca.Store(f.scoped.auth())
			before := len(f.rows(t))
			ans := rig.postEmbed(t, embedBody("embsmall", embedInputs(3)))
			if ans.status != http.StatusOK {
				t.Fatalf("status %d: %s", ans.status, ans.body)
			}
			f.settle(t)
			rows := f.rows(t)[before:]
			if len(rows) != 2 {
				t.Fatalf("%d rows, want 2 (one per block)", len(rows))
			}
			recID, _, _ := f.recording(t, f.scoped)
			for i, r := range rows {
				got, sent := c.exchange(t, i)
				if r.wire != p.wire || r.path != p.path || r.pipeline != "gateway-embeddings" || r.try != i || r.status != 200 || !r.complete {
					t.Errorf("row %d: %+v", i, r)
				}
				if !bytes.Equal(r.req, got) || !bytes.Equal(r.resp, sent) {
					t.Errorf("row %d is not the wire:\n req %s\n got %s", i, r.req, got)
				}
				checkKeyed(t, r)
				if r.groupID != recID || r.callID != rows[0].callID {
					t.Errorf("row %d: group %q call %q, want the recording %q and one call", i, r.groupID, r.callID, recID)
				}
				want := [][2]float64{{0, 2}, {2, 3}}[i]
				if b, _ := r.decode["block"].([]any); len(b) != 2 || b[0] != want[0] || b[1] != want[1] {
					t.Errorf("row %d decode %v, want block %v", i, r.decode, want)
				}
			}
			checkLogCallID(t, rig.rows.all(), rows[0].callID)
		})
	}

	t.Run("rerank", func(t *testing.T) {
		e := newRerankEngine(t)
		c := captureOf(t, e.srv.Config.Handler)
		row := keyed(e.row("gw-rerank", 10), c)
		rig := newRerankRig(t, []backends.Backend{row}, 4, 1, rec)
		rig.ca.Store(f.scoped.auth())
		before := len(f.rows(t))
		ans := rig.postRerank(t, "/v1/rerank", rerankBody("rrsmall", "which one", []string{"alpha", "beta", "gamma"}))
		if ans.status != http.StatusOK {
			t.Fatalf("status %d: %s", ans.status, ans.body)
		}
		f.settle(t)
		rows := f.rows(t)[before:]
		if len(rows) != 2 {
			t.Fatalf("%d rows, want 2 (one per block)", len(rows))
		}
		recID, _, _ := f.recording(t, f.scoped)
		for i, r := range rows {
			got, sent := c.exchange(t, i)
			if r.wire != "rerank" || r.pipeline != "gateway-rerank" || r.try != i || r.status != 200 {
				t.Errorf("row %d: %+v", i, r)
			}
			if !bytes.Equal(r.req, got) || !bytes.Equal(r.resp, sent) {
				t.Errorf("row %d is not the wire:\n req %s\n got %s", i, r.req, got)
			}
			checkKeyed(t, r)
			if r.decode["score_domain"] == nil {
				t.Errorf("row %d decode %v, want the score domain", i, r.decode)
			}
			if r.groupID != recID || r.callID != rows[0].callID {
				t.Errorf("row %d: group %q call %q, want the recording %q and one call", i, r.groupID, r.callID, recID)
			}
		}
		checkLogCallID(t, rig.rows.all(), rows[0].callID)
	})
}

// checkLogCallID: the request's one llmlog row — the route hands it to
// Deps.Record, the production writer's input — carries the archive rows'
// call id as metadata.call_id, the bridge from the archive to it.
func checkLogCallID(t *testing.T, llmRows []llmlog.GatewayRow, callID string) {
	t.Helper()
	if len(llmRows) != 1 {
		t.Fatalf("%d llmlog rows, want the request's one", len(llmRows))
	}
	if callID == "" || llmRows[0].Telemetry.Metadata["call_id"] != callID {
		t.Errorf("the llmlog row's metadata.call_id is %v, want the archive rows' call id %q", llmRows[0].Telemetry.Metadata["call_id"], callID)
	}
}

// TestArchiveGatewayRowsAreTheConsumers: the row of a consumer without a
// tenant scope names every scope of its tenant; a consumer of a tenant the
// archive does not list leaves none (skipped_tenant). The answer the client
// gets is the same with the archive on and off.
func TestArchiveGatewayRowsAreTheConsumers(t *testing.T) {
	f := newV1Arch(t, record.Options{})
	c := newCapture(t, func(w http.ResponseWriter, r *http.Request, _ []byte) []byte {
		out := chatAnswerEcho(w, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
		return out
	})
	up := newUpstream(t, "")
	rig := newChatRig(t, []backends.Backend{keyed(up.row("gw-c", backends.TrustFull, 10), c)}, 4, 1, withRecordings(llmlog.Recordings{Pool: f.pool}))
	body := chatBody("chat")

	rig.ca.Store(f.wide.auth())
	on := rig.post(t, body)
	rig.ca.Store(f.foreign.auth())
	rig.post(t, body)
	f.settle(t)
	rows := f.rows(t)
	if len(rows) != 1 || !slices.Equal(rows[0].scopes, []string{"gwa-1", "gwa-2"}) {
		t.Fatalf("rows %d (scopes %v), want one under every scope of the wide consumer's tenant", len(rows), rows)
	}
	if s := f.rec.Stats(); s.SkippedTenant != 1 {
		t.Errorf("stats %+v, want one skipped_tenant (the unlisted tenant)", s)
	}

	f.pol.Store(&record.Policy{})
	rig.ca.Store(f.wide.auth())
	off := rig.post(t, body)
	if on.status != off.status || !sameAnswer(on.body, off.body) {
		t.Errorf("the answer differs with the archive on:\n on  %s\n off %s", on.body, off.body)
	}
}

// failoverPair is a chat rig over two rows: the first (the higher
// priority) answers 502 (the walk goes on), the second answers with second.
func failoverPair(t *testing.T, f *v1Arch, second func(w http.ResponseWriter, r *http.Request, body []byte) []byte, opts ...rigOption) (*chatRig, *capture, *capture) {
	t.Helper()
	bad := newCapture(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) []byte {
		out := []byte(`{"error":{"message":"upstream gone"}}`)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(out)
		return out
	})
	good := newCapture(t, second)
	up1, up2 := newUpstream(t, ""), newUpstream(t, "")
	rows := []backends.Backend{keyed(up1.row("gw-first", backends.TrustFull, 20), bad), keyed(up2.row("gw-second", backends.TrustFull, 10), good)}
	rig := newChatRig(t, rows, 4, 1, append([]rigOption{withRecordings(llmlog.Recordings{Pool: f.pool})}, opts...)...)
	return rig, bad, good
}

// TestArchiveGatewayConsumerWithoutRecordBodiesLeavesNoRow is acceptance 4
// of #680, first half, at the wire: a consumer without record_bodies leaves
// no row — a chat request, a stream, a failover, an embeddings and a rerank
// request — while every backend got its calls; each wire call counts as
// skipped_consumer, none as skipped_no_context. A request the door read
// without the switch leaves none either when the switch is on by the time
// its wire call runs: its client side is not recorded, so its backend side
// is not.
func TestArchiveGatewayConsumerWithoutRecordBodiesLeavesNoRow(t *testing.T) {
	f := newV1Arch(t, record.Options{})
	plain := func(w http.ResponseWriter, r *http.Request, _ []byte) []byte {
		out := chatAnswerEcho(w, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
		return out
	}
	quiet := f.quiet.auth()

	rig, bad, good := failoverPair(t, f, plain)
	rig.ca.Store(quiet)
	if a := rig.post(t, chatBody("chat")); a.status != http.StatusOK {
		t.Fatalf("failover: status %d: %s", a.status, a.body)
	}
	c := newCapture(t, sseAnswer(sseFrames(3, ""), -1, nil, nil))
	up := newUpstream(t, "")
	srig := newChatRig(t, []backends.Backend{keyed(up.row("gw-s", backends.TrustFull, 10), c)}, 4, 1, withStreamSettings)
	srig.ca.Store(quiet)
	if a := srig.post(t, chatBody("chat", `"stream":true`)); a.status != http.StatusOK {
		t.Fatalf("stream: status %d", a.status)
	}
	e := newEmbedEngine(t, 8)
	ec := captureOf(t, e.srv.Config.Handler)
	erig := newEmbedRig(t, []backends.Backend{keyed(e.row("gw-e", backends.ProtocolOpenAI, 10), ec)}, 4, 1)
	erig.ca.Store(quiet)
	if a := erig.postEmbed(t, embedBody("embsmall", embedInputs(3))); a.status != http.StatusOK {
		t.Fatalf("embeddings: status %d", a.status)
	}
	re := newRerankEngine(t)
	rc := captureOf(t, re.srv.Config.Handler)
	rrig := newRerankRig(t, []backends.Backend{keyed(re.row("gw-r", 10), rc)}, 4, 1)
	rrig.ca.Store(quiet)
	if a := rrig.postRerank(t, "/v1/rerank", rerankBody("rr", "q", []string{"a", "b"})); a.status != http.StatusOK {
		t.Fatalf("rerank: status %d", a.status)
	}
	// The door read the switch off; the consumer's row says on.
	unrecorded := f.scoped.auth()
	unrecorded.RecordBodies = false
	rig.ca.Store(unrecorded)
	if a := rig.post(t, chatBody("chat")); a.status != http.StatusOK {
		t.Fatalf("the door's switch off: status %d", a.status)
	}
	f.settle(t)
	if n := len(f.rows(t)); n != 0 {
		t.Errorf("a consumer without record_bodies: %d rows, want 0", n)
	}
	wires := bad.hits.Load() + good.hits.Load() + c.hits.Load() + ec.hits.Load() + rc.hits.Load()
	// 2 of the failover, 1 of the request the door read off (the first row
	// cools down after its 502 and the walk goes to the second at once), 1
	// stream, 2 embed blocks, 1 rerank.
	if wires != 7 {
		t.Fatalf("%d wire calls, want 7", wires)
	}
	if s := f.rec.Stats(); s.SkippedConsumer != wires || s.SkippedNoContext != 0 || s.Recorded != 0 {
		t.Errorf("stats %+v, want %d skipped_consumer and no skipped_no_context", s, wires)
	}
}

// TestArchiveGatewaySwitchOffDuringARequest is acceptance 4 of #680, second
// half, at the wire: record_bodies switched off (the update's statements)
// while a stream runs leaves no row of it; switched off between the two
// attempts of a failover, the first attempt's row — written before the
// switch — stays and the second leaves none. The consumer's recording of
// the client side is not touched: the request keeps the recording it was
// admitted with.
func TestArchiveGatewaySwitchOffDuringARequest(t *testing.T) {
	t.Run("stream", func(t *testing.T) {
		f := newV1Arch(t, record.Options{})
		entered, hold := make(chan struct{}, 1), make(chan struct{})
		var release sync.Once
		c := newCapture(t, sseAnswer(sseFrames(6, ""), 3, entered, hold))
		t.Cleanup(func() { release.Do(func() { close(hold) }) })
		up := newUpstream(t, "")
		rig := newChatRig(t, []backends.Backend{keyed(up.row("gw-s", backends.TrustFull, 10), c)}, 4, 1,
			withRecordings(llmlog.Recordings{Pool: f.pool}), withStreamSettings)
		rig.ca.Store(f.scoped.auth())
		done := make(chan chatAnswer, 1)
		go func() { done <- rig.post(t, chatBody("chat", `"stream":true`)) }()
		<-entered
		f.switchOff(t, f.scoped)
		release.Do(func() { close(hold) })
		if a := <-done; a.status != http.StatusOK || !strings.Contains(string(a.body), "[DONE]") {
			t.Fatalf("the stream: status %d", a.status)
		}
		f.settle(t)
		if n := len(f.rows(t)); n != 0 {
			t.Errorf("switched off during the stream: %d rows, want 0", n)
		}
		if s := f.rec.Stats(); s.SkippedConsumer != 1 || s.Recorded != 0 {
			t.Errorf("stats %+v, want one skipped_consumer", s)
		}
		if _, _, state := f.recording(t, f.scoped); state != "done" {
			t.Errorf("the client side's recording is %q, want done", state)
		}
	})

	t.Run("failover", func(t *testing.T) {
		f := newV1Arch(t, record.Options{})
		entered, hold := make(chan struct{}, 1), make(chan struct{})
		var release sync.Once
		rig, _, good := failoverPair(t, f, func(w http.ResponseWriter, r *http.Request, _ []byte) []byte {
			entered <- struct{}{}
			select {
			case <-hold:
			case <-r.Context().Done():
			}
			out := chatAnswerEcho(w, r)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(out)
			return out
		})
		t.Cleanup(func() { release.Do(func() { close(hold) }) })
		rig.ca.Store(f.scoped.auth())
		done := make(chan chatAnswer, 1)
		go func() { done <- rig.post(t, chatBody("chat")) }()
		<-entered
		// The first attempt's row is in before the switch (Settle would wait
		// for the second attempt too, which the test holds).
		waitFor(20*time.Second, func() bool { return f.rec.Stats().Recorded == 1 })
		if rows := f.rows(t); len(rows) != 1 || rows[0].status != http.StatusBadGateway || rows[0].try != 0 {
			t.Fatalf("before the switch: rows %+v, want the first attempt's", rows)
		}
		f.switchOff(t, f.scoped)
		release.Do(func() { close(hold) })
		if a := <-done; a.status != http.StatusOK {
			t.Fatalf("the failover: status %d: %s", a.status, a.body)
		}
		f.settle(t)
		rows := f.rows(t)
		if len(rows) != 1 || good.hits.Load() != 1 {
			t.Errorf("after the switch: %d rows (second backend called %d times), want the first attempt's alone", len(rows), good.hits.Load())
		}
		if s := f.rec.Stats(); s.SkippedConsumer != 1 || s.Recorded != 1 {
			t.Errorf("stats %+v, want one recorded, one skipped_consumer", s)
		}
	})
}

// TestArchiveGatewayStreamStopsAtTheAccount is acceptance 3 of #680 as far
// as the /v1 streams take part: a long stream against a small memory
// account — the copy stops at the account and the row says its answer is
// not whole (no response, response_complete false, tee_off_memory), while
// the client gets every frame of the stream.
func TestArchiveGatewayStreamStopsAtTheAccount(t *testing.T) {
	f := newV1Arch(t, record.Options{AccountBytes: 256 << 10})
	frames := sseFrames(400, strings.Repeat("x", 4000))
	c := newCapture(t, sseAnswer(frames, -1, nil, nil))
	up := newUpstream(t, "")
	rig := newChatRig(t, []backends.Backend{keyed(up.row("gw-long", backends.TrustFull, 10), c)}, 4, 1,
		withRecordings(llmlog.Recordings{Pool: f.pool}), withStreamSettings)
	rig.ca.Store(f.scoped.auth())
	a := rig.post(t, chatBody("chat", `"stream":true`))
	if a.status != http.StatusOK {
		t.Fatalf("status %d", a.status)
	}
	if n := strings.Count(string(a.body), `"tok`); n != 400 {
		t.Errorf("the client got %d content frames, want 400", n)
	}
	f.settle(t)
	rows := f.rows(t)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	got, sent := c.exchange(t, 0)
	if r := rows[0]; r.complete || r.resp != nil || !bytes.Equal(r.req, got) || r.status != 200 {
		t.Errorf("row complete %v, %d response bytes, request kept %v; want not whole, no response (%d bytes were sent)",
			r.complete, len(r.resp), bytes.Equal(r.req, got), len(sent))
	}
	if s := f.rec.Stats(); s.TeeOffMemory < 1 {
		t.Errorf("stats %+v, want tee_off_memory", s)
	}
}

// TestMeasureGatewayArchive measures what the backend side costs a /v1
// request (CTX_ARCHIVE_MEASURE=1): the latency of a chat request of a
// recording consumer with its archive row and without (archive.record off),
// ABBA over n requests each, and the bytes a row stores for a request and
// an answer of the live averages (December 2026: 14 390 and 717 bytes, of
// text like the documentation's).
func TestMeasureGatewayArchive(t *testing.T) {
	if os.Getenv("CTX_ARCHIVE_MEASURE") == "" {
		t.Skip("CTX_ARCHIVE_MEASURE not set")
	}
	f := newV1Arch(t, record.Options{})
	text := measureText(t, 14000)
	answer := `{"id":"x","object":"chat.completion","created":1700000000,"model":"MODEL-CANARY","choices":[{"index":0,"message":{"role":"assistant","content":` +
		mustJSON(text[:600]) + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":3500,"completion_tokens":150,"total_tokens":3650}}`
	c := newCapture(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) []byte {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
		return []byte(answer)
	})
	up := newUpstream(t, "")
	rig := newChatRig(t, []backends.Backend{keyed(up.row("gw-m", backends.TrustFull, 10), c)}, 8, 1, withRecordings(llmlog.Recordings{Pool: f.pool}))
	rig.ca.Store(f.scoped.auth())
	body := `{"model":"chat","messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":` + mustJSON(text) + `}]}`
	on, off := *f.pol.Load(), record.Policy{}
	const n = 200
	var with, without []time.Duration
	for i := range 4 * n {
		if (i/n)%3 == 0 { // A B B A
			f.pol.Store(&on)
		} else {
			f.pol.Store(&off)
		}
		start := time.Now()
		if a := rig.post(t, body); a.status != http.StatusOK {
			t.Fatalf("status %d", a.status)
		}
		d := time.Since(start)
		if (i/n)%3 == 0 {
			with = append(with, d)
		} else {
			without = append(without, d)
		}
	}
	f.settle(t)
	q := func(ds []time.Duration, p float64) time.Duration {
		s := slices.Clone(ds)
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		return s[int(p*float64(len(s)-1))]
	}
	var stored, reqB, respB, reqZ, respZ, hdr int64
	var rowsN int64
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*), coalesce(avg(stored_bytes),0)::bigint, coalesce(avg(request_bytes),0)::bigint,
	    coalesce(avg(response_bytes),0)::bigint, coalesce(avg(length(request_z)),0)::bigint, coalesce(avg(length(response_z)),0)::bigint,
	    coalesce(avg(length(coalesce(request_headers::text,'')) + length(coalesce(headers::text,''))),0)::bigint
	  FROM context_call_archive`).Scan(&rowsN, &stored, &reqB, &respB, &reqZ, &respZ, &hdr); err != nil {
		t.Fatal(err)
	}
	t.Logf("latency with row p50 %v p90 %v p99 %v; without p50 %v p90 %v p99 %v (n=%d each)",
		q(with, 0.5), q(with, 0.9), q(with, 0.99), q(without, 0.5), q(without, 0.9), q(without, 0.99), len(with))
	t.Logf("rows %d: stored %d B (request %d → %d B, answer %d → %d B, headers %d B)", rowsN, stored, reqB, reqZ, respB, respZ, hdr)
	// A row still queued when the block of requests with the archive on
	// ends is written after the switch to off: skipped_off, not a loss.
	t.Logf("recorder %+v", f.rec.Stats())
}

// measureText is n bytes of natural language: the documentation, read from
// the archive's measure corpus (callarchive/testdata).
func measureText(t *testing.T, n int) string {
	t.Helper()
	raw, err := os.ReadFile("../callarchive/testdata/measure-corpus.txt")
	if err != nil {
		t.Fatal(err)
	}
	s := strings.ToValidUTF8(string(raw), "")
	for len(s) < n {
		s += s
	}
	return strings.ToValidUTF8(s[:n], "")
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
