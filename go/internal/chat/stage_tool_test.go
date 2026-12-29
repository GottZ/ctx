// D-W6b unit probes for the ctx_store staging tool: the tool is offered ONLY
// by an armed executor, and every outcome shape (staged / gate-reject /
// infrastructure error) is model-safe. The staging itself is integration-
// tested in handler (chat_confirm_integration_test.go) — here the runner is a
// scriptable fake (the QueryRunner test pattern).
package chat

import (
	"context"
	"encoding/json"
	"errors"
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
	level  StageLevel // of the last call
}

func (f *fakeStage) StageWrite(_ context.Context, l StageLevel, _, _, _ string, _ []string, _ map[string]any) (*StagedWrite, string, error) {
	f.calls++
	f.level = l
	return f.staged, f.reject, f.err
}

func (f *fakeStage) StageUpdate(_ context.Context, l StageLevel, _ string, _, _, _ *string, _ []string, _ map[string]any) (*StagedWrite, string, error) {
	f.calls++
	f.level = l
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
		Title: "t", Sensitivity: "credentials", TargetSensitivity: "public", ContentPreview: "p", ContentChars: 1, ExpiresAt: &exp,
	}}
	ex := NewExecutor(nil, &unitFakeQuery{}, 0).WithStage(fs).At(backends.SensPersonal, backends.SensPersonal, "s1")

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
		t.Fatalf("outcome sensitivity = %q, want personal: that of the conversation, not the level a new block takes (issue #750)", out.Sensitivity)
	}
	if fs.calls != 1 {
		t.Fatalf("stage runner calls = %d, want 1", fs.calls)
	}
}

// Issue #750: both staging tools hand the stage the level of the conversation
// their arguments were written from, its id, and the level the model named; an
// executor nobody told a level counts as credentials, and a level that is none
// is refused before anything is staged. The outcome of a store is as sensitive
// as the conversation, or as what the card adds where that is higher.
func TestStagedWritesCarryTheLevelOfTheConversation(t *testing.T) {
	calls := map[string]func(args string) llm.ToolCall{
		"ctx_store":  func(a string) llm.ToolCall { return storeCall(`{"category":"c","title":"t","content":"x"` + a + `}`) },
		"ctx_update": func(a string) llm.ToolCall { return updateCall(`{"id":"0198aaaa","content":"x"` + a + `}`) },
	}
	for tool, call := range calls {
		run := func(ex *Executor, fs *fakeStage, args string) ToolOutcome {
			return ex.WithStage(fs).Run(context.Background(), "", nil, "key1", call(args))
		}
		fs := &fakeStage{staged: &StagedWrite{TargetSensitivity: "public"}}
		run(NewExecutor(nil, &unitFakeQuery{}, 0).At(backends.SensInternal, backends.SensInternal, "s1"), fs, `,"sensitivity":"personal"`)
		if want := (StageLevel{Session: "s1", Conversation: backends.SensInternal, Named: backends.SensPersonal}); fs.level != want {
			t.Errorf("%s: stage level = %+v, want %+v", tool, fs.level, want)
		}
		run(NewExecutor(nil, &unitFakeQuery{}, 0), fs, "")
		if got := fs.level.Floor(); got != backends.SensCredentials {
			t.Errorf("%s: floor of a conversation nobody declared = %s, want credentials", tool, got)
		}
		fs = &fakeStage{staged: &StagedWrite{}}
		if out := run(NewExecutor(nil, &unitFakeQuery{}, 0).At(backends.SensInternal, backends.SensInternal, "s1"), fs, `,"sensitivity":"secret"`); out.OK || fs.calls != 0 || !strings.Contains(out.Content, badLevelMsg) {
			t.Errorf("%s: a level that is none: ok=%v, %d stages, %s", tool, out.OK, fs.calls, out.Content)
		}
	}
	for tool, call := range calls { // a refused write was written all the same
		for name, fs := range map[string]*fakeStage{"rejected": {reject: "no"}, "failed": {err: errors.New("down")}} {
			ex := NewExecutor(nil, &unitFakeQuery{}, 0).WithStage(fs).At(backends.SensInternal, backends.SensInternal, "s1")
			for args, want := range map[string]backends.Sensitivity{`,"sensitivity":"credentials"`: backends.SensCredentials, "": backends.SensPublic} {
				if out := ex.Run(context.Background(), "", nil, "key1", call(args)); out.OK || out.Sensitivity != want {
					t.Errorf("%s %s with %q: ok=%v at %s, want an error at %s", tool, name, args, out.OK, out.Sensitivity, want)
				}
			}
		}
	}
	for _, c := range []struct{ conversation, named, floor backends.Sensitivity }{
		{"public", "", "public"}, {"internal", "public", "internal"}, {"internal", "credentials", "credentials"}, {"", "public", "credentials"},
	} {
		if got := (StageLevel{Conversation: c.conversation, Named: c.named}).Floor(); got != c.floor {
			t.Errorf("floor of a conversation at %q with %q named = %s, want %s", c.conversation, c.named, got, c.floor)
		}
	}
	// The model that names a level says what its text is: the next model call,
	// which is sent that text, is routed at it.
	for _, c := range []struct{ tool, conversation, shown, named, want string }{
		{"ctx_store", "internal", "public", "", "internal"},
		{"ctx_store", "internal", "credentials", "", "credentials"},
		{"ctx_store", "public", "", "", "credentials"},
		{"ctx_store", "internal", "public", "credentials", "credentials"},
		{"ctx_store", "internal", "public", "public", "internal"},
		{"ctx_update", "internal", "public", "", "public"},
		{"ctx_update", "internal", "public", "credentials", "credentials"},
		{"ctx_update", "internal", "personal", "public", "personal"},
	} {
		args := ""
		if c.named != "" {
			args = `,"sensitivity":"` + c.named + `"`
		}
		fs := &fakeStage{staged: &StagedWrite{Sensitivity: "credentials", TargetSensitivity: c.shown}}
		out := NewExecutor(nil, &unitFakeQuery{}, 0).WithStage(fs).At(backends.Sensitivity(c.conversation), backends.Sensitivity(c.conversation), "s1").
			Run(context.Background(), "", nil, "key1", calls[c.tool](args))
		if string(out.Sensitivity) != c.want {
			t.Errorf("%s of a conversation at %s, card %q, named %q: outcome %s, want %s", c.tool, c.conversation, c.shown, c.named, out.Sensitivity, c.want)
		}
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
