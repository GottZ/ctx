package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
)

// variantEngine is an OpenAI-wire engine that records every body and answers
// with status (200: a chat completion).
type variantEngine struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies [][]byte
}

func newVariantEngine(t *testing.T, status int) *variantEngine {
	t.Helper()
	e := &variantEngine{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.bodies = append(e.bodies, b)
		e.mu.Unlock()
		if status != http.StatusOK {
			http.Error(w, "busy", status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, plainAnswer)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *variantEngine) got(t *testing.T) [][]byte {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([][]byte(nil), e.bodies...)
}

// messagesOf decodes a chat body's system and user message.
func messagesOf(t *testing.T, body []byte) (system, user string) {
	t.Helper()
	var m struct {
		Messages []struct{ Role, Content string } `json:"messages"`
	}
	if err := json.Unmarshal(body, &m); err != nil || len(m.Messages) != 2 {
		t.Fatalf("body %s: %v", body, err)
	}
	return m.Messages[0].Content, m.Messages[1].Content
}

// pickRow is the live chat row named name on host, its default entry
// picking picks.
func pickRow(name, host string, picks map[string]string) backends.Backend {
	row := liveChatRow(host)
	row.ID, row.Name = name, name
	mm := map[string]backends.ModelSpec{}
	for k, v := range row.ModelMap {
		v.Prompts = picks
		mm[k] = v
	}
	row.ModelMap = mm
	return row
}

// testVariants is a call's prompt with one variant of the translation body
// (a real body id, so the register knows the pick).
func testVariants() *PromptVariants {
	return &PromptVariants{
		ID:      promptTranslate.ID,
		Systems: map[string]string{"copy-identifiers": "SYSTEM OF THE VARIANT"},
		Users:   map[string]string{"copy-identifiers": "USER OF THE VARIANT"},
	}
}

// TestVariantFollowsTheRowOfTheAttempt is the core of the per-row
// resolution: the prompt is chosen AFTER the row, per attempt. A walk that
// falls from a row picking a variant to a row without a pick sends that row
// the call's own prompt — system AND user — and the other way round; the
// attempts and the answer say which text each row got.
func TestVariantFollowsTheRowOfTheAttempt(t *testing.T) {
	pick := map[string]string{promptTranslate.ID: "copy-identifiers"}
	for _, tc := range []struct {
		name                  string
		firstPick, secondPick map[string]string
		wantFirst, wantSecond [2]string
		wantAnswer            string
	}{
		{"variant row fails over to a row without a pick", pick, nil,
			[2]string{"SYSTEM OF THE VARIANT", "USER OF THE VARIANT"}, [2]string{"system", "user"}, ""},
		{"row without a pick fails over to a variant row", nil, pick,
			[2]string{"system", "user"}, [2]string{"SYSTEM OF THE VARIANT", "USER OF THE VARIANT"}, "copy-identifiers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			down := newVariantEngine(t, http.StatusServiceUnavailable)
			up := newVariantEngine(t, http.StatusOK)
			chain := []backends.Backend{pickRow("first", down.srv.URL, tc.firstPick), pickRow("second", up.srv.URL, tc.secondPick)}
			opts := TranslateOptions(0)
			opts.Variants = testVariants()
			resp, served, attempts, err := ChatChain(context.Background(), chain, backends.RoleTranslate,
				"system", "user", opts, "", 5*time.Second, nil, testAdmission(t, dispatch.ClassBackground))
			if err != nil || served == nil || served.Name != "second" {
				t.Fatalf("walk: served %v err %v", served, err)
			}
			for _, b := range down.got(t) {
				if s, u := messagesOf(t, b); [2]string{s, u} != tc.wantFirst {
					t.Errorf("first row got (%q, %q), want %q", s, u, tc.wantFirst)
				}
			}
			second := up.got(t)
			if len(second) != 1 {
				t.Fatalf("second row got %d requests", len(second))
			}
			if s, u := messagesOf(t, second[0]); [2]string{s, u} != tc.wantSecond {
				t.Errorf("second row got (%q, %q), want %q", s, u, tc.wantSecond)
			}
			if len(attempts) != 2 || attempts[0].PromptVariant != variantName(tc.firstPick) || attempts[1].PromptVariant != tc.wantAnswer {
				t.Errorf("attempts %+v: the chain does not say which text each row got", attempts)
			}
			if resp.PromptVariant != tc.wantAnswer || SentVariant(attempts) != tc.wantAnswer {
				t.Errorf("answer variant %q / SentVariant %q, want %q", resp.PromptVariant, SentVariant(attempts), tc.wantAnswer)
			}
		})
	}
}

func variantName(picks map[string]string) string { return picks[promptTranslate.ID] }

// TestVariantChangesOnlyTheMessages: the row that gets a variant gets the
// same body as without it except for the two message texts — sampling,
// extra_body, thinking: all the row's.
func TestVariantChangesOnlyTheMessages(t *testing.T) {
	e := newVariantEngine(t, http.StatusOK)
	opts := TranslateOptions(0)
	opts.Variants = testVariants()
	walk := func(row backends.Backend) []byte {
		t.Helper()
		if _, _, _, err := ChatChain(context.Background(), []backends.Backend{row}, backends.RoleTranslate,
			"system", "user", opts, "", 5*time.Second, nil, testAdmission(t, dispatch.ClassBackground)); err != nil {
			t.Fatal(err)
		}
		bodies := e.got(t)
		return bodies[len(bodies)-1]
	}
	plain := walk(pickRow("r", e.srv.URL, nil))
	variant := walk(pickRow("r", e.srv.URL, map[string]string{promptTranslate.ID: "copy-identifiers"}))
	want := bytes.Replace(bytes.Replace(plain, []byte(`"system"`), []byte(`"SYSTEM OF THE VARIANT"`), 1),
		[]byte(`"user"`), []byte(`"USER OF THE VARIANT"`), 1)
	if !bytes.Equal(variant, want) {
		t.Errorf("the variant moved more than the messages:\n got %s\nwant %s", variant, want)
	}
}

// TestRowsWithoutAPickKeepTheirWire pins the wire of every internal caller
// (thinking_wire_test.go's list): a row whose entry picks variants of every
// body that has one sends each caller byte for byte the body of the same
// row without picks — for a call that carries no variants, and for a call
// that carries variants of a body the row does not pick.
func TestRowsWithoutAPickKeepTheirWire(t *testing.T) {
	cap := newThinkingCapture(t, plainAnswer)
	plain := liveChatRow(cap.srv.URL)
	all := map[string]string{}
	for _, v := range prompts.AllVariants() {
		all[v.ID] = v.Variant
	}
	picksAll := pickRow(plain.Name, cap.srv.URL, all)
	picksOther := pickRow(plain.Name, cap.srv.URL, map[string]string{"llm.systemPromptV52": "plain-text"})
	for _, c := range internalCallers {
		want := chainBody(t, plain, cap, c.caller, c.role, c.opts, c.format)
		if got := chainBody(t, picksAll, cap, c.caller, c.role, c.opts, c.format); !bytes.Equal(got, want) {
			t.Errorf("caller %q without variants on a row picking all: the wire moved:\n got %s\nwant %s", c.caller, got, want)
		}
		withOther := c.opts
		withOther.Variants = testVariants() // the translation body: picksOther names another
		if got := chainBody(t, picksOther, cap, c.caller, c.role, withOther, c.format); !bytes.Equal(got, want) {
			t.Errorf("caller %q with variants of a body the row does not pick: the wire moved:\n got %s\nwant %s", c.caller, got, want)
		}
	}
}

// TestPickWithoutTheCallsRenderingSendsTheBody: a row naming a variant the
// call does not carry (a row written past the validation, or a variant this
// call has no rendering of) gets the call's own prompt, and the attempt says
// so.
func TestPickWithoutTheCallsRenderingSendsTheBody(t *testing.T) {
	e := newVariantEngine(t, http.StatusOK)
	opts := TranslateOptions(0)
	opts.Variants = &PromptVariants{ID: promptTranslate.ID, Systems: map[string]string{}}
	row := pickRow("r", e.srv.URL, map[string]string{promptTranslate.ID: "copy-identifiers"})
	resp, _, attempts, err := ChatChain(context.Background(), []backends.Backend{row}, backends.RoleTranslate,
		"system", "user", opts, "", 5*time.Second, nil, testAdmission(t, dispatch.ClassBackground))
	if err != nil {
		t.Fatal(err)
	}
	if s, u := messagesOf(t, e.got(t)[0]); s != "system" || u != "user" {
		t.Errorf("got (%q, %q), want the call's own prompt", s, u)
	}
	if resp.PromptVariant != "" || attempts[0].PromptVariant != "" {
		t.Errorf("variant %q / %q reported for the body", resp.PromptVariant, attempts[0].PromptVariant)
	}
}

// TestStampSentVariant: the row-defining attempt decides — the variant's
// identity (name and its own version next to the body's id) and the prompt
// actually sent on a body-carrying row; a body answer, a walk without wire
// contact and a nil set leave the entry exactly as the caller stamped it.
func TestStampSentVariant(t *testing.T) {
	v := testVariants()
	fresh := func() *llmlog.Entry {
		e := &llmlog.Entry{RequestSystem: "system", RequestUser: "user"}
		e.StampPrompt(promptTranslate)
		return e
	}
	e := fresh()
	StampSentVariant(e, v, []ChainAttempt{{Backend: "a", Class: "gateway", PromptVariant: ""}, {Backend: "b", Class: "ok", PromptVariant: "copy-identifiers"}})
	if e.Metadata["prompt_id"] != promptTranslate.ID || e.Metadata["prompt_variant"] != "copy-identifiers" ||
		e.Metadata["prompt_version"] != promptTranslateCopyIdentifiers.Version {
		t.Errorf("metadata %v, want the variant's identity", e.Metadata)
	}
	if e.RequestSystem != "SYSTEM OF THE VARIANT" || e.RequestUser != "USER OF THE VARIANT" {
		t.Errorf("bodies (%q, %q), want what the variant row was sent", e.RequestSystem, e.RequestUser)
	}

	for name, attempts := range map[string][]ChainAttempt{
		"body answered":   {{Backend: "a", Class: "gateway", PromptVariant: "copy-identifiers"}, {Backend: "b", Class: "ok"}},
		"no wire contact": {{Backend: "a", Class: "no_model"}},
		"no attempts":     nil,
	} {
		e := fresh()
		want, _ := json.Marshal(e)
		StampSentVariant(e, v, attempts)
		if got, _ := json.Marshal(e); !bytes.Equal(got, want) {
			t.Errorf("%s: the entry moved: %s, want %s", name, got, want)
		}
	}
	e = fresh()
	want, _ := json.Marshal(e)
	StampSentVariant(e, nil, []ChainAttempt{{Backend: "b", Class: "ok", PromptVariant: "copy-identifiers"}})
	if got, _ := json.Marshal(e); !bytes.Equal(got, want) {
		t.Errorf("nil set: the entry moved: %s", got)
	}

	// The last wire attempt defines the row, a later no_model does not.
	if got := SentVariant([]ChainAttempt{{Class: "gateway", PromptVariant: "x"}, {Class: "no_model"}}); got != "x" {
		t.Errorf("SentVariant past a trailing no_model = %q, want x", got)
	}
	// A slim row carries no bodies, and gets none.
	slim := &llmlog.Entry{}
	slim.StampPrompt(promptTranslate)
	StampSentVariant(slim, v, []ChainAttempt{{Class: "ok", PromptVariant: "copy-identifiers"}})
	if slim.RequestSystem != "" || slim.RequestUser != "" || slim.Metadata["prompt_variant"] != "copy-identifiers" {
		t.Errorf("slim row %+v", slim)
	}
}

// TestSelectedVariants: the picks of a chain for one body, sorted and once
// each; a name the register does not know is left out (pick sends the body).
func TestSelectedVariants(t *testing.T) {
	id := promptTranslate.ID
	chain := []backends.Backend{
		pickRow("a", "http://a", map[string]string{id: "copy-identifiers"}),
		pickRow("b", "http://b", nil),
		pickRow("c", "http://c", map[string]string{id: "copy-identifiers"}),
		pickRow("d", "http://d", map[string]string{id: "no-such-variant"}),
	}
	if got := SelectedVariants(chain, backends.RoleTranslate, id); len(got) != 1 || got[0] != "copy-identifiers" {
		t.Errorf("SelectedVariants = %v", got)
	}
	if got := SelectedVariants(chain, backends.RoleTranslate, promptSynthesisV52.ID); got != nil {
		t.Errorf("SelectedVariants of a body no row picks = %v", got)
	}
}

// TestTranslationVariantIsTheMeasuredText: the system prompt a row picking
// copy-identifiers gets is byte for byte the text the measurement sent
// (testdata copy of the measured file) — the numbers hold for this code.
func TestTranslationVariantIsTheMeasuredText(t *testing.T) {
	want, err := os.ReadFile("testdata/prompt-variants/translate-v2-kopierregel-zeichen.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := translationVariants.Systems["copy-identifiers"]; got != string(want) {
		t.Errorf("copy-identifiers is not the measured text:\n got %q\nwant %q", got, want)
	}
	for _, v := range prompts.Variants(promptTranslate.ID) {
		if _, ok := translationVariants.Systems[v.Variant]; !ok {
			t.Errorf("registered variant %q has no rendering — a row picking it would get the body", v.Variant)
		}
	}
}

// TestTranslateQueryFollowsTheRow: the query translation through the pool —
// a row picking copy-identifiers is sent the measured text, a fallback to a
// row without a pick the body; the answer runs the same validator either way.
func TestTranslateQueryFollowsTheRow(t *testing.T) {
	down := newVariantEngine(t, http.StatusServiceUnavailable)
	up := newVariantEngine(t, http.StatusOK)
	first := pickRow("first", down.srv.URL, map[string]string{promptTranslate.ID: "copy-identifiers"})
	first.Priority = 100
	second := pickRow("second", up.srv.URL, nil)
	second.Priority = 50
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{first, second})
	got, err := TranslateQuery(context.Background(), nil, bpool, nil, "", backends.SensInternal, "Wie geht das", "", 0, testAdmission(t, dispatch.ClassInteractive))
	if err != nil || got != "ok" {
		t.Fatalf("TranslateQuery = %q, %v", got, err)
	}
	for _, b := range down.got(t) {
		if s, _ := messagesOf(t, b); s != translationSystemPromptCopyIdentifiers {
			t.Errorf("the picking row got %q", s)
		}
	}
	if len(down.got(t)) == 0 {
		t.Fatal("the picking row was never asked")
	}
	if s, _ := messagesOf(t, up.got(t)[0]); s != translationSystemPrompt {
		t.Errorf("the fallback row got %q, want the body", s)
	}
}

