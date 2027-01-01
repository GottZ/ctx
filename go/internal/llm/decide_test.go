package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

func lp(p float64) float64 { return math.Log(p) }

func TestDecideChoice_Distribution(t *testing.T) {
	top := []TokenLogprob{
		{Token: "D", Logprob: lp(0.60)},
		{Token: " D", Logprob: lp(0.10)}, // tokenizer spelling variant, same label
		{Token: "E", Logprob: lp(0.20)},
		{Token: "C", Logprob: lp(0.05)},
		{Token: "<think>", Logprob: lp(0.04)}, // not a label: excluded from mass
	}
	d, err := DecideChoice(top, []string{"A", "B", "C", "D", "E"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Best != "D" {
		t.Fatalf("Best = %q, want D", d.Best)
	}
	if got := d.Mass; math.Abs(got-0.95) > 1e-9 {
		t.Fatalf("Mass = %v, want 0.95", got)
	}
	// renormalised over labels: D 0.70/0.95, E 0.20/0.95, C 0.05/0.95, A/B 0
	if got := d.Probs["D"]; math.Abs(got-0.70/0.95) > 1e-9 {
		t.Fatalf("P(D) = %v", got)
	}
	if got := d.Probs["A"]; got != 0 {
		t.Fatalf("P(A) = %v, want 0", got)
	}
	var sum float64
	for _, p := range d.Probs {
		sum += p
	}
	if math.Abs(sum-1) > 1e-9 {
		t.Fatalf("probs sum = %v, want 1", sum)
	}
	// confidence (n·peak−1)/(n−1) with n=5, peak≈0.7368 → ≈0.671
	peak := 0.70 / 0.95
	if want := (5*peak - 1) / 4; math.Abs(d.Confidence-want) > 1e-9 {
		t.Fatalf("Confidence = %v, want %v", d.Confidence, want)
	}
}

func TestDecideChoice_ConfidenceEdges(t *testing.T) {
	one, _ := DecideChoice([]TokenLogprob{{Token: "Yes", Logprob: lp(0.9)}}, []string{"Yes", "No"})
	if one.Confidence != 1 || one.Best != "Yes" || one.Probs["Yes"] != 1 {
		t.Fatalf("all mass on one label: %+v", one)
	}
	uni, _ := DecideChoice([]TokenLogprob{
		{Token: "A", Logprob: lp(0.3)}, {Token: "B", Logprob: lp(0.3)}, {Token: "C", Logprob: lp(0.3)},
	}, []string{"A", "B", "C"})
	if math.Abs(uni.Confidence) > 1e-9 {
		t.Fatalf("uniform confidence = %v, want 0", uni.Confidence)
	}
	if uni.Best != "A" {
		t.Fatalf("tie must resolve to first label, got %q", uni.Best)
	}
	single, _ := DecideChoice([]TokenLogprob{{Token: "Yes", Logprob: lp(0.6)}}, []string{"Yes"})
	if single.Confidence != 1 {
		t.Fatalf("n=1 confidence is the renormalised peak (1), got %v", single.Confidence)
	}
}

func TestDecideChoice_Errors(t *testing.T) {
	if _, err := DecideChoice(nil, []string{"A"}); !errors.Is(err, ErrNoLogprobs) {
		t.Fatalf("nil top: %v", err)
	}
	if _, err := DecideChoice([]TokenLogprob{{Token: "<think>", Logprob: lp(0.99)}}, []string{"A", "B"}); !errors.Is(err, ErrNoLabelMass) {
		t.Fatalf("no label mass: %v", err)
	}
	// A sliver of label mass under prose is not a decision either.
	if _, err := DecideChoice([]TokenLogprob{{Token: "The", Logprob: lp(0.90)}, {Token: "D", Logprob: lp(0.09)}, {Token: "E", Logprob: lp(0.01)}}, []string{"D", "E"}); !errors.Is(err, ErrNoLabelMass) {
		t.Fatalf("mass 0.10 must be a fallback, got %v", err)
	}
	if d, err := DecideChoice([]TokenLogprob{{Token: "D", Logprob: lp(0.45)}, {Token: "E", Logprob: lp(0.06)}, {Token: "x", Logprob: lp(0.49)}}, []string{"D", "E"}); err != nil || d.Best != "D" {
		t.Fatalf("mass 0.51 is above the floor: %+v %v", d, err)
	}
	if _, err := DecideChoice([]TokenLogprob{{Token: "A", Logprob: 0}}, nil); err == nil {
		t.Fatal("no labels must error")
	}
	if _, err := DecideChoice([]TokenLogprob{{Token: "A", Logprob: 0}}, []string{"A", "A"}); err == nil {
		t.Fatal("duplicate labels must error")
	}
	if _, err := DecideChoice([]TokenLogprob{{Token: "A", Logprob: 0}}, []string{"A", ""}); err == nil {
		t.Fatal("empty label must error")
	}
	if !IsDecideFallback(ErrNoLogprobs) || !IsDecideFallback(ErrNoLabelMass) || IsDecideFallback(errors.New("wire")) {
		t.Fatal("IsDecideFallback classification wrong")
	}
	if _, err := Decide(nil, []string{"A"}); !errors.Is(err, ErrNoLogprobs) {
		t.Fatalf("nil response: %v", err)
	}
}

// TestChatOpenAI_TopLogprobsWire proves the request carries logprobs/
// top_logprobs exactly when asked, and that the decode reads content[0]'s
// alternatives (plus the sampled token when the server lists it only there).
func TestChatOpenAI_TopLogprobsWire(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"D"},
			"finish_reason":"length",
			"logprobs":{"content":[{"token":"D","logprob":-0.1,
				"top_logprobs":[{"token":"E","logprob":-2.5},{"token":"C","logprob":-4.0}]}]}}],
			"usage":{"completion_tokens":1,"prompt_tokens":420}}`))
	}))
	t.Cleanup(srv.Close)
	b := backends.Backend{Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m", Trust: backends.TrustFull}

	opts := DecideOptions()
	resp, err := Chat(context.Background(), b, "sys", "usr", opts, 5*time.Second)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if gotBody["logprobs"] != true || gotBody["top_logprobs"] != float64(20) || gotBody["max_tokens"] != float64(1) {
		t.Fatalf("wire body missing decide fields: %v", gotBody)
	}
	if len(resp.TopLogprobs) != 3 {
		t.Fatalf("TopLogprobs = %+v, want 3 entries (2 alternatives + sampled token)", resp.TopLogprobs)
	}
	d, err := Decide(resp, []string{"A", "B", "C", "D", "E"})
	if err != nil || d.Best != "D" {
		t.Fatalf("decide: %+v %v", d, err)
	}

	// Ordinary chat: the pair must be absent from the wire, and the decode
	// must not fabricate logprobs.
	gotBody = nil
	plain, err := Chat(context.Background(), b, "sys", "usr", SynthesisOptions(0), 5*time.Second)
	if err != nil {
		t.Fatalf("plain chat: %v", err)
	}
	if _, has := gotBody["logprobs"]; has {
		t.Fatalf("plain chat must not send logprobs: %v", gotBody)
	}
	if _, has := gotBody["top_logprobs"]; has {
		t.Fatalf("plain chat must not send top_logprobs: %v", gotBody)
	}
	// the mock always answers with logprobs; decode is allowed to keep them
	_ = plain
}

// TestChatOpenAI_NoLogprobsInResponse: a server that ignores the request
// yields nil TopLogprobs and Decide reports ErrNoLogprobs — the fallback
// signal, not a fabricated distribution.
func TestChatOpenAI_NoLogprobsInResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"D"}}],
			"usage":{"completion_tokens":1,"prompt_tokens":420}}`))
	}))
	t.Cleanup(srv.Close)
	b := backends.Backend{Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m", Trust: backends.TrustFull}
	resp, err := Chat(context.Background(), b, "sys", "usr", DecideOptions(), 5*time.Second)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if resp.TopLogprobs != nil {
		t.Fatalf("TopLogprobs = %+v, want nil", resp.TopLogprobs)
	}
	if _, err := Decide(resp, []string{"A", "B"}); !errors.Is(err, ErrNoLogprobs) {
		t.Fatalf("want ErrNoLogprobs, got %v", err)
	}
}

