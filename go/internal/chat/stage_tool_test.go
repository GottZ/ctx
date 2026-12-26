// D-W6b unit probes for the ctx_store staging tool: the tool is offered ONLY
// by an armed executor, and every outcome shape (staged / gate-reject /
// infrastructure error) is model-safe. The staging itself is integration-
// tested in handler (chat_confirm_integration_test.go) — here the runner is a
// scriptable fake (the QueryRunner test pattern).
package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
)

type fakeStage struct {
	staged *StagedWrite
	reject string
	err    error
	calls  int
}

func (f *fakeStage) StageWrite(_ context.Context, _, _, _ string, _ []string, _ map[string]any) (*StagedWrite, string, error) {
	f.calls++
	return f.staged, f.reject, f.err
}

func (f *fakeStage) StageUpdate(_ context.Context, _ string, _, _, _ *string, _ []string, _ map[string]any) (*StagedWrite, string, error) {
	f.calls++
	return f.staged, f.reject, f.err
}

// unitFakeQuery is the no-op QueryRunner for these unit tests (the richer
// fakeQuery lives behind the integration build tag).
type unitFakeQuery struct{}

func (unitFakeQuery) RunQuery(context.Context, string, []string, backends.Sensitivity, string, int) (QueryResult, error) {
	return QueryResult{}, nil
}

func storeCall(args string) llm.ToolCall {
	return llm.ToolCall{ID: "c1", Function: llm.ToolCallFunction{Name: "ctx_store", Arguments: json.RawMessage(args)}}
}

func TestDefsOfferCtxStoreOnlyWhenArmed(t *testing.T) {
	ex := NewExecutor(nil, &unitFakeQuery{}, 0)
	for _, d := range ex.Defs() {
		if d.Function.Name == "ctx_store" {
			t.Fatalf("unarmed executor must not offer ctx_store")
		}
	}
	if ex.HasStage() {
		t.Fatalf("unarmed executor reports HasStage")
	}

	armed := NewExecutor(nil, &unitFakeQuery{}, 0).WithStage(&fakeStage{})
	found := false
	for _, d := range armed.Defs() {
		if d.Function.Name == "ctx_store" {
			found = true
		}
	}
	if !found || !armed.HasStage() {
		t.Fatalf("armed executor must offer ctx_store (found=%v, HasStage=%v)", found, armed.HasStage())
	}
	// The base def list stays untouched (read-only wiring unchanged, D3-m1).
	if len(toolDefs) != 4 {
		t.Fatalf("base toolDefs mutated: %d", len(toolDefs))
	}
}

func TestRunStoreStagesAndCarriesTheCardPayload(t *testing.T) {
	exp := time.Now().Add(10 * time.Minute).UTC()
	fs := &fakeStage{staged: &StagedWrite{
		PayloadHash: "abc123", Op: "store", Scope: "private", Category: "test",
		Title: "t", Sensitivity: "personal", ContentPreview: "p", ContentChars: 1, ExpiresAt: &exp,
	}}
	ex := NewExecutor(nil, &unitFakeQuery{}, 0).WithStage(fs)

	out := ex.Run(context.Background(), "", nil, "key1", storeCall(`{"category":"test","title":"t","content":"c"}`))
	if !out.OK {
		t.Fatalf("staged outcome must be OK=true (the turn continues): %s", out.Content)
	}
	if out.Staged == nil || out.Staged.PayloadHash != "abc123" {
		t.Fatalf("outcome carries no staged card payload: %+v", out.Staged)
	}
	if !strings.Contains(out.Content, "abc123") || !strings.Contains(out.Content, "NOT saved") {
		t.Fatalf("model content must carry hash + not-saved note: %s", out.Content)
	}
	if string(out.Sensitivity) != "personal" {
		t.Fatalf("outcome sensitivity = %q, want the resolved stage sensitivity", out.Sensitivity)
	}
	if fs.calls != 1 {
		t.Fatalf("stage runner calls = %d, want 1", fs.calls)
	}
}

func TestRunStoreGateRejectIsModelVisible(t *testing.T) {
	ex := NewExecutor(nil, &unitFakeQuery{}, 0).WithStage(&fakeStage{reject: "Cannot write to requested scope"})
	out := ex.Run(context.Background(), "", nil, "key1", storeCall(`{"category":"test","title":"t","content":"c"}`))
	if out.OK || !strings.Contains(out.Content, "Cannot write to requested scope") {
		t.Fatalf("gate reject must be an OK=false outcome carrying the reason: ok=%v content=%s", out.OK, out.Content)
	}
	if out.Staged != nil {
		t.Fatalf("rejected stage must not carry a card payload")
	}
}

func TestRunStoreWithoutRunnerFailsClosed(t *testing.T) {
	ex := NewExecutor(nil, &unitFakeQuery{}, 0)
	out := ex.Run(context.Background(), "", nil, "key1", storeCall(`{"category":"test","title":"t","content":"c"}`))
	if out.OK || !strings.Contains(out.Content, "not available") {
		t.Fatalf("unarmed ctx_store must fail closed: ok=%v content=%s", out.OK, out.Content)
	}
}

