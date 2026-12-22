//go:build integration

package dream

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// The call archive (#680) on the five dream call sites the wave wired:
// keywords, temporal review, daily synthesis, the generating eval and the
// generating recurrence confirm. Each runs on the production wire (the
// router's chain, chatOpenAI) against an httptest backend, with the recorder
// installed, over blocks written through store.UpsertBlock plus the
// handler's temporal afterwork (store.RefreshBlockTemporal).
//
// Per pipeline, two halves:
//
//  1. a listed tenant A: exactly the expected rows, each carrying the
//     pipeline, the scopes and ids of the blocks the prompt shows, the
//     sensitivity of what it shows, the prompt identity, the call_id of the
//     llmlog row of the same call, the series' group where there is one, the
//     request and answer byte for byte as the backend received and sent
//     them, and inputs (plus the nonce column where the builder takes one)
//     that render the prompt on the wire again through the pure builder;
//  2. an unlisted tenant B, router bound to no tenant (the background's
//     view): the backend gets the calls, the archive no row, and the
//     recorder books every call as skipped for the tenant.
//
//	go test -tags=integration -p 1 ./internal/dream/ -run TestArchivePipeline -count=1 -v

const (
	aplScopeA1 = "apl-a1" // tenant A, the scope every listed run reads
	aplScopeA2 = "apl-a2" // tenant A, a second scope (eval candidate)
	aplScopeB1 = "apl-b1" // tenant B, never listed
)

// aplWire is a backend in the OpenAI chat shape that answers call i with
// answers[i] (the last repeats) and keeps every request body as received and
// every answer as sent.
type aplWire struct {
	srv     *httptest.Server
	mu      sync.Mutex
	answers [][]byte
	sent    [][]byte
	got     [][]byte
}

func aplBackend(t *testing.T, answers ...[]byte) *aplWire {
	t.Helper()
	w := &aplWire{answers: answers}
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.mu.Lock()
		ans := w.answers[min(len(w.sent), len(w.answers)-1)]
		w.sent = append(w.sent, raw)
		w.got = append(w.got, ans)
		w.mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write(ans)
	}))
	t.Cleanup(w.srv.Close)
	return w
}

// answer replaces the script before the first call (an answer that names a
// block id the fixture writes after the router exists).
func (w *aplWire) answer(answers ...[]byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.answers = answers
}

// calls are the request bodies the backend received and the answers it sent,
// in call order.
func (w *aplWire) calls() (sent, answers [][]byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.sent), slices.Clone(w.got)
}

// aplCompletion is an OpenAI chat completion carrying content.
func aplCompletion(content, finish string) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": "apl", "object": "chat.completion", "model": "m",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": finish,
			"message": map[string]any{"role": "assistant", "content": content},
		}},
		"usage": map[string]any{"prompt_tokens": 120, "completion_tokens": 24},
	})
	return b
}

// aplRouter is a router over one full-trust OpenAI row serving dream and
// digest, bound to no tenant (Router.Tenant ""), with a booted block-type
// registry (the daily report classifies its block after the call).
func aplRouter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, host string) *Router {
	t.Helper()
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{{
		ID: "apl-row", Name: "apl-row", Host: host, Protocol: backends.ProtocolOpenAI,
		Trust: backends.TrustFull, Locality: "lan", Roles: []string{backends.RoleDream, backends.RoleDigest},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}, Priority: 100, Enabled: true,
	}})
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}
	return &Router{Pool: p, Admit: testAdmit(), Blocktypes: reg}
}

// aplSetup is a fresh database with tenant A (scopes a1, a2) and tenant B
// (scope b1); it returns A's and B's ids.
func aplSetup(t *testing.T) (context.Context, *pgxpool.Pool, string, string) {
	t.Helper()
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
	return ctx, pool, tenant("apl-a", aplScopeA1, aplScopeA2), tenant("apl-b", aplScopeB1)
}

// aplBlock writes a block the way a request does — store.UpsertBlock with
// the caller's explicit classification, then the handler's temporal
// afterwork (store.RefreshBlockTemporal, which the recurrence's phase 1
// reads) — and returns it as the dream sees it after the pick: the columns
// PickBlock reads, with the scope floor applied as RunDreamCycle does.
func aplBlock(t *testing.T, ctx context.Context, pool *pgxpool.Pool, r *Router, scope, title, content string, sens backends.Sensitivity) BlockInfo {
	t.Helper()
	b, err := store.UpsertBlock(ctx, pool, "learnings", title, content, nil, nil, scope, true,
		store.SensitivityWrite{Value: sens, Manual: true}, "")
	if err != nil {
		t.Fatalf("upsert %q: %v", title, err)
	}
	if _, err := store.RefreshBlockTemporal(ctx, pool, b); err != nil {
		t.Fatalf("temporal afterwork %q: %v", title, err)
	}
	if b.Sensitivity != string(sens) {
		t.Fatalf("fixture: %q stored as %q, want %q", title, b.Sensitivity, sens)
	}
	return BlockInfo{ID: b.ID, Title: b.Title, Category: b.Category, Content: b.Content, Scope: b.Scope,
		Sensitivity: r.FloorSens(backends.Sensitivity(b.Sensitivity), b.Scope),
		UpdatedAt:   b.UpdatedAt, CreatedAt: b.CreatedAt}
}