// TestSynthesisVariantIsTheMeasuredText: rendered with the measurement's
// nonce, the plain-text variant is byte for byte the measured system prompt;
// with a temporal <context> the tail still comes last, as measured.
func TestSynthesisVariantIsTheMeasuredText(t *testing.T) {
	want, err := os.ReadFile("testdata/prompt-variants/synthesis-s1-kurzform.txt")
	if err != nil {
		t.Fatal(err)
	}
	const measuredNonce = "1b3767ee43e4602a"
	v := synthesisVariants[promptSynthesisV52.ID]["plain-text"]
	sources := []Source{{ID: "1", Title: "t", Category: "c", Content: "content", Score: 0.5}}
	system, user := buildPromptWith(v, measuredNonce, time.Now(), "q", sources, nil, nil, MaxBlockChars)
	if system != string(want) {
		t.Errorf("plain-text is not the measured text:\n got %q\nwant %q", system, want)
	}
	bodySystem, bodyUser := buildPromptWith(synthesisVariant{body: systemPromptV52}, measuredNonce, time.Now(), "q", sources, nil, nil, MaxBlockChars)
	if bodyUser != user {
		t.Error("the variant moved the user prompt")
	}
	if bodySystem == system || strings.Contains(bodySystem, "<format>") {
		t.Error("the body carries the variant's text")
	}
	end := "2026-12-31"
	withContext, _ := buildPromptWith(v, measuredNonce, time.Now(), "q", sources, nil, []TemporalDate{{Ref: "gestern", Date: "2026-12-13", End: &end}}, MaxBlockChars)
	if !strings.HasSuffix(withContext, "</context>"+plainTextFormat) {
		t.Errorf("the tail does not come after the temporal context: …%q", withContext[max(0, len(withContext)-200):])
	}
	if _, _, ok := BuildPromptVariant("no-such-variant", "q", sources, nil, SynthesisSettings{}); ok {
		t.Error("BuildPromptVariant accepted a variant the body does not have")
	}
	if _, _, ok := BuildPromptVariant("plain-text", "q", sources, nil, SynthesisSettings{PromptVersion: PromptVersionV6}); ok {
		t.Error("the v6 body has no plain-text variant")
	}
}

