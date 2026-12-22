//go:build integration

package dream

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/fedhop"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// The call archive (#677) on the real verdict path: a block flagged by the
// guard batch is judged by RunGuardVerdicts through the dream router, the
// production wire (chatOpenAI, httpx.DoRetryOnce) and the installed recorder,
// against a backend that answers in SGLang's shape — a reasoning trace, a
// visible letter and logprobs.content with 20 alternatives per position. The
// archive must then hold everything a later replay needs: the request as the
// backend received it (thinking overlay, logprobs, the row's extra_body), the
// answer as it was sent, the builder inputs, the nonce, the decode options,
// the scopes, and the call_id of the llmlog row.
//
//	go test -tags=integration ./internal/dream/ -run TestCallArchive -count=1 -v

// sglangVerdict is a synthetic answer of the verdict's form: the trace's
// tokens, "</think>", then the letter; every position with 20 alternatives.
func sglangVerdict(letter string) []byte {
	type alt struct {
		Token   string  `json:"token"`
		Logprob float64 `json:"logprob"`
	}
	type pos struct {
		Token       string  `json:"token"`
		Logprob     float64 `json:"logprob"`
		TopLogprobs []alt   `json:"top_logprobs"`
	}
	var content []pos
	for i, tok := range []string{"N", " und", " C", " sagen", " dasselbe", ".", "</think>", "\n\n", letter} {
		p := pos{Token: tok, Logprob: -0.001 * float64(i)}
		p.TopLogprobs = append(p.TopLogprobs, alt{Token: tok, Logprob: -0.001})
		for j := 0; len(p.TopLogprobs) < 20; j++ {
			c := string(rune('A' + j))
			if c == tok {
				continue
			}
			p.TopLogprobs = append(p.TopLogprobs, alt{Token: c, Logprob: -8 - float64(j)})
		}
		content = append(content, p)
	}
	b, _ := json.Marshal(map[string]any{
		"id": "synthetic-verdict", "object": "chat.completion", "model": "synthetic-model",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message":  map[string]any{"role": "assistant", "content": letter, "reasoning_content": "N und C sagen dasselbe."},
			"logprobs": map[string]any{"content": content},
		}},
		"usage": map[string]any{"prompt_tokens": 1200, "completion_tokens": len(content)},
	})
	return b
}

// archiveTestRecorder installs a recorder that records every decide-family
// call of the default tenant, and turns it off again at the end.
func archiveTestRecorder(t *testing.T, pol record.Policy, opts record.Options) *record.Recorder {
	t.Helper()
	opts.Policy = func() record.Policy { return pol }
	rec := record.New(opts)
	record.Install(rec)
	callarchive.SetEnabled(func() bool { return pol.Record })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	return rec
}

