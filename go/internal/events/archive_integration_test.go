//go:build integration

// The call archive (#680) on the production paths of the two events arms
// that call a model:
//
//   - distill-insights: distillOnce → distillOneCall → distillCall →
//     llm.ChainCall.Do, the a8 wiring (a real backend pool with an httptest
//     row, a real dispatcher, the steerable source as the reader);
//   - sensitivity-audit: StartSensitivityAudit → auditTenantScope →
//     store.PickAuditBlocks → auditOneBlock → s.classify, which stays the
//     production llm.ClassifyBlockBool (NewScheduler's value, never swapped
//     here).
//
// What is faked is the model, not the pipeline: every row is held against the
// bytes the backend received and sent, and its inputs against the prompt the
// pure builders render from them.
//
//	go test -tags=integration ./internal/events/ -run TestArchivePipeline -count=1 -v
package events

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// arcEVAuditPipeline is the llmlog channel of llm.ClassifyBlockBool.
const arcEVAuditPipeline = "sensitivity-audit"

// arcEVBackend is an OpenAI-shaped chat backend: it answers with whatever
// answer returns for the call's system and user prompt and keeps every
// request body as it arrived and every response body as it was sent.
type arcEVBackend struct {
	srv    *httptest.Server
	answer func(system, user string) string
	mu     sync.Mutex
	reqs   [][]byte
	resps  [][]byte
}

func newArcEVBackend(t *testing.T, answer func(system, user string) string) *arcEVBackend {
	t.Helper()
	b := &arcEVBackend{answer: answer}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		var sys, usr string
		for _, m := range body.Messages {
			switch m.Role {
			case "system":
				sys = m.Content
			case "user":
				usr = m.Content
			}
		}
		out, _ := json.Marshal(map[string]any{
			"id": "arch-ev", "object": "chat.completion", "model": "m",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": b.answer(sys, usr)},
			}},
			"usage": map[string]any{"prompt_tokens": 900, "completion_tokens": 40},
		})
		b.mu.Lock()
		b.reqs = append(b.reqs, raw)
		b.resps = append(b.resps, out)
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *arcEVBackend) seen() (reqs, resps [][]byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([][]byte(nil), b.reqs...), append([][]byte(nil), b.resps...)
}

// arcEVRecorder installs a recorder with pol and switches the archive on;
// both are undone at the end of the test.
func arcEVRecorder(t *testing.T, pool *pgxpool.Pool, pol record.Policy) *record.Recorder {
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

func arcEVPolicy(pipeline string, maxSens backends.Sensitivity, tenants ...string) record.Policy {
	pol := record.Policy{
		Record: true, Tenants: map[string]bool{}, Pipelines: map[string]bool{pipeline: true},
		MaxSensitivity: string(maxSens), MaxBytes: 1 << 30, PipelineShare: 1,
	}
	for _, tn := range tenants {
		pol.Tenants[tn] = true
	}
	return pol
}

// arcEVTenant creates a tenant owning scope and returns its id.
func arcEVTenant(t *testing.T, pool *pgxpool.Pool, slug, scope string) string {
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

// arcEVBlock writes one block through the production write path
// (store.UpsertBlock) with the DDL's sensitivity (source 'default', the state
// the audit picks) and returns it.
func arcEVBlock(t *testing.T, pool *pgxpool.Pool, scope, category, title, content string) *store.Block {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), pool, category, title, content, nil, nil, scope, true,
		store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatalf("upsert %s: %v", title, err)
	}
	return b
}