func updateCall(args string) llm.ToolCall {
	return llm.ToolCall{ID: "c2", Function: llm.ToolCallFunction{Name: "ctx_update", Arguments: json.RawMessage(args)}}
}

// D-W6c: ctx_update is offered exactly like ctx_store — armed executors only —
// and its staged outcome carries the card payload with the update form fields.
func TestDefsOfferCtxUpdateOnlyWhenArmed(t *testing.T) {
	ex := NewExecutor(nil, &unitFakeQuery{}, 0)
	for _, d := range ex.Defs() {
		if d.Function.Name == "ctx_update" {
			t.Fatalf("unarmed executor must not offer ctx_update")
		}
	}
	armed := NewExecutor(nil, &unitFakeQuery{}, 0).WithStage(&fakeStage{})
	found := false
	for _, d := range armed.Defs() {
		if d.Function.Name == "ctx_update" {
			found = true
		}
	}
	if !found {
		t.Fatalf("armed executor must offer ctx_update")
	}
}

func TestRunUpdateStagesAndCarriesTheCardPayload(t *testing.T) {
	fs := &fakeStage{staged: &StagedWrite{
		PayloadHash: "up456", Op: "update", Scope: "private", Category: "test",
		Title: "target block", TargetID: "0198aaaa-0000-7000-8000-000000000001",
		UpdateFields: []string{"content", "tags"},
	}}
	ex := NewExecutor(nil, &unitFakeQuery{}, 0).WithStage(fs)

	out := ex.Run(context.Background(), "", nil, "key1", updateCall(`{"id":"0198aaaa","content":"neu","tags":[]}`))
	if !out.OK {
		t.Fatalf("staged update outcome must be OK=true: %s", out.Content)
	}
	if out.Staged == nil || out.Staged.Op != "update" || len(out.Staged.UpdateFields) != 2 {
		t.Fatalf("outcome misses the update card payload: %+v", out.Staged)
	}
	if !strings.Contains(out.Content, "up456") || !strings.Contains(out.Content, "NOT applied") {
		t.Fatalf("model content must carry hash + not-applied note: %s", out.Content)
	}
	if fs.calls != 1 {
		t.Fatalf("stage runner calls = %d, want 1", fs.calls)
	}
}

// §9h: the staged-update card carries the TARGET block's category, title
// and scope (unchanged fields show the current values), and the engine writes
// the tool content with the outcome sensitivity into history and turnMax. A
// credentials-class target must therefore tag the outcome credentials — never
// public — or its title reaches a lower-trust backend on the next turn. An
// unknown target sensitivity (runner did not report one) fails closed.
func TestRunUpdateOutcomeCarriesTargetSensitivity(t *testing.T) {
	cases := map[string]string{
		"credentials": "credentials",
		"personal":    "personal",
		"public":      "public",
		"":            "credentials",
	}
	for target, want := range cases {
		fs := &fakeStage{staged: &StagedWrite{
			PayloadHash: "up789", Op: "update", Scope: "private", Category: "ops",
			Title: "prod db password", TargetID: "0198aaaa-0000-7000-8000-000000000002",
			UpdateFields: []string{"tags"}, TargetSensitivity: target,
		}}
		ex := NewExecutor(nil, &unitFakeQuery{}, 0).WithStage(fs)
		out := ex.Run(context.Background(), "", nil, "key1", updateCall(`{"id":"0198aaaa","tags":["x"]}`))
		if !out.OK {
			t.Fatalf("target %q: staged update must be OK=true: %s", target, out.Content)
		}
		if string(out.Sensitivity) != want {
			t.Errorf("target %q: outcome sensitivity = %q, want %q", target, out.Sensitivity, want)
		}
		if strings.Contains(out.Content, "target_sensitivity") {
			t.Errorf("target %q: internal target sensitivity leaked into the card JSON: %s", target, out.Content)
		}
	}
}

func TestRunUpdateRequiresID(t *testing.T) {
	ex := NewExecutor(nil, &unitFakeQuery{}, 0).WithStage(&fakeStage{})
	out := ex.Run(context.Background(), "", nil, "key1", updateCall(`{"content":"neu"}`))
	if out.OK || !strings.Contains(out.Content, "id is required") {
		t.Fatalf("ctx_update without id must reject: ok=%v content=%s", out.OK, out.Content)
	}
}

func TestRunUpdateWithoutRunnerFailsClosed(t *testing.T) {
	ex := NewExecutor(nil, &unitFakeQuery{}, 0)
	out := ex.Run(context.Background(), "", nil, "key1", updateCall(`{"id":"x","content":"neu"}`))
	if out.OK || !strings.Contains(out.Content, "not available") {
		t.Fatalf("unarmed ctx_update must fail closed: ok=%v content=%s", out.OK, out.Content)
	}
}