// synthRow is a synthesis row with a declared window (the budget is a
// property of the chain) and picks on its default entry.
func synthRow(name, host string, numCtx int, picks map[string]string) backends.Backend {
	row := pickRow(name, host, picks)
	row.NumCtx = numCtx
	return row
}

// TestSynthesizeFollowsTheRow: the synthesis builds the body and the variant
// a row of its chain picks over ONE nonce; the picking row is sent the
// variant, the fallback row the body — same user prompt where the budget did
// not bind — and a chain without a pick builds and sends the body alone.
func TestSynthesizeFollowsTheRow(t *testing.T) {
	settings := SynthesisSettings{ScoreThreshold: 0.001, ConfidentThreshold: 0.008, PromptVersion: PromptVersionV52}
	sources := []Source{{ID: "00000000-0000-0000-0000-000000000001", Title: "t", Category: "c", Content: "body of the source", Score: 0.5, AgeDays: 1}}
	pick := map[string]string{promptSynthesisV52.ID: "plain-text"}

	down := newVariantEngine(t, http.StatusServiceUnavailable)
	up := newVariantEngine(t, http.StatusOK)
	first := synthRow("first", down.srv.URL, 32768, pick)
	first.Priority = 100
	second := synthRow("second", up.srv.URL, 32768, nil)
	second.Priority = 50
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{first, second})
	if _, err := Synthesize(context.Background(), nil, bpool, nil, settings, backends.SensInternal, "q", sources, nil, "", "", testAdmission(t, dispatch.ClassInteractive)); err != nil {
		t.Fatal(err)
	}
	downBodies := down.got(t)
	if len(downBodies) == 0 {
		t.Fatal("the picking row was never asked")
	}
	vSys, vUser := messagesOf(t, downBodies[0])
	bSys, bUser := messagesOf(t, up.got(t)[0])
	if !strings.HasSuffix(vSys, plainTextFormat) || !strings.Contains(vSys, "no headings, no lists") {
		t.Errorf("the picking row did not get plain-text: …%q", vSys[max(0, len(vSys)-160):])
	}
	if strings.Contains(bSys, "<format>") || !strings.Contains(bSys, "Maximum 3 sentences.") {
		t.Errorf("the fallback row did not get the body: …%q", bSys[max(0, len(bSys)-160):])
	}
	if vUser != bUser {
		t.Error("an unbound budget gave the variant another user prompt")
	}
	// One nonce over both renderings: the rule in either system prompt names
	// the id the user prompt's markers carry.
	nonce := nonceIn(t, bUser)
	if !strings.Contains(vSys, "id="+nonce) || !strings.Contains(bSys, "id="+nonce) {
		t.Error("the two renderings do not share the nonce of the user prompt")
	}

	// A chain without a pick: the body alone, byte for byte what BuildPrompt
	// renders (modulo the nonce).
	plain := newVariantEngine(t, http.StatusOK)
	only := backends.NewPool(nil, nil)
	only.SeedSnapshotForTest([]backends.Backend{synthRow("only", plain.srv.URL, 32768, nil)})
	if _, err := Synthesize(context.Background(), nil, only, nil, settings, backends.SensInternal, "q", sources, nil, "", "", testAdmission(t, dispatch.ClassInteractive)); err != nil {
		t.Fatal(err)
	}
	gotSys, gotUser := messagesOf(t, plain.got(t)[0])
	wantSys, wantUser := BuildPrompt("q", sources, nil, settings)
	n := nonceIn(t, gotUser)
	wn := nonceIn(t, wantUser)
	if strings.ReplaceAll(gotSys, n, wn) != wantSys || strings.ReplaceAll(gotUser, n, wn) != wantUser {
		t.Error("a chain without a pick no longer sends the body as BuildPrompt renders it")
	}
}