// aplPolicy records pipeline for tenant only.
func aplPolicy(tenant, pipeline string) record.Policy {
	return record.Policy{
		Record: true, Tenants: map[string]bool{tenant: true}, Pipelines: map[string]bool{pipeline: true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1,
	}
}

func aplSettle(t *testing.T, ctx context.Context, pool *pgxpool.Pool, rec *record.Recorder) {
	t.Helper()
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := rec.Settle(sctx); err != nil {
		t.Fatal(err)
	}
	if err := llmlog.Settle(sctx, pool); err != nil {
		t.Fatal(err)
	}
}

type aplRow struct {
	callID, groupID, pipeline, sensitivity, promptID, promptVersion string
	scopes, blockIDs, nonces                                        []string
	status                                                          *int16
	reqZ, respZ, inZ                                                []byte
}

// aplRows are the archive's rows in call order (created_at is the start of
// the attempt).
func aplRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool) []aplRow {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT call_id::text, coalesce(group_id::text, ''), pipeline, coalesce(sensitivity, ''),
	    coalesce(prompt_id, ''), coalesce(prompt_version, ''), scopes, coalesce(block_ids::text[], '{}'), coalesce(nonces, '{}'),
	    status, request_z, response_z, inputs_z
	  FROM context_call_archive ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []aplRow
	for rows.Next() {
		var a aplRow
		if err := rows.Scan(&a.callID, &a.groupID, &a.pipeline, &a.sensitivity, &a.promptID, &a.promptVersion,
			&a.scopes, &a.blockIDs, &a.nonces, &a.status, &a.reqZ, &a.respZ, &a.inZ); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// aplMessages are the system and user prompt of a request body as the
// backend received it.
func aplMessages(t *testing.T, body []byte) (system, user string) {
	t.Helper()
	var wire struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("request body: %v", err)
	}
	if len(wire.Messages) != 2 || wire.Messages[0].Role != "system" || wire.Messages[1].Role != "user" {
		t.Fatalf("request messages %+v, want system and user", wire.Messages)
	}
	return wire.Messages[0].Content, wire.Messages[1].Content
}

// aplInputs decodes a row's inputs_z into v.
func aplInputs(t *testing.T, a aplRow, v any) {
	t.Helper()
	raw := unz(t, a.inZ)
	if len(raw) == 0 {
		t.Fatalf("row %s: no inputs", a.callID)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("row %s: inputs %s: %v", a.callID, raw, err)
	}
}

type aplWant struct {
	pipeline    string
	prompt      prompts.Identity
	scopes      []string
	blockIDs    []string
	sensitivity backends.Sensitivity
}

// aplCheckRow checks what every listed row carries: identity, scopes, block
// ids, sensitivity, the request and answer as they crossed the wire, and
// the bridge to the llmlog row of the same call.
func aplCheckRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, i int, a aplRow, want aplWant, sent, answer []byte) {
	t.Helper()
	if a.pipeline != want.pipeline || a.promptID != want.prompt.ID || a.promptVersion != want.prompt.Version {
		t.Errorf("row %d: pipeline %q prompt %q@%q, want %q %q@%q", i, a.pipeline, a.promptID, a.promptVersion,
			want.pipeline, want.prompt.ID, want.prompt.Version)
	}
	if got, w := strings.Join(a.scopes, ","), strings.Join(want.scopes, ","); got != w {
		t.Errorf("row %d: scopes %s, want %s", i, got, w)
	}
	ids := slices.Clone(want.blockIDs)
	slices.Sort(ids)
	if got, w := strings.Join(a.blockIDs, ","), strings.Join(ids, ","); got != w {
		t.Errorf("row %d: block_ids %s, want %s", i, got, w)
	}
	if a.sensitivity != string(want.sensitivity) {
		t.Errorf("row %d: sensitivity %q, want %q", i, a.sensitivity, want.sensitivity)
	}
	if a.status == nil || *a.status != http.StatusOK {
		t.Errorf("row %d: status %v, want 200", i, a.status)
	}
	if !bytes.Equal(unz(t, a.reqZ), sent) {
		t.Errorf("row %d: the archived request differs from the body the backend received:\n%s\n%s", i, unz(t, a.reqZ), sent)
	}
	if !bytes.Equal(unz(t, a.respZ), answer) {
		t.Errorf("row %d: the archived answer differs from the bytes the backend sent", i)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_llm_log WHERE pipeline = $1 AND metadata->>'call_id' = $2`,
		want.pipeline, a.callID).Scan(&n); err != nil || n != 1 {
		t.Errorf("row %d: llmlog rows of %s with call_id %s = %d (err %v), want 1", i, want.pipeline, a.callID, n, err)
	}
}

// aplCheckRecorded: n rows recorded, none lost, none skipped.
func aplCheckRecorded(t *testing.T, rec *record.Recorder, n int) {
	t.Helper()
	if s := rec.Stats(); s.Recorded != int64(n) || s.Failed != 0 || s.SkippedNoContext != 0 || s.SkippedTenant != 0 ||
		s.SkippedSensitivity != 0 || s.SkippedBudget != 0 {
		t.Errorf("recorder stats %+v, want %d recorded and nothing skipped", s, n)
	}
}

// aplCheckSkippedTenant is the second half of every pipeline: the backend got
// calls, the archive holds no row, and every call is booked as skipped for
// the tenant (not for a missing call context).
func aplCheckSkippedTenant(t *testing.T, ctx context.Context, pool *pgxpool.Pool, rec *record.Recorder, w *aplWire) {
	t.Helper()
	aplSettle(t, ctx, pool, rec)
	sent, _ := w.calls()
	if len(sent) == 0 {
		t.Fatal("the backend got no call — the test would prove nothing")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d archive rows of a tenant that is not listed", n)
	}
	if s := rec.Stats(); s.SkippedTenant != int64(len(sent)) || s.Recorded != 0 || s.SkippedNoContext != 0 {
		t.Errorf("recorder stats %+v, want %d skipped for the tenant", s, len(sent))
	}
}

// aplBlockOf is a decide builder input as the BlockInfo the builders read.
func aplBlockOf(in decideBlockInput) BlockInfo {
	return BlockInfo{ID: in.ID, Title: in.Title, Category: in.Category, Content: in.Content, Scope: in.Scope,
		Sensitivity: backends.Sensitivity(in.Sensitivity), UpdatedAt: in.UpdatedAt, CreatedAt: in.CreatedAt}
}

// TestArchivePipelineKeywords: the keyword extraction's attempts of one
// block are one group. The backend's first answer carries two keywords
// (below MinKeywords), so a second attempt follows: two rows, one group,
// two call ids, each bridged to its own llmlog row.
func TestArchivePipelineKeywords(t *testing.T) {
	short := aplCompletion(`{"keywords":["Schwelle","harrier"]}`, "stop")
	full := aplCompletion(`{"keywords":["Schwelle","harrier","Embedding-Modell","Messreihe","Router"]}`, "stop")
	const content = "Die Schwelle liegt bei 0,995 <neu> & stabil.\nGemessen am 2026-12-01 mit „harrier“ auf spark."

	t.Run("listed tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, short, full)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		// personal: the row's sensitivity is the block's, floored (none here).
		block := aplBlock(t, ctx, pool, r, aplScopeA1, "Schwelle <harrier> & Co", content, backends.SensPersonal)
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-keywords"), record.Options{Pool: pool, Version: "test"})

		kws, err := GenerateKeywords(ctx, pool, r, &block)
		if err != nil || len(kws) != 5 {
			t.Fatalf("GenerateKeywords = %v, %v; want the five of the second attempt", kws, err)
		}
		aplSettle(t, ctx, pool, rec)
		sent, answers := w.calls()
		if len(sent) != 2 {
			t.Fatalf("the backend got %d calls, want 2 (a short answer, then the retry)", len(sent))
		}
		rows := aplRows(t, ctx, pool)
		if len(rows) != 2 {
			t.Fatalf("archive rows = %d, want 2", len(rows))
		}
		if rows[0].groupID == "" || rows[0].groupID != rows[1].groupID {
			t.Errorf("group ids %q / %q, want one group for both attempts", rows[0].groupID, rows[1].groupID)
		}
		if rows[0].callID == rows[1].callID {
			t.Errorf("both attempts carry call id %s, want one per attempt", rows[0].callID)
		}
		for i, row := range rows {
			aplCheckRow(t, ctx, pool, i, row, aplWant{pipeline: "dream-keywords", prompt: promptKeywords,
				scopes: []string{aplScopeA1}, blockIDs: []string{block.ID}, sensitivity: backends.SensPersonal}, sent[i], answers[i])
			if len(row.nonces) != 0 {
				t.Errorf("row %d: nonces %v, the keyword builder takes none", i, row.nonces)
			}
			var in keywordInputs
			aplInputs(t, row, &in)
			sys, usr := aplMessages(t, sent[i])
			if sys != keywordSystemPrompt {
				t.Errorf("row %d: system prompt on the wire is not keywordSystemPrompt", i)
			}
			if got := buildKeywordPrompt(in.Title, in.Content); got != usr {
				t.Errorf("row %d: the archived inputs do not render the user prompt on the wire:\n got %q\nwant %q", i, got, usr)
			}
		}
		aplCheckRecorded(t, rec, 2)
	})

	t.Run("unlisted tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, short, full)
		r := aplRouter(t, ctx, pool, w.srv.URL) // Tenant "": bound to no tenant
		block := aplBlock(t, ctx, pool, r, aplScopeB1, "Schwelle <harrier> & Co", content, backends.SensPersonal)
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-keywords"), record.Options{Pool: pool})
		if _, err := GenerateKeywords(ctx, pool, r, &block); err != nil {
			t.Fatalf("GenerateKeywords: %v", err)
		}
		aplCheckSkippedTenant(t, ctx, pool, rec, w)
	})
}

// TestArchivePipelineTemporal: one review call of one block, no nonce.
func TestArchivePipelineTemporal(t *testing.T) {
	answer := aplCompletion(`{"dates":[{"date":"2026-11-30","source":"gestern"}],"directions":[],"false_positives":[]}`, "stop")
	const content = "Gestern <2026-12-01> & heute: das Modell harrier\nersetzt das 8B. Rückweg bis 2026-12-31."

	t.Run("listed tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, answer)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		block := aplBlock(t, ctx, pool, r, aplScopeA1, "Umstellung „harrier“ <Embed>", content, backends.SensPersonal)
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-temporal"), record.Options{Pool: pool, Version: "test"})

		if _, err := ValidateTemporal(ctx, pool, r, DreamOptions(), &block); err != nil {
			t.Fatalf("ValidateTemporal: %v", err)
		}
		aplSettle(t, ctx, pool, rec)
		sent, answers := w.calls()
		if len(sent) != 1 {
			t.Fatalf("the backend got %d calls, want 1", len(sent))
		}
		rows := aplRows(t, ctx, pool)
		if len(rows) != 1 {
			t.Fatalf("archive rows = %d, want 1", len(rows))
		}
		row := rows[0]
		aplCheckRow(t, ctx, pool, 0, row, aplWant{pipeline: "dream-temporal", prompt: promptTemporalReview,
			scopes: []string{aplScopeA1}, blockIDs: []string{block.ID}, sensitivity: backends.SensPersonal}, sent[0], answers[0])
		if len(row.nonces) != 0 {
			t.Errorf("nonces %v, the temporal builder takes none", row.nonces)
		}
		var in temporalReviewInputs
		aplInputs(t, row, &in)
		sys, usr := aplMessages(t, sent[0])
		if sys != temporalValidationPrompt {
			t.Errorf("system prompt on the wire is not temporalValidationPrompt")
		}
		if got := buildTemporalReviewPrompt(&BlockInfo{Title: in.Title, Content: in.Content, CreatedAt: in.CreatedAt}); got != usr {
			t.Errorf("the archived inputs do not render the user prompt on the wire:\n got %q\nwant %q", got, usr)
		}
		aplCheckRecorded(t, rec, 1)
	})

	t.Run("unlisted tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, answer)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		block := aplBlock(t, ctx, pool, r, aplScopeB1, "Umstellung „harrier“ <Embed>", content, backends.SensPersonal)
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-temporal"), record.Options{Pool: pool})
		if _, err := ValidateTemporal(ctx, pool, r, DreamOptions(), &block); err != nil {
			t.Fatalf("ValidateTemporal: %v", err)
		}
		aplCheckSkippedTenant(t, ctx, pool, rec, w)
	})
}

// TestArchivePipelineDailySynthesis: the daily report shows the titles of
// the new blocks of its scope. The chain runs at a constant internal (E6);
// the row is as sensitive as the most sensitive title it shows, scope floor
// applied (dailyArchiveSensitivity), and never below internal.
func TestArchivePipelineDailySynthesis(t *testing.T) {
	answer := aplCompletion("Zwei neue Notizen: Router-Umbau und Embedding-Wechsel.", "stop")

	// run writes blocks titled titles (with sens) into scope, generates the
	// scope's daily report under pol and returns the blocks and the backend.
	run := func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, r *Router, w *aplWire, scope string,
		pol record.Policy, sens map[string]backends.Sensitivity,
	) (*record.Recorder, []BlockInfo) {
		t.Helper()
		var blocks []BlockInfo
		for _, title := range slices.Sorted(maps.Keys(sens)) {
			blocks = append(blocks, aplBlock(t, ctx, pool, r, scope, title, "Inhalt von "+title+", nie im Bericht.", sens[title]))
		}
		rec := archiveTestRecorder(t, pol, record.Options{Pool: pool, Version: "test"})
		if _, err := GenerateDailyReport(ctx, pool, r, scope); err != nil {
			t.Fatalf("GenerateDailyReport: %v", err)
		}
		aplSettle(t, ctx, pool, rec)
		if sent, _ := w.calls(); len(sent) != 1 {
			t.Fatalf("the backend got %d calls, want 1", len(sent))
		}
		return rec, blocks
	}
	// listed checks the one row of a listed run against sens.
	listed := func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, r *Router, w *aplWire, rec *record.Recorder,
		blocks []BlockInfo, sens backends.Sensitivity,
	) {
		t.Helper()
		sent, answers := w.calls()
		rows := aplRows(t, ctx, pool)
		if len(rows) != 1 {
			t.Fatalf("archive rows = %d, want 1", len(rows))
		}
		row := rows[0]
		var ids []string
		for _, b := range blocks {
			ids = append(ids, b.ID)
		}
		aplCheckRow(t, ctx, pool, 0, row, aplWant{pipeline: "dream-daily-synthesis", prompt: promptDailySynthesis,
			scopes: []string{aplScopeA1}, blockIDs: ids, sensitivity: sens}, sent[0], answers[0])
		if len(row.nonces) != 0 {
			t.Errorf("nonces %v, the daily builder takes none", row.nonces)
		}
		var in dailyInputs
		aplInputs(t, row, &in)
		if len(in.NewBlocks) != len(blocks) {
			t.Fatalf("inputs show %d new blocks, want %d", len(in.NewBlocks), len(blocks))
		}
		sys, usr := aplMessages(t, sent[0])
		if want, _ := dailySynthesisPromptFor(in.Language); sys != want || in.Language != r.Language {
			t.Errorf("system prompt on the wire is not the daily body")
		}
		if got := buildDailyPrompt(in.Date, in.Decisions, in.DreamLinks, in.StructLinks, in.NewBlocks, in.GuardQueue); got != usr {
			t.Errorf("the archived inputs do not render the user prompt on the wire:\n got %q\nwant %q", got, usr)
		}
		for _, b := range blocks {
			if !strings.Contains(usr, b.Title) {
				t.Errorf("the prompt does not show the title %q — the test would prove less than it says", b.Title)
			}
		}
		aplCheckRecorded(t, rec, 1)
	}

	t.Run("listed tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, answer)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		// public and internal titles: the row stays at the chain's internal.
		rec, blocks := run(t, ctx, pool, r, w, aplScopeA1, aplPolicy(a, "dream-daily-synthesis"),
			map[string]backends.Sensitivity{"Notiz Router <Umbau>": backends.SensPublic, "Notiz Embedding & Wechsel": backends.SensInternal})
		listed(t, ctx, pool, r, w, rec, blocks, backends.SensInternal)
	})

	t.Run("a credentials title makes the row credentials", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, answer)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		// The chain still resolves at internal; the row says what it shows.
		rec, blocks := run(t, ctx, pool, r, w, aplScopeA1, aplPolicy(a, "dream-daily-synthesis"),
			map[string]backends.Sensitivity{"Notiz Router": backends.SensInternal, "Zugang Testserver": backends.SensCredentials})
		listed(t, ctx, pool, r, w, rec, blocks, backends.SensCredentials)
	})

	t.Run("the scope floor raises the row", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, answer)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		// Public titles in a scope whose floor is personal (config.ScopeFloor).
		r.Floor = func(s backends.Sensitivity, scope string) backends.Sensitivity {
			if scope == aplScopeA1 {
				return backends.MaxSensitivity(s, backends.SensPersonal)
			}
			return s
		}
		rec, blocks := run(t, ctx, pool, r, w, aplScopeA1, aplPolicy(a, "dream-daily-synthesis"),
			map[string]backends.Sensitivity{"Notiz Router": backends.SensPublic, "Notiz Lüfter": backends.SensPublic})
		listed(t, ctx, pool, r, w, rec, blocks, backends.SensPersonal)
	})

	// The report language picks the system prompt (dailySynthesisPromptFor):
	// "en" and "tr" send two different texts under the one identity of the
	// English body. The inputs carry the language, so they render the
	// system prompt on the wire again (#716 round 2, P4).
	for _, lang := range []string{"en", "tr"} {
		t.Run("the report language is in the inputs, "+lang, func(t *testing.T) {
			ctx, pool, a, _ := aplSetup(t)
			w := aplBackend(t, answer)
			r := aplRouter(t, ctx, pool, w.srv.URL)
			r.Language = lang
			run(t, ctx, pool, r, w, aplScopeA1, aplPolicy(a, "dream-daily-synthesis"),
				map[string]backends.Sensitivity{"Notiz Router": backends.SensInternal})
			sent, _ := w.calls()
			rows := aplRows(t, ctx, pool)
			if len(rows) != 1 {
				t.Fatalf("archive rows = %d, want 1", len(rows))
			}
			if rows[0].promptID != promptDailySynthesisIntl.ID {
				t.Errorf("prompt %q, want the English body %q", rows[0].promptID, promptDailySynthesisIntl.ID)
			}
			var in struct {
				Language string `json:"language"`
			}
			aplInputs(t, rows[0], &in)
			sys, _ := aplMessages(t, sent[0])
			if want, _ := dailySynthesisPromptFor(in.Language); want != sys {
				t.Errorf("the archived inputs (language %q) do not render the system prompt on the wire:\n got %q\nwant %q", in.Language, want, sys)
			}
		})
	}

	t.Run("max_sensitivity personal skips a credentials title", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, answer)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		pol := aplPolicy(a, "dream-daily-synthesis")
		pol.MaxSensitivity = string(backends.SensPersonal)
		rec, _ := run(t, ctx, pool, r, w, aplScopeA1, pol,
			map[string]backends.Sensitivity{"Notiz Router": backends.SensInternal, "Zugang Testserver": backends.SensCredentials})
		sent, _ := w.calls()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%d archive rows above archive.max_sensitivity", n)
		}
		if s := rec.Stats(); s.SkippedSensitivity != int64(len(sent)) || s.Recorded != 0 {
			t.Errorf("recorder stats %+v, want %d skipped for the sensitivity", s, len(sent))
		}
	})

	// A day whose prompt shows only counts — a dream link between two blocks
	// that were archived the same day, no new block — has no block to tie
	// its row to its tenant: the scope's tenant, read at the call, anchors
	// it (dailyReportOwner). Before, such a day wrote no row and counted it
	// as skipped for its tenant.
	t.Run("a day without a new block is the scope's tenant's", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, answer)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		src := aplBlock(t, ctx, pool, r, aplScopeA1, "Notiz Router", "Inhalt.", backends.SensInternal)
		dst := aplBlock(t, ctx, pool, r, aplScopeA1, "Notiz Embedding", "Inhalt.", backends.SensInternal)
		if n, err := WriteLinks(ctx, pool, blocktype.NewRegistry().Snapshot(), src.ID, aplScopeA1, 1,
			[]Link{{TargetID: dst.ID, Relationship: "topical", Confidence: 0.9}}); err != nil || n != 1 {
			t.Fatalf("WriteLinks: %d, %v", n, err)
		}
		for _, id := range []string{src.ID, dst.ID} {
			if _, err := store.DeleteBlock(ctx, pool, id, []string{aplScopeA1}); err != nil {
				t.Fatal(err)
			}
		}
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-daily-synthesis"), record.Options{Pool: pool, Version: "test"})
		if _, err := GenerateDailyReport(ctx, pool, r, aplScopeA1); err != nil {
			t.Fatalf("GenerateDailyReport: %v", err)
		}
		aplSettle(t, ctx, pool, rec)
		sent, answers := w.calls()
		if len(sent) != 1 {
			t.Fatalf("the backend got %d calls, want 1", len(sent))
		}
		if _, usr := aplMessages(t, sent[0]); strings.Contains(usr, "Neue Blocks") || !strings.Contains(usr, "topical") {
			t.Fatalf("premise: the prompt shows counts only: %q", usr)
		}
		rows := aplRows(t, ctx, pool)
		if len(rows) != 1 {
			t.Fatalf("archive rows = %d, want 1; stats %+v", len(rows), rec.Stats())
		}
		aplCheckRow(t, ctx, pool, 0, rows[0], aplWant{pipeline: "dream-daily-synthesis", prompt: promptDailySynthesis,
			scopes: []string{aplScopeA1}, blockIDs: nil, sensitivity: backends.SensInternal}, sent[0], answers[0])
		aplCheckRecorded(t, rec, 1)
	})

	t.Run("unlisted tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, answer)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		for _, title := range []string{"Notiz Router", "Notiz Embedding"} {
			aplBlock(t, ctx, pool, r, aplScopeB1, title, "Inhalt.", backends.SensInternal)
		}
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-daily-synthesis"), record.Options{Pool: pool})
		if _, err := GenerateDailyReport(ctx, pool, r, aplScopeB1); err != nil {
			t.Fatalf("GenerateDailyReport: %v", err)
		}
		aplCheckSkippedTenant(t, ctx, pool, rec, w)
	})
}

// TestArchivePipelineEval: the generating eval. Its first answer is cut at
// the output cap (finish_reason length, truncated JSON), so the bounded cap
// retry re-sends the identical prompt with the same nonce: two rows, one
// group, two call ids, one nonce. The candidates lie in two scopes of tenant
// A; the row names both, and the sensitivity is the fold over source and
// candidates (a personal candidate).
func TestArchivePipelineEval(t *testing.T) {
	setup := func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, r *Router, srcScope, candScope string) (BlockInfo, []BlockInfo) {
		src := aplBlock(t, ctx, pool, r, srcScope, "Quelle <Schwelle>", "Die Schwelle liegt bei 0,995 & gilt ab 2026-12-01.\nZweite Zeile.", backends.SensInternal)
		c1 := aplBlock(t, ctx, pool, r, srcScope, "Kandidat \"eins\"", "Gemessen: Schwelle 0,995 mit harrier.", backends.SensInternal)
		c2 := aplBlock(t, ctx, pool, r, candScope, "Kandidat zwei", "Embedding-Wechsel auf harrier, Rückweg 8B.", backends.SensPersonal)
		return src, []BlockInfo{c1, c2}
	}
	answers := func(cands []BlockInfo) [][]byte {
		id := cands[0].ID
		cut := `{"` + id + `":{"target_id":"` + id + `","type":"topical","confidence":0.9}, "` + id
		return [][]byte{aplCompletion(cut, "length"), aplCompletion(`[]`, "stop")}
	}

	t.Run("listed tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, aplCompletion(`[]`, "stop"))
		r := aplRouter(t, ctx, pool, w.srv.URL)
		r.CapRetryFactor = 2
		src, cands := setup(t, ctx, pool, r, aplScopeA1, aplScopeA2)
		w.answer(answers(cands)...)
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-eval"), record.Options{Pool: pool, Version: "test"})

		if _, err := EvaluateRelationships(ctx, pool, r, DreamOptions(), src, cands); err != nil {
			t.Fatalf("EvaluateRelationships: %v", err)
		}
		aplSettle(t, ctx, pool, rec)
		sent, got := w.calls()
		if len(sent) != 2 {
			t.Fatalf("the backend got %d calls, want 2 (the cut answer, then the cap retry)", len(sent))
		}
		rows := aplRows(t, ctx, pool)
		if len(rows) != 2 {
			t.Fatalf("archive rows = %d, want 2", len(rows))
		}
		if rows[0].groupID == "" || rows[0].groupID != rows[1].groupID {
			t.Errorf("group ids %q / %q, want one group for the call and its cap retry", rows[0].groupID, rows[1].groupID)
		}
		if rows[0].callID == rows[1].callID {
			t.Errorf("both attempts carry call id %s, want one per attempt", rows[0].callID)
		}
		if len(rows[0].nonces) != 1 || len(rows[1].nonces) != 1 || rows[0].nonces[0] != rows[1].nonces[0] {
			t.Errorf("nonces %v / %v, want the one nonce of the request both attempts sent", rows[0].nonces, rows[1].nonces)
		}
		for i, row := range rows {
			aplCheckRow(t, ctx, pool, i, row, aplWant{pipeline: "dream-eval", prompt: promptEval,
				scopes:   []string{aplScopeA1, aplScopeA2},
				blockIDs: []string{src.ID, cands[0].ID, cands[1].ID}, sensitivity: backends.SensPersonal}, sent[i], got[i])
			if len(row.nonces) != 1 {
				continue
			}
			var in evalInputs
			aplInputs(t, row, &in)
			cs := make([]BlockInfo, len(in.Candidates))
			for j, c := range in.Candidates {
				cs[j] = aplBlockOf(c)
			}
			wantSys, wantUsr := buildEvalPromptWith(row.nonces[0], aplBlockOf(in.Source), cs)
			sys, usr := aplMessages(t, sent[i])
			if wantSys != sys {
				t.Errorf("row %d: the archived nonce does not render the system prompt on the wire", i)
			}
			if wantUsr != usr {
				t.Errorf("row %d: the archived inputs and nonce do not render the user prompt on the wire:\n got %q\nwant %q", i, wantUsr, usr)
			}
		}
		aplCheckRecorded(t, rec, 2)
	})

	t.Run("unlisted tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, aplCompletion(`[]`, "stop"))
		r := aplRouter(t, ctx, pool, w.srv.URL)
		r.CapRetryFactor = 2
		src, cands := setup(t, ctx, pool, r, aplScopeB1, aplScopeB1)
		w.answer(answers(cands)...)
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-eval"), record.Options{Pool: pool})
		if _, err := EvaluateRelationships(ctx, pool, r, DreamOptions(), src, cands); err != nil {
			t.Fatalf("EvaluateRelationships: %v", err)
		}
		aplCheckSkippedTenant(t, ctx, pool, rec, w)
	})
}