// TestOllamaOptions_TopLogprobsNotOnWire pins the json:"-" tag: the Ollama
// options block must never carry the ctx-internal field.
func TestOllamaOptions_TopLogprobsNotOnWire(t *testing.T) {
	raw, _ := json.Marshal(DecideOptions())
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	for _, k := range []string{"top_logprobs", "logprobs", "TopLogprobs"} {
		if _, has := m[k]; has {
			t.Fatalf("Options marshal leaks %q: %s", k, raw)
		}
	}
}

func TestFirstTokenLogprobs_DropsNullAndPositive(t *testing.T) {
	neg := -0.2
	pos := 0.3
	got := FirstTokenLogprobs("B", nil, []TokenLogprob{{Token: "A", Logprob: -1.0}, {Token: "C", Logprob: pos}})
	if len(got) != 1 || got[0].Token != "A" {
		t.Fatalf("null sampled + positive alt must be dropped: %+v", got)
	}
	got = FirstTokenLogprobs("B", &neg, []TokenLogprob{{Token: "A", Logprob: -1.0}})
	if len(got) != 2 || got[1].Token != "B" || got[1].Logprob != neg {
		t.Fatalf("sampled token appended once: %+v", got)
	}
	got = FirstTokenLogprobs("A", &neg, []TokenLogprob{{Token: "A", Logprob: -1.0}})
	if len(got) != 1 {
		t.Fatalf("sampled token already listed must not duplicate: %+v", got)
	}
}