// TestSynthesizeVariantGetsItsOwnBudgetPass: where the budget binds, the
// variant's longer system prompt leaves less room for the sources — the
// picking row gets its own, shorter user prompt that fits, and the row
// without a pick keeps the body's cut, the same as a chain without any pick.
func TestSynthesizeVariantGetsItsOwnBudgetPass(t *testing.T) {
	settings := SynthesisSettings{ScoreThreshold: 0.001, ConfidentThreshold: 0.008, PromptVersion: PromptVersionV52}
	long := strings.Repeat("word ", 2400)
	sources := []Source{
		{ID: "00000000-0000-0000-0000-000000000001", Title: "a", Category: "c", Content: long, Score: 0.9, AgeDays: 1},
		{ID: "00000000-0000-0000-0000-000000000002", Title: "b", Category: "c", Content: long, Score: 0.8, AgeDays: 1},
	}
	pick := map[string]string{promptSynthesisV52.ID: "plain-text"}
	// 4 320 runes: the two sources overflow it, the budget binds, and the
	// last source keeps text in both renderings (at 2 048 tokens, with the
	// markup charged since #733, the variant's longer system prompt leaves it
	// none and the pass leaves it out).
	const window = 2400
	run := func(rows ...backends.Backend) {
		t.Helper()
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest(rows)
		if _, err := Synthesize(context.Background(), nil, bpool, nil, settings, backends.SensInternal, "q", sources, nil, "", "", testAdmission(t, dispatch.ClassInteractive)); err != nil {
			t.Fatal(err)
		}
	}
	down := newVariantEngine(t, http.StatusServiceUnavailable)
	up := newVariantEngine(t, http.StatusOK)
	first := synthRow("first", down.srv.URL, window, pick)
	first.Priority = 100
	second := synthRow("second", up.srv.URL, window, nil)
	second.Priority = 50
	run(first, second)
	alone := newVariantEngine(t, http.StatusOK)
	run(synthRow("alone", alone.srv.URL, window, nil))

	vSys, vUser := messagesOf(t, down.got(t)[0])
	bSys, bUser := messagesOf(t, up.got(t)[0])
	_, aUser := messagesOf(t, alone.got(t)[0])
	if vUser == bUser {
		t.Fatal("the budget did not bind — the fixture measures nothing")
	}
	if !strings.HasSuffix(vSys, plainTextFormat) {
		t.Error("the picking row did not get plain-text")
	}
	// The pass only shortened the last source here, so the sources lost
	// exactly what the system prompt gained — tail included.
	if lost, gained := len([]rune(bUser))-len([]rune(vUser)), len([]rune(vSys))-len([]rune(bSys)); lost != gained || gained <= len([]rune(plainTextFormat)) {
		t.Errorf("the variant's sources lost %d runes for a system prompt %d runes longer: its pass did not charge all of its system prompt", lost, gained)
	}
	if strings.ReplaceAll(bUser, nonceIn(t, bUser), "N") != strings.ReplaceAll(aUser, nonceIn(t, aUser), "N") {
		t.Error("the row without a pick lost source text to the variant of another row")
	}
}