func defaultTenantPolicy() record.Policy {
	return record.Policy{
		Record: true, Tenants: map[string]bool{store.DefaultTenantID: true},
		Pipelines:      map[string]bool{GuardVerdictPipeline: true, "dream-eval": true, "dream-recurrence": true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1,
	}
}

type archRow struct {
	callID, groupID, pipeline, wire, path, backend, model, sensitivity, promptID string
	scopes, nonces                                                               []string
	attempt                                                                      int
	status                                                                       *int
	complete                                                                     bool
	reqZ, respZ, inZ, reqKey                                                     []byte
	decode                                                                       map[string]any
	headers                                                                      map[string][]string
	reqBytes, respBytes, stored                                                  int
}

func unz(t *testing.T, b []byte) []byte {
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

func TestCallArchiveRecordsTheGuardVerdict(t *testing.T) {
	t.Run("short", func(t *testing.T) { callArchiveRecordsTheGuardVerdict(t, false) })
	t.Run("long, shown whole", func(t *testing.T) { callArchiveRecordsTheGuardVerdict(t, true) })
}

func callArchiveRecordsTheGuardVerdict(t *testing.T, long bool) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	answer := sglangVerdict("A")
	if long {
		gvLongSeed(t, pool, gvLongText(60, "Absatz"), gvLongText(60, "Abschnitt"))
		answer = bytes.Replace(answer, []byte(`"prompt_tokens":1200`), []byte(`"prompt_tokens":12000`), 1) // what reading it whole takes
	} else {
		gvSeed(t, pool)
	}

	const key = "sk-archive-test-0123456789"
	var mu sync.Mutex
	var received [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, raw)
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer)
	}))
	defer srv.Close()

	row := thinkingDreamRow(srv.URL, map[string]string{GuardVerdictPipeline: "low"})
	row.APIKey = key
	row.NumCtx = 131072
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{row})
	r := &Router{Pool: p, Admit: testAdmit()}

	rec := archiveTestRecorder(t, defaultTenantPolicy(), record.Options{Pool: pool, Version: "test"})

	st, err := RunGuardVerdicts(ctx, pool, r, blocktype.NewRegistry().Snapshot(),
		[]string{"private", "shared", "work"}, GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800})
	if err != nil {
		t.Fatalf("RunGuardVerdicts: %v", err)
	}
	t.Logf("verdict stats: %+v", st)
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rec.Settle(sctx); err != nil {
		t.Fatal(err)
	}
	if err := llmlog.Settle(sctx, pool); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	sent := append([][]byte(nil), received...)
	mu.Unlock()
	if len(sent) != 2 {
		t.Fatalf("the backend got %d calls, want 2 (both orders of the pair)", len(sent))
	}

	rows, err := pool.Query(ctx, `SELECT call_id::text, coalesce(group_id::text,''), pipeline, wire, path, backend_name, model,
	    scopes, sensitivity, prompt_id, nonces, attempt, status, response_complete, request_z, response_z, inputs_z,
	    request_key, decode, headers, request_bytes, response_bytes, stored_bytes
	  FROM context_call_archive ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []archRow
	for rows.Next() {
		var a archRow
		var attempt int16
		var status *int16
		if err := rows.Scan(&a.callID, &a.groupID, &a.pipeline, &a.wire, &a.path, &a.backend, &a.model,
			&a.scopes, &a.sensitivity, &a.promptID, &a.nonces, &attempt, &status, &a.complete, &a.reqZ, &a.respZ, &a.inZ,
			&a.reqKey, &a.decode, &a.headers, &a.reqBytes, &a.respBytes, &a.stored); err != nil {
			t.Fatal(err)
		}
		a.attempt = int(attempt)
		if status != nil {
			s := int(*status)
			a.status = &s
		}
		got = append(got, a)
	}
	rows.Close()
	if len(got) != 2 {
		t.Fatalf("archive rows = %d, want 2", len(got))
	}
	if got[0].groupID == "" || got[0].groupID != got[1].groupID {
		t.Errorf("group ids %q / %q, want one group for both orders", got[0].groupID, got[1].groupID)
	}
	for i, a := range got {
		req := unz(t, a.reqZ)
		resp := unz(t, a.respZ)
		if !bytes.Equal(req, sent[i]) {
			t.Errorf("row %d: archived request differs from the body the backend received", i)
		}
		if !bytes.Equal(resp, answer) {
			t.Errorf("row %d: archived answer differs from the bytes sent", i)
		}
		if a.status == nil || *a.status != 200 || !a.complete || a.reqBytes != len(req) || a.respBytes != len(resp) {
			t.Errorf("row %d: status %v complete %v sizes %d/%d", i, a.status, a.complete, a.reqBytes, a.respBytes)
		}
		if a.pipeline != GuardVerdictPipeline || a.wire != "openai-chat" || a.path != "/v1/chat/completions" ||
			a.backend != "dream-row" || a.model != "m" || a.promptID != promptGuardVerdict.ID {
			t.Errorf("row %d: identity %+v", i, a)
		}
		if strings.Join(a.scopes, ",") != "private" || a.sensitivity != "internal" {
			t.Errorf("row %d: scopes %v sensitivity %q", i, a.scopes, a.sensitivity)
		}
		// The parameters on the wire: the thinking overlay of the row's
		// stage for the caller, logprobs, and what the row's extra_body adds.
		var wire map[string]any
		if err := json.Unmarshal(req, &wire); err != nil {
			t.Fatal(err)
		}
		if wire["logprobs"] != true || wire["top_logprobs"] != float64(20) {
			t.Errorf("row %d: logprobs on the wire %v/%v", i, wire["logprobs"], wire["top_logprobs"])
		}
		if ctk, _ := wire["chat_template_kwargs"].(map[string]any); ctk["reasoning_effort"] != "low" {
			t.Errorf("row %d: the thinking overlay is not in the archived request: %v", i, wire["chat_template_kwargs"])
		}
		// The answer: trace and the whole logprob list.
		if !bytes.Contains(resp, []byte(`"reasoning_content"`)) || bytes.Count(resp, []byte(`"top_logprobs"`)) != 9 {
			t.Errorf("row %d: the answer lacks the trace or the logprob list", i)
		}
		// The decode options that are not on the wire.
		if a.decode["decide_after_thinking"] != true || a.decode["thinking_on"] != true || a.decode["trace_is_no_answer"] != true {
			t.Errorf("row %d: decode %v", i, a.decode)
		}
		// The nonce: in the prompt, named on the row.
		if len(a.nonces) != 1 || !bytes.Contains(req, []byte("id="+a.nonces[0])) {
			t.Errorf("row %d: nonces %v not those of the request", i, a.nonces)
		}
		// The builder inputs render the archived prompt again.
		var in guardVerdictInputs
		if err := json.Unmarshal(unz(t, a.inZ), &in); err != nil || in.N == nil || in.C == nil {
			t.Fatalf("row %d: inputs %v", i, err)
		}
		sys, usr, _, _ := guardVerdictPrompt(in.N, in.C, in.NFirst, a.nonces[0], in.Whole, in.Budget)
		msgs, _ := wire["messages"].([]any)
		if len(msgs) != 2 || msgs[0].(map[string]any)["content"] != sys || msgs[1].(map[string]any)["content"] != usr {
			t.Errorf("row %d: the archived inputs do not render the archived prompt", i)
		}
		if in.Whole != long {
			t.Errorf("row %d: whole %v, want %v", i, in.Whole, long)
		}
		if in.NFirst != (i == 0) {
			t.Errorf("row %d: n_first %v", i, in.NFirst)
		}
		// The key travels only in the request's Authorization header: it is
		// in no body (the request headers hold it, #697 —
		// TestCallArchiveRecordsTheRequestHeaders).
		for name, b := range map[string][]byte{"request": req, "response": resp, "inputs": unz(t, a.inZ)} {
			if bytes.Contains(b, []byte(key)) {
				t.Errorf("row %d: the backend key is in %s", i, name)
			}
		}
		// Every header of the answer, as it came (the archive keeps them all).
		if len(a.headers["Content-Type"]) != 1 || a.headers["Content-Type"][0] != "application/json" ||
			len(a.headers["Date"]) != 1 {
			t.Errorf("row %d: headers %v", i, a.headers)
		}
		// The bridge to the llmlog row.
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_llm_log WHERE pipeline = $1 AND metadata->>'call_id' = $2`,
			GuardVerdictPipeline, a.callID).Scan(&n); err != nil || n != 1 {
			t.Errorf("row %d: llmlog rows with call_id %s = %d (err %v), want 1", i, a.callID, n, err)
		}
	}
	if s := rec.Stats(); s.Recorded != 2 || s.Failed != 0 {
		t.Errorf("stats %+v, want 2 recorded", s)
	}
}