// TestChatOpenAI_NullLogprobIsNotProbabilityOne pins the llama.cpp shape: a
// masked token arrives as logprob null and must vanish, not swamp the
// distribution as exp(0) = 1.
func TestChatOpenAI_NullLogprobIsNotProbabilityOne(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"D"},
			"logprobs":{"content":[{"token":"D","logprob":-0.1,
				"top_logprobs":[{"token":"D","logprob":-0.1},{"token":"B","logprob":null},{"token":"E","logprob":-2.5}]}]}}],
			"usage":{"completion_tokens":1,"prompt_tokens":10}}`))
	}))
	t.Cleanup(srv.Close)
	b := backends.Backend{Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m", Trust: backends.TrustFull}
	resp, err := Chat(context.Background(), b, "sys", "usr", DecideOptions(), 5*time.Second)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if len(resp.TopLogprobs) != 2 {
		t.Fatalf("null entry must be dropped: %+v", resp.TopLogprobs)
	}
	d, err := Decide(resp, []string{"A", "B", "C", "D", "E"})
	if err != nil || d.Best != "D" || d.Probs["B"] != 0 {
		t.Fatalf("decide: %+v %v", d, err)
	}
}

// TestChatOpenAI_DecideAfterThinkingReadsTheAnswerToken: a thinking answer
// lists its reasoning tokens before the answer (SGLang with a reasoning
// parser). The read-out sits on the first non-blank token after the last
// "</think>", the response reports that it thought, and a list without the
// close token is read from its first non-blank token, as DecideOptions reads
// it.
func TestChatOpenAI_DecideAfterThinkingReadsTheAnswerToken(t *testing.T) {
	answer := `{"choices":[{"message":{"role":"assistant","content":"B"},"finish_reason":"stop",
		"logprobs":{"content":[
			{"token":"N","logprob":-0.01,"top_logprobs":[{"token":"N","logprob":-0.01},{"token":"A","logprob":-5}]},
			{"token":" fehlt","logprob":-0.2,"top_logprobs":[]},
			{"token":"</think>","logprob":0,"top_logprobs":[]},
			{"token":"\n\n","logprob":-0.01,"top_logprobs":[]},
			{"token":"B","logprob":-0.05,"top_logprobs":[{"token":"B","logprob":-0.05},{"token":"F","logprob":-3.0}]}]}}],
		"usage":{"completion_tokens":5,"prompt_tokens":420}}`
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	b := backends.Backend{Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m", Trust: backends.TrustFull}
	labels := []string{"A", "B", "C", "D", "E", "F"}

	resp, err := Chat(context.Background(), b, "sys", "usr", DecideThinkingOptions(4096), 5*time.Second)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if gotBody["max_tokens"] != float64(4096) || gotBody["logprobs"] != true {
		t.Fatalf("wire body: %v", gotBody)
	}
	if !resp.Thought {
		t.Fatal("Thought = false for an answer after </think>")
	}
	d, err := Decide(resp, labels)
	if err != nil || d.Best != "B" || d.Probs["B"] < 0.9 {
		t.Fatalf("decide after thinking: %+v %v (want B, read at the answer token)", d, err)
	}

	// The same list read the DecideOptions way sits on the first reasoning
	// token: the reason the option exists.
	first, err := Chat(context.Background(), b, "sys", "usr", DecideOptions(), 5*time.Second)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if d, err := Decide(first, labels); err == nil && d.Best == "B" {
		t.Fatalf("DecideOptions read the answer token: %+v", d)
	}

	for _, tc := range []struct {
		tokens  []string
		at      int
		thought bool
	}{
		{[]string{"A"}, 0, false},
		{[]string{" ", "A"}, 1, false},
		{[]string{"x", "</think>", "x", "</think>", "\n", "C"}, 5, true},
		{[]string{"x", "</think>", " "}, -1, true},
		{nil, -1, false},
	} {
		at, thought := answerTokenIndex(tc.tokens)
		if at != tc.at || thought != tc.thought {
			t.Errorf("answerTokenIndex(%q) = %d, %v; want %d, %v", tc.tokens, at, thought, tc.at, tc.thought)
		}
	}
}

// TestChatOpenAI_ReasoningContentIsAThought: SGLang and vLLM name the trace
// reasoning_content; an answer that carries one thought, even when the token
// list has no "</think>" (review M4).
func TestChatOpenAI_ReasoningContentIsAThought(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"F","reasoning_content":"N fehlt C nichts"},"finish_reason":"stop",
			"logprobs":{"content":[{"token":"F","logprob":-0.01,"top_logprobs":[{"token":"F","logprob":-0.01}]}]}}],
			"usage":{"completion_tokens":5,"prompt_tokens":420}}`))
	}))
	t.Cleanup(srv.Close)
	b := backends.Backend{Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m", Trust: backends.TrustFull}
	resp, err := Chat(context.Background(), b, "sys", "usr", DecideThinkingOptions(64), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Thought {
		t.Fatal("Thought = false for an answer with reasoning_content")
	}
}

// TestDecideBehindMarkup: the letter of an answer that starts with markup is
// read at the token behind it, weighed with what the model would have answered
// at once; markup with no letter behind it is no decision, and neither is
// anything that holds a letter or a digit but is no label.
func TestDecideBehindMarkup(t *testing.T) {
	type tok = openAILogprobToken
	at := func(sampled string, probs map[string]float64) tok {
		var out tok
		raw := []map[string]any{}
		for token, p := range probs {
			raw = append(raw, map[string]any{"token": token, "logprob": lp(p)})
		}
		b, _ := json.Marshal(map[string]any{"token": sampled, "logprob": lp(probs[sampled]), "top_logprobs": raw})
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// The first token as it was measured: markup ahead, the letters behind it.
	bold := at("**", map[string]float64{"**": 0.7, "A": 0.15, "B": 0.1, "C": 0.05})
	unknown := at("**", map[string]float64{"**": 0.7, "A": 0.3})
	unknown.Logprob = nil
	for name, c := range map[string]struct {
		content []tok
		best    string // "" for no decision
		a, mass float64
	}{
		"a letter at once":        {[]tok{at("A", map[string]float64{"A": 0.9, "B": 0.1}), at("<end>", map[string]float64{"<end>": 1})}, "A", 0.9, 1},
		"in bold":                 {[]tok{bold, at("A", map[string]float64{"A": 0.8, "B": 0.2}), at("**", map[string]float64{"**": 1})}, "A", 0.15 + 0.7*0.8, 1},
		"in bold, the other one":  {[]tok{bold, at("B", map[string]float64{"A": 0.1, "B": 0.9})}, "B", 0.15 + 0.7*0.1, 1},
		"two tokens of markup":    {[]tok{at("\n", map[string]float64{"\n": 0.9, "A": 0.1}), bold, at("C", map[string]float64{"C": 1})}, "C", 0.1 + 0.9*0.15, 1},
		"markup and no more":      {[]tok{bold}, "", 0, 0},
		"nothing but markup":      {[]tok{at("**", map[string]float64{"**": 1})}, "", 0, 0},
		"markup and its end":      {[]tok{bold, at("", map[string]float64{"": 1})}, "", 0, 0},
		"prose behind it":         {[]tok{bold, at("Answer", map[string]float64{"Answer": 0.9, "A": 0.1}), at("A", map[string]float64{"A": 1})}, "", 0, 0},
		"a letter behind prose":   {[]tok{at("The", map[string]float64{"The": 1}), at("A", map[string]float64{"A": 1})}, "", 0, 0},
		"a number before it":      {[]tok{at("1", map[string]float64{"1": 1}), at("A", map[string]float64{"A": 1})}, "", 0, 0},
		"a thinking tag":          {[]tok{at("<think>", map[string]float64{"<think>": 1}), at("A", map[string]float64{"A": 1})}, "", 0, 0},
		"a part of a character":   {[]tok{at("\ufffd", map[string]float64{"\ufffd": 1}), at("A", map[string]float64{"A": 1})}, "", 0, 0},
		"a way without its value": {[]tok{unknown, at("A", map[string]float64{"A": 1})}, "", 0, 0},
		"no tokens":               {nil, "", 0, 0},
	} {
		d, err := DecideChoice(behindMarkup(c.content), []string{"A", "B", "C"})
		// A backend that listed tokens can decide, it only said something else.
		want := ErrNoLabelMass
		if c.content == nil {
			want = ErrNoLogprobs
		}
		if (err == nil) != (c.best != "") || d.Best != c.best || err != nil && !errors.Is(err, want) {
			t.Errorf("%s: %+v, %v; want %q", name, d, err, c.best)
			continue
		}
		if err == nil && (math.Abs(d.Probs["A"]-c.a) > 1e-9 || math.Abs(d.Mass-c.mass) > 1e-9) {
			t.Errorf("%s: P(A) %v of %v, want %v of %v", name, d.Probs["A"], d.Mass, c.a, c.mass)
		}
		sum := 0.0
		for _, a := range behindMarkup(c.content) {
			sum += math.Exp(a.Logprob)
		}
		if sum > 1+1e-9 {
			t.Errorf("%s: the list holds a probability of %v", name, sum)
		}
	}
}

// TestDecideBehindMarkupIsAnOption: only a call that asks for it is read behind
// markup, and one that thinks is read at its answer token.
func TestDecideBehindMarkupIsAnOption(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, boldAnswer(map[string]float64{"A": lp(1)}))
	}))
	t.Cleanup(srv.Close)
	b := backends.Backend{Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m", Trust: backends.TrustFull}
	thinks := DecideThinkingOptions(3)
	thinks.DecideBehindMarkup = true
	for name, c := range map[string]struct {
		opts Options
		read bool
	}{"asked for": {DecideBehindMarkupOptions(), true}, "not asked for": {DecideOptions(), false}, "after thinking": {thinks, false}} {
		resp, err := Chat(t.Context(), b, "sys", "usr", c.opts, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if d, err := Decide(resp, []string{"A", "B"}); (err == nil) != c.read || c.read && d.Best != "A" {
			t.Errorf("%s: %+v, %v; want it read: %v", name, d, err, c.read)
		}
		if got := c.opts.archiveDecode("")["decide_behind_markup"]; got != c.opts.DecideBehindMarkup {
			t.Errorf("%s: the call archive says %v", name, got)
		}
	}
}