// TestArchivePipelineRecurrence: the generating recurrence confirm. Phase 1
// (pg_trgm over the temporal rows the afterwork wrote) finds two targets in
// the source's scope; each pair is one call with its own nonce, both in one
// group. A pair's sensitivity is max(source, target): one target is
// personal.
func TestArchivePipelineRecurrence(t *testing.T) {
	answer := aplCompletion(`{"verdict":"recurrent","pattern":"weekly","confidence":0.9}`, "stop")
	setup := func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, r *Router, scope string) (BlockInfo, map[string]backends.Sensitivity) {
		src := aplBlock(t, ctx, pool, r, scope, "Wochenbericht Plattform KW 49", "Stand 2026-12-01: <Router> & Embedding umgestellt.\nNächste Woche: Messung.", backends.SensInternal)
		t1 := aplBlock(t, ctx, pool, r, scope, "Wochenbericht Plattform KW 48", "Stand 2026-12-01: Guard-Batch \"neu\" gemessen.", backends.SensInternal)
		t2 := aplBlock(t, ctx, pool, r, scope, "Wochenbericht Plattform KW 47", "Stand 2026-12-01: Sparks umgebaut."+strings.Repeat(" Ein Absatz über die Lüfter.", 60), backends.SensPersonal)
		return src, map[string]backends.Sensitivity{t1.ID: backends.SensInternal, t2.ID: backends.SensPersonal}
	}

	t.Run("listed tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, answer)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		src, targets := setup(t, ctx, pool, r, aplScopeA1)
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-recurrence"), record.Options{Pool: pool, Version: "test"})

		if _, err := DetectRecurrence(ctx, pool, r, DreamOptions(), src); err != nil {
			t.Fatalf("DetectRecurrence: %v", err)
		}
		aplSettle(t, ctx, pool, rec)
		sent, got := w.calls()
		if len(sent) != 2 {
			t.Fatalf("the backend got %d calls, want 2 (one per target of phase 1)", len(sent))
		}
		rows := aplRows(t, ctx, pool)
		if len(rows) != 2 {
			t.Fatalf("archive rows = %d, want 2", len(rows))
		}
		if rows[0].groupID == "" || rows[0].groupID != rows[1].groupID {
			t.Errorf("group ids %q / %q, want one group for the pairs of one source", rows[0].groupID, rows[1].groupID)
		}
		if rows[0].callID == rows[1].callID {
			t.Errorf("both pairs carry call id %s, want one per call", rows[0].callID)
		}
		seen := map[string]bool{}
		for i, row := range rows {
			if len(row.nonces) != 1 {
				t.Errorf("row %d: nonces %v, want the pair's one nonce", i, row.nonces)
				continue
			}
			var in decideRecurrenceInputs
			aplInputs(t, row, &in)
			sens, ok := targets[in.TargetID]
			if !ok || seen[in.TargetID] {
				t.Errorf("row %d: target %s is no target of phase 1 or comes twice", i, in.TargetID)
				continue
			}
			seen[in.TargetID] = true
			aplCheckRow(t, ctx, pool, i, row, aplWant{pipeline: "dream-recurrence", prompt: promptRecurrence,
				scopes: []string{aplScopeA1}, blockIDs: []string{src.ID, in.TargetID}, sensitivity: sens}, sent[i], got[i])
			// The inputs hold the target whole, also past the cut of phase 1's
			// read, which the prompt is built from (#698 point 17).
			var whole string
			if err := pool.QueryRow(ctx, `SELECT content FROM context_blocks WHERE id = $1::uuid`, in.TargetID).Scan(&whole); err != nil {
				t.Fatal(err)
			}
			if cut := utf8.RuneCountInString(whole) > MaxContentLen; cut != (in.TargetContent != "") || (cut && in.TargetContent != whole) || (!cut && in.TargetText != whole) {
				t.Errorf("row %d: target_text %d B, target_content %d B of the target's %d B: want it whole", i, len(in.TargetText), len(in.TargetContent), len(whole))
			}
			wantSys, wantUsr := buildRecurrencePromptWith(row.nonces[0], aplBlockOf(in.Source),
				recurrenceCandidate{TargetID: in.TargetID, TargetTitle: in.TargetTitle, TargetText: in.TargetText, TitleSim: in.TitleSim})
			sys, usr := aplMessages(t, sent[i])
			if wantSys != sys {
				t.Errorf("row %d: the archived nonce does not render the system prompt on the wire", i)
			}
			if wantUsr != usr {
				t.Errorf("row %d: the archived inputs and nonce do not render the user prompt on the wire:\n got %q\nwant %q", i, wantUsr, usr)
			}
		}
		if len(rows[0].nonces) == 1 && len(rows[1].nonces) == 1 && rows[0].nonces[0] == rows[1].nonces[0] {
			t.Errorf("both pairs carry nonce %s, want one per pair", rows[0].nonces[0])
		}
		aplCheckRecorded(t, rec, 2)
	})

	t.Run("unlisted tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := aplBackend(t, answer)
		r := aplRouter(t, ctx, pool, w.srv.URL)
		src, _ := setup(t, ctx, pool, r, aplScopeB1)
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-recurrence"), record.Options{Pool: pool})
		if _, err := DetectRecurrence(ctx, pool, r, DreamOptions(), src); err != nil {
			t.Fatalf("DetectRecurrence: %v", err)
		}
		aplCheckSkippedTenant(t, ctx, pool, rec, w)
	})
}