// TestCallArchiveSkipsAnUnlistedTenantOfABackgroundRun is acceptance 3 of
// #677 on the real verdict path: tenant A is listed, tenant B is not; a
// verdict pass with a router bound to no tenant (Router.Tenant "", the
// background's shared-only view) judges a pair of B's blocks. The backend
// gets the calls; the archive gets no row, and the recorder counts them.
func TestCallArchiveSkipsAnUnlistedTenantOfABackgroundRun(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tenantOf := func(slug, scope string) string {
		tn, err := store.CreateTenant(ctx, pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AssignTenantScope(ctx, pool, tn.ID, scope, nil); err != nil {
			t.Fatal(err)
		}
		return tn.ID
	}
	a := tenantOf("arch-dream-a", "arch-dream-a1")
	tenantOf("arch-dream-b", "arch-dream-b1")
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	const bOld, bNew = "019f0000-0000-7000-8000-0000000000b1", "019f0000-0000-7000-8000-0000000000b2"
	gvInsert(t, pool, bOld, "arch-dream-b1", "Messung B", "Die Schwelle liegt bei 0,98; gemessen am 1. Dezember.", gvVec(1), t0)
	gvInsert(t, pool, bNew, "arch-dream-b1", "Messung B neu", "Gemessen am 1. Dezember: Schwelle 0,98. Neu: 0,995.", gvVec(1), t0.Add(24*time.Hour))
	if _, err := guard.RunGuardBatch(ctx, pool, blocktype.NewRegistry().Snapshot(), 10,
		guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
		t.Fatalf("guard batch: %v", err)
	}
	gvKeep(t, pool, bOld)

	var calls atomic.Int64
	answer := sglangVerdict("C")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		_, _ = w.Write(answer)
	}))
	defer srv.Close()
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{thinkingDreamRow(srv.URL, map[string]string{GuardVerdictPipeline: "low"})})
	r := &Router{Pool: p, Admit: testAdmit()} // Tenant "": bound to no tenant

	pol := defaultTenantPolicy()
	pol.Tenants = map[string]bool{a: true}
	rec := archiveTestRecorder(t, pol, record.Options{Pool: pool})
	if _, err := RunGuardVerdicts(ctx, pool, r, blocktype.NewRegistry().Snapshot(),
		[]string{"arch-dream-b1"}, GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}); err != nil {
		t.Fatalf("RunGuardVerdicts: %v", err)
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rec.Settle(sctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() == 0 {
		t.Fatal("the backend got no call — the test would prove nothing")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d archive rows of a tenant that is not listed", n)
	}
	if s := rec.Stats(); s.SkippedTenant != calls.Load() || s.Recorded != 0 {
		t.Errorf("stats %+v, want %d skipped for the tenant", s, calls.Load())
	}
}

// TestCallArchiveScopesOfANeighbourInASecondScope is acceptance 3 of #677
// at the call site: a verdict whose prompt shows a neighbour from a second
// scope of the same tenant records both scopes (verdictScopes), so the
// tenant decision and the offboarding see every scope the prompt carries.
func TestCallArchiveScopesOfANeighbourInASecondScope(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	gvSeed(t, pool)
	// Far enough from the pair (cosine 0.6) to be no candidate, near enough
	// to be one of the neighbours the prompt lists; in the default tenant's
	// second scope.
	far := make([]float32, 1024)
	far[0], far[2] = 0.6, 0.8
	gvInsert(t, pool, "019f0000-0000-7000-8000-0000000000c1", "shared", "Lüfter Notiz", "Eine Notiz über Lüfter.", far,
		time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))

	var mu sync.Mutex
	var users []string
	answer := sglangVerdict("C")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		users = append(users, string(raw))
		mu.Unlock()
		_, _ = w.Write(answer)
	}))
	defer srv.Close()
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{thinkingDreamRow(srv.URL, map[string]string{GuardVerdictPipeline: "low"})})
	r := &Router{Pool: p, Admit: testAdmit()}
	rec := archiveTestRecorder(t, defaultTenantPolicy(), record.Options{Pool: pool})
	if _, err := RunGuardVerdicts(ctx, pool, r, blocktype.NewRegistry().Snapshot(),
		[]string{"private", "shared", "work"}, GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}); err != nil {
		t.Fatalf("RunGuardVerdicts: %v", err)
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rec.Settle(sctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(users) != 1 || !strings.Contains(users[0], "Lüfter Notiz") {
		t.Fatalf("calls %d; the prompt does not show the neighbour of the second scope — the test would prove nothing", len(users))
	}
	var scopes []string
	if err := pool.QueryRow(ctx, `SELECT scopes FROM context_call_archive`).Scan(&scopes); err != nil {
		t.Fatal(err)
	}
	if strings.Join(scopes, ",") != "private,shared" {
		t.Errorf("scopes %v, want both scopes the prompt shows: private,shared", scopes)
	}
}

// TestCallArchivePromptIdentityPerAttempt (review of #689, bot Nr. 21): the
// prompt columns of a row name what THIS attempt sent. The chain picks the
// wording per backend row (a model_map entry's prompts), so a dream-eval
// decide on a row that picks none-by-default sends that variant and its row
// says so, with the variant's own version; a fallback from that row to one
// without a pick sends the body, and that attempt's row names the body
// again. The call site stamps the body's identity once per call — without
// the attempt's own, every row would name the body.
func TestCallArchivePromptIdentityPerAttempt(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	const srcID, candID = "019f0000-0000-7000-8000-0000000021a1", "019f0000-0000-7000-8000-0000000021a2"
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	gvInsert(t, pool, srcID, "private", "Quelle", "Die Schwelle liegt bei 0,98.", gvVec(2), t0)
	gvInsert(t, pool, candID, "private", "Kandidat", "Gemessen: Schwelle 0,98.", gvVec(3), t0)
	src := BlockInfo{ID: srcID, Title: "Quelle", Content: "Die Schwelle liegt bei 0,98.", Scope: "private", Sensitivity: backends.SensInternal}
	cand := BlockInfo{ID: candID, Title: "Kandidat", Content: "Gemessen: Schwelle 0,98.", Scope: "private", Sensitivity: backends.SensInternal}

	// Body and variant changed on one day and share its version since; the
	// body gets another for this test, so a row says whose version it carries.
	stamped := promptDecideEval
	promptDecideEval.Version = "the-body"
	t.Cleanup(func() { promptDecideEval = stamped })
	variant, ok := prompts.LookupVariant(promptDecideEval.ID, "none-by-default")
	if !ok || variant.Version == promptDecideEval.Version {
		t.Fatalf("fixture: variant %+v (found %v) must have a version of its own beside the body's %s", variant, ok, promptDecideEval.Version)
	}
	var calls atomic.Int64
	// A decide's answer: the bare letter, its logprobs with the runner-up.
	answer := []byte(`{"id":"synthetic-decide","object":"chat.completion","model":"m","choices":[{"index":0,"finish_reason":"length",
	  "message":{"role":"assistant","content":"E"},
	  "logprobs":{"content":[{"token":"E","logprob":-0.105,"top_logprobs":[{"token":"E","logprob":-0.105},{"token":"D","logprob":-2.303}]}]}}],
	  "usage":{"prompt_tokens":100,"completion_tokens":1}}`)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer)
	}))
	defer up.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	row := func(name, host string, prio int, picks map[string]string) backends.Backend {
		return backends.Backend{ID: name, Name: name, Host: host, Protocol: backends.ProtocolOpenAI,
			Trust: backends.TrustFull, Locality: "lan", Roles: []string{backends.RoleDream}, Priority: prio, Enabled: true,
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "m-" + name, Params: map[string]any{"think": false}, Prompts: picks}}}
	}
	router := func(rows ...backends.Backend) *Router {
		p := backends.NewPool(nil, nil)
		p.SeedSnapshotForTest(rows)
		return &Router{Pool: p, Admit: testAdmit(), DecideMode: DecideModeEval}
	}
	rec := archiveTestRecorder(t, defaultTenantPolicy(), record.Options{Pool: pool})
	pick := map[string]string{promptDecideEval.ID: "none-by-default"}

	// One row that picks the variant; then a walk whose picking row fails
	// (503) and whose second row, without a pick, answers.
	if _, err := EvaluateRelationships(ctx, pool, router(row("pick", up.URL, 100, pick)), DreamOptions(), src, []BlockInfo{cand}); err != nil {
		t.Fatalf("decide on the picking row: %v", err)
	}
	if _, err := EvaluateRelationships(ctx, pool, router(row("down", down.URL, 100, pick), row("body", up.URL, 50, nil)),
		DreamOptions(), src, []BlockInfo{cand}); err != nil {
		t.Fatalf("decide with the fallback: %v", err)
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rec.Settle(sctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("the backends got %d calls, want 3 (pick; down, then body)", calls.Load())
	}

	rows, err := pool.Query(ctx, `SELECT backend_name, attempt, coalesce(prompt_id, ''), coalesce(prompt_version, ''),
	    coalesce(prompt_variant, ''), coalesce(decode->>'prompt_variant', '')
	  FROM context_call_archive WHERE pipeline = 'dream-eval'`)
	if err != nil {
		t.Fatal(err)
	}
	type ident struct {
		attempt                             int16
		id, version, variant, decodeVariant string
	}
	got := map[string]ident{}
	for rows.Next() {
		var name string
		var r ident
		if err := rows.Scan(&name, &r.attempt, &r.id, &r.version, &r.variant, &r.decodeVariant); err != nil {
			t.Fatal(err)
		}
		if _, dup := got[name]; dup {
			t.Errorf("two rows of backend %s", name)
		}
		got[name] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sent := ident{id: promptDecideEval.ID, version: variant.Version, variant: "none-by-default", decodeVariant: "none-by-default"}
	body := ident{id: promptDecideEval.ID, version: promptDecideEval.Version, attempt: 1}
	want := map[string]ident{"pick": sent, "down": sent, "body": body}
	if len(got) != len(want) {
		t.Errorf("rows %+v, want one per attempt: %+v", got, want)
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("row of backend %s: %+v, want %+v", name, got[name], w)
		}
	}
}