// nonceIn is the nonce of the first guard marker of a user prompt.
func nonceIn(t *testing.T, user string) string {
	t.Helper()
	m := markerNonce.FindStringSubmatch(user)
	if m == nil {
		t.Fatalf("no marker in %q", user)
	}
	return m[1]
}

var markerNonce = regexp.MustCompile(`id=([0-9a-f]{16})`)

// TestSynthesizeCitationsFollowTheSentRendering: the citation ordinals of the
// result are those of the rendering the answering row was sent. At a window
// where the variant's longer system prompt leaves room for one source fewer
// than the body's, a variant answer cites from one source fewer than a body
// answer.
func TestSynthesizeCitationsFollowTheSentRendering(t *testing.T) {
	settings := SynthesisSettings{ScoreThreshold: 0.001, ConfidentThreshold: 0.008, PromptVersion: PromptVersionV52}
	text := strings.Repeat("word ", 300)
	sources := []Source{
		{ID: "00000000-0000-0000-0000-000000000001", Title: "a", Category: "c", Content: text, Score: 0.9, AgeDays: 1},
		{ID: "00000000-0000-0000-0000-000000000002", Title: "b", Category: "c", Content: text, Score: 0.8, AgeDays: 1},
		{ID: "00000000-0000-0000-0000-000000000003", Title: "c", Category: "c", Content: text, Score: 0.7, AgeDays: 1},
	}
	e := newVariantEngine(t, http.StatusOK)
	cited := func(numCtx int, picks map[string]string) int {
		t.Helper()
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{synthRow("r", e.srv.URL, numCtx, picks)})
		res, err := Synthesize(context.Background(), nil, bpool, nil, settings, backends.SensInternal, "q", sources, nil, "", "", testAdmission(t, dispatch.ClassInteractive))
		if err != nil {
			return -1
		}
		n := 0
		for _, s := range res.Sources {
			if s.CitationIndex != nil {
				n++
			}
		}
		return n
	}
	pick := map[string]string{promptSynthesisV52.ID: "plain-text"}
	for window := 900; window <= 3000; window += 2 {
		body, variant := cited(window, nil), cited(window, pick)
		if variant >= 0 && body == variant+1 {
			return // the variant's pass dropped a source the body's kept, and its answer cites one fewer
		}
	}
	t.Fatal("no window where the variant's pass keeps one source fewer than the body's and its answer cites one fewer — the citations are not read from the sent rendering, or the fixture measures nothing")
}

