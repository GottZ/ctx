//go:build integration

// The call archive (#680) on the cluster-label production path: Run →
// labelOne → Deps.Chat = ChainCall (the production seam the scheduler wires,
// events/topic_label.go — not the fakeChat of the W6 gates) → llm.ChainCall.Do
// → the real wire against an httptest backend row → the installed recorder →
// context_call_archive. What is faked is the model, not the pipeline.
//
//	go test -tags=integration ./internal/topiclabel/ -run TestArchivePipeline -count=1 -v
package topiclabel

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// arcTLBackend is the model behind the digest row: it answers every call with
// one valid label and keeps every request body as it arrived.
type arcTLBackend struct {
	srv    *httptest.Server
	answer []byte
	mu     sync.Mutex
	bodies [][]byte
}

func newArcTLBackend(t *testing.T) *arcTLBackend {
	t.Helper()
	b := &arcTLBackend{}
	b.answer, _ = json.Marshal(map[string]any{
		"id": "arch-label", "object": "chat.completion", "model": "m",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": `{"label":"Abrufpfad und Fusion"}`},
		}},
		"usage": map[string]any{"prompt_tokens": 120, "completion_tokens": 9},
	})
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.bodies = append(b.bodies, raw)
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b.answer)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *arcTLBackend) received() [][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([][]byte(nil), b.bodies...)
}

// arcTLDeps is the production wiring of events/topic_label.go with one
// local digest row: Chat = ChainCall, a real dispatcher (llm refuses a digest
// call site without an admitter), no floor.
func arcTLDeps(pool *pgxpool.Pool, host string) Deps {
	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{{
		ID: "arch-label-row", Name: "arch-label-row", Host: host,
		Protocol: backends.ProtocolOpenAI, Model: "m",
		Trust: backends.TrustFull, Locality: backends.LocalityLAN,
		Enabled: true, Priority: 100, Roles: []string{backends.RoleDigest},
	}})
	return Deps{
		Pool:     pool,
		Backends: bp,
		Adm:      llm.Admission{Admitter: dispatch.New(nil, dispatch.DefaultSettings()), Class: dispatch.ClassBackground},
		Chat:     ChainCall,
		Cfg: Config{
			Enabled: true, Batch: 100, MinTopics: 1, PromptMaxTitles: 24,
			Interval: time.Hour, VisibleTypes: labelTypes, Language: "de",
		},
	}
}

// arcTLRecorder installs a recorder with pol and switches the archive on;
// both are undone at the end of the test.
func arcTLRecorder(t *testing.T, pool *pgxpool.Pool, pol record.Policy) *record.Recorder {
	t.Helper()
	rec := record.New(record.Options{Pool: pool, Version: "test", Policy: func() record.Policy { return pol }})
	record.Install(rec)
	callarchive.SetEnabled(func() bool { return true })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	return rec
}

func arcTLPolicy(maxSens backends.Sensitivity, tenants ...string) record.Policy {
	pol := record.Policy{
		Record: true, Tenants: map[string]bool{}, Pipelines: map[string]bool{Pipeline: true},
		MaxSensitivity: string(maxSens), MaxBytes: 1 << 30, PipelineShare: 1,
	}
	for _, tn := range tenants {
		pol.Tenants[tn] = true
	}
	return pol
}

// arcTLTenant creates a tenant owning scope and returns its id.
func arcTLTenant(t *testing.T, pool *pgxpool.Pool, slug, scope string) string {
	t.Helper()
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, slug, slug)
	if err != nil {
		t.Fatalf("create tenant %s: %v", slug, err)
	}
	if _, err := store.AssignTenantScope(ctx, pool, tn.ID, scope, nil); err != nil {
		t.Fatalf("assign scope %s: %v", scope, err)
	}
	return tn.ID
}

// arcTLBlock writes one core block through the production write path
// (store.UpsertBlock, the path every API save takes) with an explicit
// sensitivity, and returns its id.
func arcTLBlock(t *testing.T, pool *pgxpool.Pool, scope, title string, sens backends.Sensitivity, tags ...string) string {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), pool, "learnings", title,
		"Inhalt von "+title+": gemessen, verglichen, festgehalten.", tags, nil, scope, true,
		store.SensitivityWrite{Value: sens, Manual: true}, "")
	if err != nil {
		t.Fatalf("upsert %s: %v", title, err)
	}
	return b.ID
}