func arcEVSettle(t *testing.T, pool *pgxpool.Pool, rec *record.Recorder) {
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

func arcEVUnz(t *testing.T, b []byte) []byte {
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

type arcEVRow struct {
	callID, groupID, pipeline, sensitivity, promptID, promptVariant string
	scopes, blockIDs, nonces                                        []string
	reqZ, respZ, inZ                                                []byte
}

func arcEVRows(t *testing.T, pool *pgxpool.Pool) []arcEVRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT call_id::text, coalesce(group_id::text, ''), pipeline, sensitivity, prompt_id, coalesce(prompt_variant, ''),
		       scopes, coalesce(block_ids, '{}'::uuid[])::text[], coalesce(nonces, '{}'::text[]),
		       request_z, response_z, inputs_z
		  FROM context_call_archive ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []arcEVRow
	for rows.Next() {
		var a arcEVRow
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

// arcEVLogBlocks is the block_ids of the one llmlog row of pipeline that
// carries callID in metadata.call_id; fatal unless there is exactly one.
func arcEVLogBlocks(t *testing.T, pool *pgxpool.Pool, pipeline, callID string) []string {
	t.Helper()
	var n int
	var ids []string
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) OVER (), coalesce(block_ids, '{}'::uuid[])::text[]
		  FROM context_llm_log WHERE pipeline = $1 AND metadata->>'call_id' = $2`, pipeline, callID).
		Scan(&n, &ids); err != nil || n != 1 {
		t.Fatalf("llmlog rows of %s with call_id %s: %d (err %v), want 1", pipeline, callID, n, err)
	}
	return ids
}

// arcEVMessages is the system and user prompt of a chat request body.
func arcEVMessages(t *testing.T, req []byte) (system, user string) {
	t.Helper()
	var wire struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(req, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Messages) != 2 || wire.Messages[0].Role != "system" || wire.Messages[1].Role != "user" {
		t.Fatalf("messages on the wire: %+v, want system + user", wire.Messages)
	}
	return wire.Messages[0].Content, wire.Messages[1].Content
}

// arcEVMatch is the index of the received request req is, -1 for none.
func arcEVMatch(sent [][]byte, used []bool, req []byte) int {
	for i, b := range sent {
		if !used[i] && bytes.Equal(b, req) {
			return i
		}
	}
	return -1
}

func arcEVSorted(xs []string) []string {
	out := slices.Clone(xs)
	slices.Sort(out)
	return out
}

// The distill-insights pipeline.

// arcEVDistillBlocks writes the blocks the steerable source hands out through
// the production write path, in the arm's scope: the recorder holds every
// block a row names (a hard delete takes the row), so a row over ids that
// exist in no table would be skipped as gone.
func arcEVDistillBlocks(t *testing.T, pool *pgxpool.Pool, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		b := arcEVBlock(t, pool, dfScope, dfCategory, fmt.Sprintf("arch distill checkpoint %d", i),
			fmt.Sprintf("[%d] %s", i, a8Body))
		ids = append(ids, b.ID)
	}
	return ids
}

// TestArchivePipelineDistillListedTenant: the distiller is a global arm — it
// reads only the default tenant's resolved scope (distillScope, gate 5), so
// the listed tenant of this case is the default tenant. One tick over two
// chunks of two blocks makes one call; the archive holds one row with the
// pipeline, the arm's scope, every block a rendering shows (body and every
// variant), the call's fixed credentials, the llmlog row's call_id, the wire
// both ways, and inputs that render the received prompt again.
func TestArchivePipelineDistillListedTenant(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	ids := arcEVDistillBlocks(t, pool, 2)

	be := newArcEVBackend(t, func(sys, usr string) string {
		a, _ := a8AnswerFromPrompt(a8Request{System: sys, User: usr})
		return a
	})
	s := a8Scheduler(pool, a8Config(), a8Source(ids), a8Pool(be.srv.URL))
	rec := arcEVRecorder(t, pool, arcEVPolicy(distillPipeline, backends.SensCredentials, store.DefaultTenantID))

	s.distillOnce(ctx, dfNoDemand)
	arcEVSettle(t, pool, rec)

	sent, answers := be.seen()
	if len(sent) != 1 {
		t.Fatalf("backend calls %d, want 1 (two chunks, rows_per_call 5)", len(sent))
	}
	got := arcEVRows(t, pool)
	if len(got) != 1 {
		t.Fatalf("archive rows = %d, want 1 (recorder %+v)", len(got), rec.Stats())
	}
	a := got[0]
	if a.pipeline != distillPipeline || a.promptID != promptDistill.ID || a.promptVariant != "" {
		t.Errorf("identity: pipeline %q prompt %q/%q", a.pipeline, a.promptID, a.promptVariant)
	}
	if !slices.Equal(a.scopes, []string{dfScope}) {
		t.Errorf("scopes %v, want [%s] (the arm's one scope)", a.scopes, dfScope)
	}
	if a.sensitivity != string(backends.SensCredentials) {
		t.Errorf("sensitivity %q, want credentials (the call's fixed requirement)", a.sensitivity)
	}
	if a.groupID != "" {
		t.Errorf("group %q: a distill call opens no group", a.groupID)
	}

	req, resp := arcEVUnz(t, a.reqZ), arcEVUnz(t, a.respZ)
	if !bytes.Equal(req, sent[0]) {
		t.Error("archived request differs from the body the backend received")
	}
	if !bytes.Equal(resp, answers[0]) {
		t.Error("archived response differs from the bytes the backend sent")
	}

	// The inputs render the received prompt again through the pure builder,
	// over the body the row's identity names (no variant: prompt_variant "").
	var in distillInputs
	if err := json.Unmarshal(arcEVUnz(t, a.inZ), &in); err != nil {
		t.Fatalf("inputs: %v", err)
	}
	if len(a.nonces) != 1 || len(in.Items) != len(ids) {
		t.Fatalf("nonces %v, items %d: want one nonce and the %d items", a.nonces, len(in.Items), len(ids))
	}
	sys, usr, shown, _, err := distillBuildPromptWith(in.Items, distillSystemPrompt, a.nonces[0], in.Budget)
	if err != nil {
		t.Fatal(err)
	}
	wireSys, wireUsr := arcEVMessages(t, req)
	if sys != wireSys {
		t.Error("distillBuildPromptWith(inputs) differs from the received system prompt")
	}
	if usr != wireUsr {
		t.Errorf("distillBuildPromptWith(inputs) differs from the received user prompt:\n got %q\nwant %q", usr, wireUsr)
	}

	// block_ids: every block a rendering of the call shows — the body's and
	// every variant's budget pass, rendered from the same inputs and nonce.
	want := slices.Clone(shown.blockIDs)
	for name, body := range distillVariants {
		_, _, vs, _, verr := distillBuildPromptWith(in.Items, body, a.nonces[0], in.Budget)
		if verr != nil {
			t.Fatalf("variant %s: %v", name, verr)
		}
		want = append(want, vs.blockIDs...)
	}
	want = callarchive.SortedSet(want...)
	if !slices.Equal(arcEVSorted(a.blockIDs), want) {
		t.Errorf("block_ids %v, want every rendering's %v", a.blockIDs, want)
	}
	if !slices.Equal(want, arcEVSorted(ids)) {
		t.Errorf("the renderings show %v, the source handed out %v", want, ids)
	}
	if logIDs := arcEVLogBlocks(t, pool, distillPipeline, a.callID); !slices.Equal(arcEVSorted(logIDs), arcEVSorted(a.blockIDs)) {
		t.Errorf("llmlog block_ids %v, archive block_ids %v", logIDs, a.blockIDs)
	}
	if st := rec.Stats(); st.Recorded != 1 || st.Failed != 0 || st.SkippedNoContext != 0 {
		t.Errorf("recorder %+v, want 1 recorded", st)
	}
}

// TestArchivePipelineDistillUnlistedTenant: archive.tenants lists tenant A
// only; the distiller runs on the default tenant's scope, which is not
// listed. The backend gets the call, the archive no row, and every call is
// counted as skipped for its tenant (not as gone: the blocks exist).
func TestArchivePipelineDistillUnlistedTenant(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	tenantA := arcEVTenant(t, pool, "arch-ds-a", "arch-ds-a1")
	ids := arcEVDistillBlocks(t, pool, 2)

	be := newArcEVBackend(t, func(sys, usr string) string {
		a, _ := a8AnswerFromPrompt(a8Request{System: sys, User: usr})
		return a
	})
	s := a8Scheduler(pool, a8Config(), a8Source(ids), a8Pool(be.srv.URL))
	rec := arcEVRecorder(t, pool, arcEVPolicy(distillPipeline, backends.SensCredentials, tenantA))
	s.distillOnce(context.Background(), dfNoDemand)
	arcEVSettle(t, pool, rec)

	sent, _ := be.seen()
	calls := int64(len(sent))
	if calls == 0 {
		t.Fatal("the backend got no call — the test would prove nothing")
	}
	if got := arcEVRows(t, pool); len(got) != 0 {
		t.Errorf("%d archive rows of a tenant that is not listed", len(got))
	}
	if st := rec.Stats(); st.SkippedTenant != calls || st.Recorded != 0 || st.SkippedGone != 0 {
		t.Errorf("recorder %+v, want %d skipped for the tenant", st, calls)
	}
}

// The sensitivity-audit pipeline.

// arcEVAuditScheduler is a scheduler with the production classify, a real
// dispatcher and one local classify row at host. The configured home scope
// is the default tenant's; a created tenant's audit falls back to its own
// identity scope (effectiveHomeScope).
func arcEVAuditScheduler(pool *pgxpool.Pool, host string) *Scheduler {
	cfg := &config.Config{
		Pool:      config.PoolConfig{LLMAuditMinSensitivity: backends.SensInternal},
		Scheduler: config.SchedulerConfig{HomeScope: "private"},
	}
	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{{
		ID: "arch-classify", Name: "arch-classify", Host: host,
		Protocol: backends.ProtocolOpenAI, Model: "m",
		Trust: backends.TrustFull, Locality: backends.LocalityLAN,
		Enabled: true, Priority: 100, Roles: []string{backends.RoleClassify},
	}})
	s := NewScheduler(pool, config.NewStore(cfg), bp, StartupConfig{})
	s.SetDispatcher(dispatch.New(nil, dispatch.DefaultSettings()))
	return s
}

// arcEVAuditNo answers "no" to every question, so both questions are asked
// about every block (ParseClassifyAnswer; auditOneBlock asks the personal
// question only after a "no" to the credentials question).
func arcEVAuditNo(string, string) string { return `{"answer": false}` }

// arcEVRunAudit starts a live audit run over every tenant and waits for it.
func arcEVRunAudit(t *testing.T, s *Scheduler) AuditStatus {
	t.Helper()
	if err := s.StartSensitivityAudit(false, 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		st := s.SensitivityAuditStatus()
		if !st.Running && !st.FinishedAt.IsZero() {
			if st.Aborted || st.LastError != "" {
				t.Fatalf("audit aborted: %+v", st)
			}
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit still running after 90 s: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// arcEVAuditInputs mirrors llm.classifyInputs (unexported): the JSON the
// archive keeps of one audit question.
type arcEVAuditInputs struct {
	Question string `json:"question"`
	Title    string `json:"title"`
	Content  string `json:"content"`
}

// TestArchivePipelineAuditListedTenant: two unclassified blocks of tenant A,
// which archive.tenants lists, are audited by a live run; the model says
// "no" twice per block, so four calls. Each row names the pipeline, A's
// scope, its block, the chain's credentials and its llmlog row's call_id; the
// two rows of a block share one group and the groups of the two blocks
// differ; the wire is archived byte for byte and the inputs render the
// received prompt again.
func TestArchivePipelineAuditListedTenant(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	const scopeA = "arch-au-a1"
	tenantA := arcEVTenant(t, pool, "arch-au-a", scopeA)
	blocks := map[string]*store.Block{}
	for i := 0; i < 2; i++ {
		b := arcEVBlock(t, pool, scopeA, "learnings", fmt.Sprintf("Audit Notiz %d", i),
			fmt.Sprintf("Messung %d: die Schwelle liegt bei 0,9%d, gemessen am Goldset.", i, i))
		if b.SensitivitySource != "default" {
			t.Fatalf("block %s: sensitivity_source %q, want default (the audit's pick)", b.ID, b.SensitivitySource)
		}
		blocks[b.ID] = b
	}

	be := newArcEVBackend(t, arcEVAuditNo)
	s := arcEVAuditScheduler(pool, be.srv.URL)
	rec := arcEVRecorder(t, pool, arcEVPolicy(arcEVAuditPipeline, backends.SensCredentials, tenantA))
	arcEVRunAudit(t, s)
	arcEVSettle(t, pool, rec)

	sent, answers := be.seen()
	got := arcEVRows(t, pool)
	if len(got) != 4 {
		t.Fatalf("archive rows = %d, want 4 (two questions for each of two blocks; %d calls, recorder %+v)",
			len(got), len(sent), rec.Stats())
	}
	used := make([]bool, len(sent))
	groups := map[string]string{} // block -> group
	questions := map[string][]string{}
	for i, a := range got {
		req := arcEVUnz(t, a.reqZ)
		j := arcEVMatch(sent, used, req)
		if j < 0 {
			t.Errorf("row %d: archived request is none of the bodies the backend received", i)
			continue
		}
		used[j] = true
		if !bytes.Equal(arcEVUnz(t, a.respZ), answers[j]) {
			t.Errorf("row %d: archived response differs from the bytes the backend sent", i)
		}
		if a.pipeline != arcEVAuditPipeline || a.sensitivity != string(backends.SensCredentials) {
			t.Errorf("row %d: pipeline %q sensitivity %q", i, a.pipeline, a.sensitivity)
		}
		if !slices.Equal(a.scopes, []string{scopeA}) {
			t.Errorf("row %d: scopes %v, want [%s]", i, a.scopes, scopeA)
		}
		if len(a.blockIDs) != 1 || blocks[a.blockIDs[0]] == nil {
			t.Errorf("row %d: block_ids %v, want one of A's blocks", i, a.blockIDs)
			continue
		}
		blk := blocks[a.blockIDs[0]]
		if logIDs := arcEVLogBlocks(t, pool, arcEVAuditPipeline, a.callID); !slices.Equal(logIDs, a.blockIDs) {
			t.Errorf("row %d: llmlog block_ids %v, archive %v", i, logIDs, a.blockIDs)
		}
		if a.groupID == "" {
			t.Errorf("row %d: no group", i)
		} else if g, ok := groups[blk.ID]; ok && g != a.groupID {
			t.Errorf("row %d: block %s in groups %s and %s, want one", i, blk.ID, g, a.groupID)
		} else {
			groups[blk.ID] = a.groupID
		}
		if len(a.nonces) != 0 {
			t.Errorf("row %d: nonces %v — the classify prompt draws none", i, a.nonces)
		}

		// The inputs are the question, title and content the received prompt
		// carries. buildClassifyUser is unexported in llm and its Bench shims
		// are the gold bench's alone (goldbench's bench seam test); the byte
		// for byte render of the archived inputs is llm's
		// TestArchiveClassifyInputsRenderThePrompt.
		var in arcEVAuditInputs
		if err := json.Unmarshal(arcEVUnz(t, a.inZ), &in); err != nil {
			t.Fatalf("row %d: inputs: %v", i, err)
		}
		if in.Title != blk.Title || in.Content != blk.Content {
			t.Errorf("row %d: inputs name title %q content %q, the block %q / %q", i, in.Title, in.Content, blk.Title, blk.Content)
		}
		wireSys, wireUsr := arcEVMessages(t, req)
		if wireSys == "" || !strings.Contains(wireUsr, in.Title) || !strings.Contains(wireUsr, in.Content) {
			t.Errorf("row %d: the received prompt does not carry the archived title and content", i)
		}
		if !strings.HasPrefix(wireUsr, in.Question) {
			t.Errorf("row %d: the received prompt does not open with the archived question", i)
		}
		questions[blk.ID] = append(questions[blk.ID], in.Question)
	}
	if len(groups) != 2 {
		t.Errorf("groups %v, want one per block", groups)
	}
	seenGroups := map[string]bool{}
	for _, g := range groups {
		if seenGroups[g] {
			t.Errorf("two blocks share group %s", g)
		}
		seenGroups[g] = true
	}
	for id, qs := range questions {
		slices.Sort(qs)
		want := []string{llm.QuestionPersonal, llm.QuestionCredentials}
		slices.Sort(want)
		if !slices.Equal(qs, want) {
			t.Errorf("block %s: questions %q, want both", id, qs)
		}
	}
	if st := rec.Stats(); st.Recorded != 4 || st.Failed != 0 || st.SkippedNoContext != 0 {
		t.Errorf("recorder %+v, want 4 recorded", st)
	}
	// Calls beyond A's four are another tenant's (the default tenant's home
	// scope, if the template carries unclassified blocks) and not listed.
	if st := rec.Stats(); st.SkippedTenant != int64(len(sent))-4 {
		t.Errorf("recorder %+v: %d calls, want every call but A's four skipped for the tenant", st, len(sent))
	}
}

// TestArchivePipelineAuditUnlistedTenant: archive.tenants lists tenant A; an
// unclassified block of tenant B is audited. The backend gets the calls, the
// archive no row, the recorder counts every call as skipped for its tenant.
func TestArchivePipelineAuditUnlistedTenant(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	tenantA := arcEVTenant(t, pool, "arch-au-a", "arch-au-a1")
	arcEVTenant(t, pool, "arch-au-b", "arch-au-b1")
	arcEVBlock(t, pool, "arch-au-b1", "learnings", "Mandant B Notiz", "Eine gewöhnliche Notiz ohne Geheimnis.")

	be := newArcEVBackend(t, arcEVAuditNo)
	s := arcEVAuditScheduler(pool, be.srv.URL)
	rec := arcEVRecorder(t, pool, arcEVPolicy(arcEVAuditPipeline, backends.SensCredentials, tenantA))
	arcEVRunAudit(t, s)
	arcEVSettle(t, pool, rec)

	sent, _ := be.seen()
	calls := int64(len(sent))
	if calls == 0 {
		t.Fatal("the backend got no call — the test would prove nothing")
	}
	if got := arcEVRows(t, pool); len(got) != 0 {
		t.Errorf("%d archive rows of a tenant that is not listed", len(got))
	}
	if st := rec.Stats(); st.SkippedTenant != calls || st.Recorded != 0 {
		t.Errorf("recorder %+v, want %d skipped for the tenant", st, calls)
	}
}

// TestArchivePipelineAuditAboveMaxSensitivity: tenant A is listed, but
// archive.max_sensitivity is personal and every audit row is credentials
// (the chain is fixed on credentials): no row, every call counted as skipped
// for its sensitivity.
func TestArchivePipelineAuditAboveMaxSensitivity(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	const scopeA = "arch-au-a1"
	tenantA := arcEVTenant(t, pool, "arch-au-a", scopeA)
	arcEVBlock(t, pool, scopeA, "learnings", "Audit Notiz", "Eine gewöhnliche Notiz ohne Geheimnis.")

	be := newArcEVBackend(t, arcEVAuditNo)
	s := arcEVAuditScheduler(pool, be.srv.URL)
	rec := arcEVRecorder(t, pool, arcEVPolicy(arcEVAuditPipeline, backends.SensPersonal, tenantA))
	arcEVRunAudit(t, s)
	arcEVSettle(t, pool, rec)

	sent, _ := be.seen()
	calls := int64(len(sent))
	if calls == 0 {
		t.Fatal("the backend got no call — the test would prove nothing")
	}
	if got := arcEVRows(t, pool); len(got) != 0 {
		t.Errorf("%d archive rows above archive.max_sensitivity", len(got))
	}
	if st := rec.Stats(); st.SkippedSensitivity != calls || st.Recorded != 0 || st.SkippedTenant != 0 {
		t.Errorf("recorder %+v, want %d skipped for the sensitivity", st, calls)
	}
}