// TestSynthesizeHoldsEachAutoMemberToItsOwnPrompt: the provider constraint of
// an AUTO member is taken on the prompt THAT member is sent. A provider whose
// window holds the body's prompt plus the answer, and not the longer
// variant's, stays in provider.only for a row sent the body and drops out for
// a row picking the variant — one size for all would route the variant to a
// provider that cannot hold it.
func TestSynthesizeHoldsEachAutoMemberToItsOwnPrompt(t *testing.T) {
	pick := map[string]string{promptSynthesisV52.ID: "plain-text"}
	withPicks := func(b backends.Backend, picks map[string]string) backends.Backend {
		spec := b.ModelMap["default"]
		spec.Prompts = picks
		b.ModelMap = map[string]backends.ModelSpec{"default": spec}
		return b
	}
	sent := func(stub *autoStub) (int, []string) {
		t.Helper()
		body, calls := stub.chat()
		if calls != 1 {
			t.Fatalf("chat calls = %d, want 1", calls)
		}
		msgs, _ := body["messages"].([]any)
		n := 0
		for _, m := range msgs {
			c, _ := m.(map[string]any)["content"].(string)
			n += len([]rune(c))
		}
		return n, onlyList(t, providerOf(t, body))
	}
	big := backends.ProviderEndpoint{ProviderName: "Big", ContextLength: 262144, MaxCompletionTokens: 81920}
	// Calibration: the size of the body's prompt where nothing constrains it.
	cb := newAutoStub(t, endpointsJSON(big))
	if _, err := runAutoSynthesize(t, []backends.Backend{autoBackend("cal", cb.srv.URL, nil)}, autoSettings(0)); err != nil {
		t.Fatal(err)
	}
	bodyRunes, _ := sent(cb)
	// Small holds the body's prompt and the 500-token answer, not one token more.
	small := backends.ProviderEndpoint{ProviderName: "Small", ContextLength: promptguard.TokenEstimate(bodyRunes) + 500, MaxCompletionTokens: 8192}

	b := newAutoStub(t, endpointsJSON(small, big))
	if _, err := runAutoSynthesize(t, []backends.Backend{autoBackend("body", b.srv.URL, nil)}, autoSettings(0)); err != nil {
		t.Fatal(err)
	}
	if n, only := sent(b); n != bodyRunes || len(only) != 2 {
		t.Fatalf("the row sent the body: %d runes (calibrated %d), provider.only %v — want both providers", n, bodyRunes, only)
	}
	v := newAutoStub(t, endpointsJSON(small, big))
	if _, err := runAutoSynthesize(t, []backends.Backend{withPicks(autoBackend("variant", v.srv.URL, nil), pick)}, autoSettings(0)); err != nil {
		t.Fatal(err)
	}
	n, only := sent(v)
	if promptguard.TokenEstimate(n) <= promptguard.TokenEstimate(bodyRunes) {
		t.Fatal("the variant's prompt is not longer — the fixture measures nothing")
	}
	if len(only) != 1 || only[0] != "Big" {
		t.Errorf("the row picking the variant was routed to %v — Small cannot hold its prompt", only)
	}
}