// arcTLSettle waits for the recorder's and llmlog's asynchronous writes.
func arcTLSettle(t *testing.T, pool *pgxpool.Pool, rec *record.Recorder) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := rec.Settle(ctx); err != nil {
		t.Fatal(err)
	}
	if err := llmlog.Settle(ctx, pool); err != nil {
		t.Fatal(err)
	}
}

func arcTLUnz(t *testing.T, b []byte) []byte {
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

type arcTLRow struct {
	callID, groupID, pipeline, sensitivity, promptID, promptVariant string
	scopes, blockIDs, nonces                                        []string
	reqZ, respZ, inZ                                                []byte
}

func arcTLRows(t *testing.T, pool *pgxpool.Pool) []arcTLRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT call_id::text, coalesce(group_id::text, ''), pipeline, sensitivity, prompt_id, coalesce(prompt_variant, ''),
		       scopes, coalesce(block_ids, '{}'::uuid[])::text[], nonces, request_z, response_z, inputs_z
		  FROM context_call_archive ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []arcTLRow
	for rows.Next() {
		var a arcTLRow
		if err := rows.Scan(&a.callID, &a.groupID, &a.pipeline, &a.sensitivity, &a.promptID, &a.promptVariant,
			&a.scopes, &a.blockIDs, &a.nonces, &a.reqZ, &a.respZ, &a.inZ); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func arcTLSorted(xs []string) []string {
	out := slices.Clone(xs)
	slices.Sort(out)
	return out
}

// TestArchivePipelineClusterLabelListedTenant: a topic of tenant A, which
// archive.tenants lists, is named over the production seam; the archive
// holds one row that names the pipeline, A's scope, the core blocks as the
// llmlog row names them, the sensitivity the core folds to, the llmlog row's
// call_id, the bytes of the wire both ways, and inputs that render the
// received prompt again through the package's pure builders.
func TestArchivePipelineClusterLabelListedTenant(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	const scopeA = "arch-tl-a1"
	tenantA := arcTLTenant(t, pool, "arch-tl-a", scopeA)

	// Two core blocks, internal and personal: the call's sensitivity is the
	// fold over the core (loadCore → MaxSensitivity), personal.
	core := []string{
		arcTLBlock(t, pool, scopeA, "RRF Fusion Gewichte", backends.SensInternal, "retrieval", "rrf"),
		arcTLBlock(t, pool, scopeA, "Rangfusion Messreihe", backends.SensPersonal, "retrieval"),
	}
	// The topic rows have no production write path short of a Louvain
	// rebuild over an embedded corpus; the package's W6 fixture writes them
	// by hand for the same reason (topiclabel_integration_test.go header).
	w6Topic(t, pool, scopeA, core)

	be := newArcTLBackend(t)
	rec := arcTLRecorder(t, pool, arcTLPolicy(backends.SensPersonal, tenantA))

	st := Run(ctx, arcTLDeps(pool, be.srv.URL), []string{scopeA})
	arcTLSettle(t, pool, rec)

	sent := be.received()
	if len(sent) != 1 || st.Labeled != 1 {
		t.Fatalf("backend calls %d, labeled %d (stats %+v), want 1/1", len(sent), st.Labeled, st)
	}
	got := arcTLRows(t, pool)
	if len(got) != 1 {
		t.Fatalf("archive rows = %d, want 1 (recorder %+v)", len(got), rec.Stats())
	}
	a := got[0]
	if a.pipeline != Pipeline || a.promptID != promptClusterLabel.ID || a.promptVariant != "" {
		t.Errorf("identity: pipeline %q prompt %q/%q", a.pipeline, a.promptID, a.promptVariant)
	}
	if !slices.Equal(a.scopes, []string{scopeA}) {
		t.Errorf("scopes %v, want [%s]", a.scopes, scopeA)
	}
	if a.sensitivity != string(backends.SensPersonal) {
		t.Errorf("sensitivity %q, want personal (the fold over the core)", a.sensitivity)
	}
	if a.groupID != "" {
		t.Errorf("group %q: a label call opens no group", a.groupID)
	}
	if !slices.Equal(arcTLSorted(a.blockIDs), arcTLSorted(core)) {
		t.Errorf("block_ids %v, want the core %v", a.blockIDs, core)
	}

	// The bridge: exactly one llmlog row carries the row's call_id, and it
	// names the same blocks and the same sensitivity.
	var logBlocks []string
	var logSens string
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) OVER (), coalesce(block_ids, '{}'::uuid[])::text[], coalesce(required_sensitivity, '')
		  FROM context_llm_log WHERE pipeline = $1 AND metadata->>'call_id' = $2`, Pipeline, a.callID).
		Scan(&n, &logBlocks, &logSens); err != nil || n != 1 {
		t.Fatalf("llmlog rows with call_id %s: %d (err %v), want 1", a.callID, n, err)
	}
	if !slices.Equal(arcTLSorted(a.blockIDs), arcTLSorted(logBlocks)) {
		t.Errorf("archive block_ids %v, llmlog block_ids %v", a.blockIDs, logBlocks)
	}
	if logSens != a.sensitivity {
		t.Errorf("llmlog required_sensitivity %q, archive sensitivity %q", logSens, a.sensitivity)
	}

	// The wire, byte for byte.
	req, resp := arcTLUnz(t, a.reqZ), arcTLUnz(t, a.respZ)
	if !bytes.Equal(req, sent[0]) {
		t.Error("archived request differs from the body the backend received")
	}
	if !bytes.Equal(resp, be.answer) {
		t.Error("archived response differs from the bytes the backend sent")
	}

	// The inputs render the received prompt again: systemPromptFor(lang,
	// nonce) and buildUser(nonce, core), byte for byte.
	var in labelInputs
	if err := json.Unmarshal(arcTLUnz(t, a.inZ), &in); err != nil {
		t.Fatalf("inputs: %v", err)
	}
	if len(a.nonces) != 1 {
		t.Fatalf("nonces %v, want the one of the call", a.nonces)
	}
	var wire struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(req, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Messages) != 2 {
		t.Fatalf("messages on the wire: %d, want system + user", len(wire.Messages))
	}
	if in.Language != "de" || len(in.Core.Titles) != 2 {
		t.Errorf("inputs %+v: language or core titles missing", in)
	}
	if sys := systemPromptFor(in.Language, a.nonces[0]); sys != wire.Messages[0].Content {
		t.Error("systemPromptFor(inputs) differs from the received system prompt")
	}
	if usr := buildUser(a.nonces[0], in.Core); usr != wire.Messages[1].Content {
		t.Errorf("buildUser(inputs) differs from the received user prompt:\n got %q\nwant %q", usr, wire.Messages[1].Content)
	}
	if s := rec.Stats(); s.Recorded != 1 || s.Failed != 0 || s.SkippedNoContext != 0 {
		t.Errorf("recorder %+v, want 1 recorded", s)
	}
}

// TestArchivePipelineClusterLabelUnlistedTenant: a topic of tenant B, which
// archive.tenants does not list (only A is), is named; the backend gets the
// call, the archive gets no row, and the recorder counts every call as
// skipped for its tenant.
func TestArchivePipelineClusterLabelUnlistedTenant(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	tenantA := arcTLTenant(t, pool, "arch-tl-a", "arch-tl-a1")
	const scopeB = "arch-tl-b1"
	arcTLTenant(t, pool, "arch-tl-b", scopeB)
	core := []string{arcTLBlock(t, pool, scopeB, "Mandant B Notiz", backends.SensInternal, "b")}
	w6Topic(t, pool, scopeB, core) // hand-written topic rows: see the listed-tenant test

	be := newArcTLBackend(t)
	rec := arcTLRecorder(t, pool, arcTLPolicy(backends.SensCredentials, tenantA))
	Run(context.Background(), arcTLDeps(pool, be.srv.URL), []string{scopeB})
	arcTLSettle(t, pool, rec)

	calls := int64(len(be.received()))
	if calls == 0 {
		t.Fatal("the backend got no call — the test would prove nothing")
	}
	if got := arcTLRows(t, pool); len(got) != 0 {
		t.Errorf("%d archive rows of a tenant that is not listed", len(got))
	}
	if s := rec.Stats(); s.SkippedTenant != calls || s.Recorded != 0 {
		t.Errorf("recorder %+v, want %d skipped for the tenant", s, calls)
	}
}