// TestCallArchiveRecordsTheRequestHeaders (#697) on the real verdict path:
// a backend row with a key (api_key_ref's value), extra_headers in the
// shape of OpenRouter's attribution and a hop stamp (the instance's
// identity in the run's context). The stand-in reads its request heads; each
// archive row holds every header the backend received for that call, byte
// for byte — the Authorization value, the row's extra headers and the
// Ctx-Hop token included — and names the credential-carrying ones. It also
// logs the size of the header columns of a real decide call.
func TestCallArchiveRecordsTheRequestHeaders(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	gvSeed(t, pool)

	const key = "sk-archive-header-test-0123456789"
	answer := sglangVerdict("A")
	type head struct {
		host   string
		header http.Header
	}
	var mu sync.Mutex
	var heads []head
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		heads = append(heads, head{r.Host, r.Header.Clone()})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer)
	}))
	defer srv.Close()

	row := thinkingDreamRow(srv.URL, map[string]string{GuardVerdictPipeline: "low"})
	row.APIKey = key
	row.ExtraHeaders = map[string]string{"HTTP-Referer": "https://ctx.example", "X-Title": "ctx archive"}
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{row})
	r := &Router{Pool: p, Admit: testAdmit()}
	rec := archiveTestRecorder(t, defaultTenantPolicy(), record.Options{Pool: pool, Version: "test"})

	id := fedhop.NewIdentity("5e0c7a3b-9d2f-4b8e-a1c6-3f4d5e6a7b8c", bytes.Repeat([]byte{0x3c}, 32))
	if _, err := RunGuardVerdicts(fedhop.WithIdentity(ctx, id), pool, r, blocktype.NewRegistry().Snapshot(),
		[]string{"private", "shared", "work"}, GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}); err != nil {
		t.Fatalf("RunGuardVerdicts: %v", err)
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rec.Settle(sctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := append([]head(nil), heads...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("the backend got %d calls, want 2", len(got))
	}
	rows, err := pool.Query(ctx, `SELECT request_headers, header_level, credential_headers, stored_bytes,
	    octet_length(request_z) + octet_length(response_z) + coalesce(octet_length(inputs_z), 0) + 16 * cardinality(block_ids), headers
	  FROM context_call_archive ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	type sent struct {
		Method  string       `json:"method"`
		Target  string       `json:"target"`
		Headers [][2]*string `json:"headers"`
	}
	i := 0
	for rows.Next() {
		var raw, respRaw []byte
		var level string
		var cred []string
		var stored, compressed int64
		if err := rows.Scan(&raw, &level, &cred, &stored, &compressed, &respRaw); err != nil {
			t.Fatal(err)
		}
		var reqs []sent
		if err := json.Unmarshal(raw, &reqs); err != nil || len(reqs) != 1 {
			t.Fatalf("row %d: request_headers %s (%v)", i, raw, err)
		}
		fields := map[string][]string{}
		for _, f := range reqs[0].Headers {
			fields[*f[0]] = append(fields[*f[0]], *f[1])
		}
		want := map[string][]string{"Host": {got[i].host}}
		for k, vs := range got[i].header {
			want[k] = vs
		}
		if len(fields) != len(want) {
			t.Errorf("row %d: %d header names in the row, %d received:\n\t%v\n\t%v", i, len(fields), len(want), fields, want)
		}
		for k, vs := range want {
			if strings.Join(fields[k], "\x00") != strings.Join(vs, "\x00") {
				t.Errorf("row %d: %s = %q in the row, %q received", i, k, fields[k], vs)
			}
		}
		for k, v := range map[string]string{"Authorization": "Bearer " + key, "Http-Referer": "https://ctx.example", "X-Title": "ctx archive"} {
			if len(fields[k]) != 1 || fields[k][0] != v {
				t.Errorf("row %d: %s = %q, want %q", i, k, fields[k], v)
			}
		}
		if hop := fields["Ctx-Hop"]; len(hop) != 1 || hop[0] == "" {
			t.Errorf("row %d: no hop stamp in the row (%q)", i, hop)
		}
		if level != "all" || strings.Join(cred, ",") != "Authorization" || reqs[0].Method != "POST" || reqs[0].Target != "/v1/chat/completions" {
			t.Errorf("row %d: level %q credential_headers %v %s %s", i, level, cred, reqs[0].Method, reqs[0].Target)
		}
		reqJSON, _ := json.Marshal(reqs)
		var respM map[string]*[]string
		_ = json.Unmarshal(respRaw, &respM)
		respJSON, _ := json.Marshal(respM)
		t.Logf("row %d: request headers %d fields, %d B as JSON; response headers %d B; stored_bytes %d (bodies and block ids %d)",
			i, len(reqs[0].Headers), len(reqJSON), len(respJSON), stored, compressed)
		if stored != compressed+int64(len(reqJSON)+len(respJSON)) {
			t.Errorf("row %d: stored_bytes %d, want %d for the bodies and the block ids + %d + %d", i, stored, compressed, len(reqJSON), len(respJSON))
		}
		i++
	}
	rows.Close()
	if i != 2 {
		t.Fatalf("%d archive rows, want 2", i)
	}
}