// TestWireBlockIDs: the synthesis row names every source a rendering that
// reached a row carried — after a fallback from a rendering with more sources
// to one with fewer, the union, the answering rendering first; a walk with
// one rendering gets exactly its ids.
func TestWireBlockIDs(t *testing.T) {
	src := func(ids ...string) []Source {
		out := make([]Source, 0, len(ids))
		for _, id := range ids {
			out = append(out, Source{ID: id})
		}
		return out
	}
	builds := map[string]synthesisBuild{"": {sources: src("a", "b", "c")}, "plain-text": {sources: src("a", "b")}}
	for name, tc := range map[string]struct {
		attempts []ChainAttempt
		want     string
	}{
		"body fails, variant answers": {[]ChainAttempt{{Class: "gateway"}, {Class: "ok", PromptVariant: "plain-text"}}, "a,b,c"},
		"variant fails, body answers": {[]ChainAttempt{{Class: "gateway", PromptVariant: "plain-text"}, {Class: "ok"}}, "a,b,c"},
		"variant alone":               {[]ChainAttempt{{Class: "ok", PromptVariant: "plain-text"}}, "a,b"},
		"body alone":                  {[]ChainAttempt{{Class: "ok"}}, "a,b,c"},
		"no_model reached no row":     {[]ChainAttempt{{Class: "no_model"}, {Class: "ok", PromptVariant: "plain-text"}}, "a,b"},
	} {
		if got := strings.Join(wireBlockIDs(builds, tc.attempts), ","); got != tc.want {
			t.Errorf("%s: block ids %s, want %s", name, got, tc.want)
		}
	}
	order := map[string]synthesisBuild{"": {sources: src("c", "a")}, "plain-text": {sources: src("a")}}
	if got := strings.Join(wireBlockIDs(order, []ChainAttempt{{Class: "gateway"}, {Class: "ok", PromptVariant: "plain-text"}}), ","); got != "a,c" {
		t.Errorf("the answering rendering's ids do not come first: %s", got)
	}
}

// TestSynthesisRenderingsRefusesAVariantWithoutSources: a variant whose own
// budget pass keeps no source where the body keeps one is not offered — its
// rows get the body, which still answers the task.
func TestSynthesisRenderingsRefusesAVariantWithoutSources(t *testing.T) {
	chain := []backends.Backend{synthRow("r", "http://r", 8192, map[string]string{promptSynthesisV52.ID: "plain-text"})}
	def := synthesisBuild{system: "body", user: "u", sources: []Source{{ID: "a"}}}
	fit := func(v synthesisVariant) (synthesisBuild, error) {
		return synthesisBuild{system: "variant", user: "u2"}, nil // no source survived
	}
	builds, variants := synthesisRenderings(chain, promptSynthesisV52.ID, def, fit)
	if variants != nil || len(builds) != 1 {
		t.Fatalf("a sourceless variant was offered: %+v / %d renderings", variants, len(builds))
	}
	withSource := func(v synthesisVariant) (synthesisBuild, error) {
		return synthesisBuild{system: "variant", user: "u2", sources: []Source{{ID: "a"}}}, nil
	}
	if _, variants := synthesisRenderings(chain, promptSynthesisV52.ID, def, withSource); variants == nil || variants.Systems["plain-text"] != "variant" || variants.Users["plain-text"] != "u2" {
		t.Fatalf("a fitting variant was not offered: %+v", variants)
	}
}

// TestWalkBlockIDs: where a variant carries ids of its own, the row names the
// renderings the walk sent — the row-defining one first, then what only
// another attempt that reached a row carried; without such a variant the row
// gets the call's ids, the same slice.
func TestWalkBlockIDs(t *testing.T) {
	body := []string{"a", "b", "c"}
	v := &PromptVariants{ID: "x", BlockIDs: map[string][]string{"short": {"a", "b"}}}
	for name, tc := range map[string]struct {
		attempts []ChainAttempt
		want     string
	}{
		"variant alone":               {[]ChainAttempt{{Class: "ok", PromptVariant: "short"}}, "a,b"},
		"body alone":                  {[]ChainAttempt{{Class: "ok"}}, "a,b,c"},
		"variant fails, body answers": {[]ChainAttempt{{Class: "gateway", PromptVariant: "short"}, {Class: "ok"}}, "a,b,c"},
		"body fails, variant answers": {[]ChainAttempt{{Class: "gateway"}, {Class: "ok", PromptVariant: "short"}}, "a,b,c"},
		"no_model reached no row":     {[]ChainAttempt{{Class: "no_model"}, {Class: "ok", PromptVariant: "short"}}, "a,b"},
		"another variant, no own ids": {[]ChainAttempt{{Class: "ok", PromptVariant: "other"}}, "a,b,c"},
		"no attempts":                 {nil, "a,b,c"},
	} {
		if got := strings.Join(walkBlockIDs(body, v, tc.attempts), ","); got != tc.want {
			t.Errorf("%s: block ids %s, want %s", name, got, tc.want)
		}
	}
	order := &PromptVariants{ID: "x", BlockIDs: map[string][]string{"short": {"c"}}}
	if got := strings.Join(walkBlockIDs([]string{"a", "c"}, order, []ChainAttempt{{Class: "gateway"}, {Class: "ok", PromptVariant: "short"}}), ","); got != "c,a" {
		t.Errorf("the answering rendering's ids do not come first: %s", got)
	}
	sent := []ChainAttempt{{Class: "ok", PromptVariant: "short"}}
	for name, set := range map[string]*PromptVariants{"nil set": nil, "no own ids": {ID: "x", Systems: map[string]string{"short": "s"}}} {
		if got := walkBlockIDs(body, set, sent); &got[0] != &body[0] || len(got) != len(body) {
			t.Errorf("%s: got %v, want the call's ids themselves", name, got)
		}
	}
}
