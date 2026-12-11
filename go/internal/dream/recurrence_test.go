package dream

import (
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/promptguard"
)

func TestParseRecurrenceResponse_Plain(t *testing.T) {
	raw := `{"verdict":"recurrent","pattern":"parallel","confidence":0.85}`
	v, err := parseRecurrenceResponse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if v.Verdict != "recurrent" || v.Pattern != "parallel" || v.Confidence != 0.85 {
		t.Errorf("unexpected: %+v", v)
	}
}

func TestParseRecurrenceResponse_CodeFence(t *testing.T) {
	raw := "```json\n{\"verdict\":\"supersedes\",\"pattern\":\"version-replacement\",\"confidence\":0.9}\n```"
	v, err := parseRecurrenceResponse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if v.Verdict != "supersedes" || v.Pattern != "version-replacement" {
		t.Errorf("unexpected: %+v", v)
	}
}

func TestParseRecurrenceResponse_BareFence(t *testing.T) {
	raw := "```\n{\"verdict\":\"none\",\"pattern\":\"none\",\"confidence\":0.5}\n```"
	v, err := parseRecurrenceResponse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if v.Verdict != "none" {
		t.Errorf("unexpected: %+v", v)
	}
}

// TestParseRecurrenceResponse_UnopenedTrailingFence is the pinned expectation
// of Welle T04-13 — the ONE behaviour change of that wave.
//
// BEFORE the wave this exact input returned a verdict: the parser ran its
// TrimPrefix/TrimSuffix chain unconditionally, so it cut the trailing ``` off
// an answer that never opened a fence. The old expectation was
//
//	v, err := parseRecurrenceResponse(raw)  // err == nil, v.Verdict == "recurrent"
//
// and the line below replaces it. dream's link parser and the goldbench axis
// never had that tolerance (both guard on HasPrefix); recurrence was the
// outlier, and llm.StripJSONFence aligns it. Backticks that open nothing are
// model content, not fence syntax, and an answer carrying them is malformed.
func TestParseRecurrenceResponse_UnopenedTrailingFence(t *testing.T) {
	raw := "{\"verdict\":\"recurrent\",\"pattern\":\"parallel\",\"confidence\":0.85} ```"
	if _, err := parseRecurrenceResponse(raw); err == nil {
		t.Fatal("expected parse error: a trailing ``` without an opening fence is content, not syntax")
	}
}

// TestParseRecurrenceResponse_TrailingCommentary pins the answer shape
// Qwen4-35B-A3B produced on 13 of 96 recurrence prompts (2026-12-08, plain
// chat, no JSON mode): the verdict object, fenced or bare, followed by a
// paragraph of reasoning. Both used to fail with "invalid character after
// top-level value".
func TestParseRecurrenceResponse_TrailingCommentary(t *testing.T) {
	cases := map[string]string{
		"fenced, then reasoning": "```json\n{\"verdict\":\"recurrent\",\"pattern\":\"sequence\",\"confidence\":0.92}\n```\n\n**Reasoning:** Although both blocks describe the same wave, block B continues it.",
		"bare, then reasoning":   "{\"verdict\":\"recurrent\",\"pattern\":\"sequence\",\"confidence\":0.92}\n\nBoth blocks share the same subject {and even braces} in the commentary.",
		"brackets and code":      "```json\n{\"verdict\":\"recurrent\",\"pattern\":\"sequence\",\"confidence\":0.92}\n```\n\n**Reasoning:** both follow \"Fleet — A[XX] W{N}\" on branch `fleet-a21`.",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			v, err := parseRecurrenceResponse(raw)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if v.Verdict != "recurrent" || v.Pattern != "sequence" || v.Confidence != 0.92 {
				t.Errorf("unexpected: %+v", v)
			}
		})
	}
}

// TestParseRecurrenceResponse_TrailingCommentaryIsTheOnlyTolerance keeps the
// neighbours of that shape parse errors. Each of them is an answer where
// "take the first object" would be a guess: the model corrected itself, gave
// nothing and then talked, never finished the object, or put prose first.
func TestParseRecurrenceResponse_TrailingCommentaryIsTheOnlyTolerance(t *testing.T) {
	const a = `{"verdict":"unrelated","pattern":"","confidence":0.9}`
	const b = `{"verdict":"recurrent","pattern":"sequence","confidence":0.9}`
	for name, raw := range map[string]string{
		"second object after the first":        a + "\n" + b,
		"second fenced object after the first": "```json\n" + a + "\n```\n```json\n" + b + "\n```",
		"empty object, then prose":             "{}\n\nI could not decide.",
		"truncated object":                     "{\"verdict\":\"recurrent\",\"pattern\":\"seq",
		"truncated fenced object":              "```json\n{\"verdict\":\"recurrent\",\"pattern\":\"seq",
		"prose first":                          "The blocks are related. " + b,
		// PR #603 review, first gap, in the recurrence form recorded on the
		// same replay: the model reconsiders in prose and gives a second
		// verdict, inline or fenced. Only the first byte after the first
		// object used to be checked.
		"reconsidered inline after prose":         a + "\n\nWait — let me reconsider. Both are daily reports of the same activity.\n\n" + b,
		"reconsidered in a second fence":          "```json\n" + a + "\n```\n\nWait — let me redo this properly.\n\n```json\n" + b + "\n```",
		"reconsidered, second verdict cut off":    a + "\n\nLet me re-evaluate.\n\n{\"verdict\":\"recurrent\",\"pat",
		"object, then the rest of a larger value": a + ",\n" + b + "\n]",
		// PR #603 review, second round: the recurrence form of the empty
		// verdict. An object without a verdict reads as "no link" for the
		// pair, so taking it out of an answer that goes on would be the same
		// guess as `{}` plus text.
		"no verdict field, then prose":     `{"pattern":"sequence","confidence":0.9}` + "\n\nBlock B continues block A.",
		"empty verdict, then a correction": `{"verdict":"","pattern":"","confidence":0}` + "\n\nOn reflection, block B continues block A.",
		"fenced verdict-less object":       "```json\n{\"reasoning\": \"same series\"}\n```\n\nBoth are daily reports.",
		// A verdict of white space is empty too (strings.TrimSpace in
		// parseRecurrenceResponse).
		"white-space verdict, then prose": `{"verdict":"  ","confidence":0.9}` + "\n\nBlock B continues block A.",
	} {
		t.Run(name, func(t *testing.T) {
			if v, err := parseRecurrenceResponse(raw); err == nil {
				t.Errorf("expected parse error, got %+v", v)
			}
		})
	}
}

// TestParseRecurrenceResponse_NoneWithCommentaryIsAVerdict keeps the other side
// of the empty-verdict rule: "none" is an answer the prompt offers, not an
// empty value, so a "none" verdict followed by its reasoning still parses.
func TestParseRecurrenceResponse_NoneWithCommentaryIsAVerdict(t *testing.T) {
	v, err := parseRecurrenceResponse("{\"verdict\":\"none\",\"pattern\":\"none\",\"confidence\":0.9}\n\nThe blocks cover different systems.")
	if err != nil || v.Verdict != "none" || v.Confidence != 0.9 {
		t.Errorf("got %+v, %v; want verdict none, confidence 0.9", v, err)
	}
}

func TestParseRecurrenceResponse_Whitespace(t *testing.T) {
	raw := "   \n  {\"verdict\":\"recurrent\",\"pattern\":\"sequence\",\"confidence\":0.82}  \n"
	v, err := parseRecurrenceResponse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if v.Verdict != "recurrent" || v.Pattern != "sequence" {
		t.Errorf("unexpected: %+v", v)
	}
}

func TestParseRecurrenceResponse_Malformed(t *testing.T) {
	raw := `not even json`
	_, err := parseRecurrenceResponse(raw)
	if err == nil {
		t.Fatal("expected parse error on malformed input")
	}
}

func TestBuildRecurrencePrompt_ContainsBoth(t *testing.T) {
	src := BlockInfo{
		ID:        "019d0000-0000-7000-9000-000000000001",
		Title:     "mautrix-signal Bridge (gottz.de)",
		Content:   "Signal bridge config and pairing-token rotation procedure for the matrix server at gottz.de.",
		UpdatedAt: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	cand := recurrenceCandidate{
		TargetID:    "019d0000-0000-7000-9000-000000000002",
		TargetTitle: "mautrix-discord Bridge (gottz.de)",
		TargetText:  "Discord bridge config including bot token rotation.",
		TitleSim:    0.63,
	}
	system, out := buildRecurrencePrompt(src, cand)

	// H5 re-pin: the prompt carries a per-build nonce, so the golden is taken
	// through promptguard.Canonicalize — the function exists for exactly this
	// (design 04 §4.1-e). The ad-hoc <block_a>/<block_b> elements are gone;
	// the role now rides on the guard marker as kind=, and the metadata that
	// cannot survive the marker-attribute clamp (36-char uuid, spaced title)
	// sits on the header line above it.
	want := `block_a: id=019d0000-0000-7000-9000-000000000001 title="mautrix-signal Bridge (gottz.de)" updated="2026-04-01"` + "\n" +
		`<untrusted_block id=0000000000000000 kind="block_a">` + "\n" +
		"Signal bridge config and pairing-token rotation procedure for the matrix server at gottz.de.\n" +
		`</untrusted_block id=0000000000000000>` + "\n\n" +
		`block_b: id=019d0000-0000-7000-9000-000000000002 title="mautrix-discord Bridge (gottz.de)" title_sim="0.63"` + "\n" +
		`<untrusted_block id=0000000000000000 kind="block_b">` + "\n" +
		"Discord bridge config including bot token rotation.\n" +
		`</untrusted_block id=0000000000000000>`
	if got := promptguard.Canonicalize(out); got != want {
		t.Fatalf("prompt drifted:\ngot:\n%s\nwant:\n%s", got, want)
	}

	// The rule that makes the boundary verifiable travels with the prompt and
	// names the SAME id as the markers.
	if !strings.HasPrefix(system, recurrenceSystemPrompt) {
		t.Errorf("system prompt lost its classification instructions:\n%s", system)
	}
	if !strings.Contains(promptguard.Canonicalize(system), "id=0000000000000000") {
		t.Errorf("system prompt carries no nonce-bound rule:\n%s", system)
	}
}

func TestBuildRecurrencePrompt_TruncatesContent(t *testing.T) {
	long := strings.Repeat("abcdefghij ", 200) // 2200 bytes — exceeds MaxContentLen 800
	src := BlockInfo{
		ID:        "019d0000-0000-7000-9000-000000000001",
		Title:     "Long block",
		Content:   long,
		UpdatedAt: time.Now(),
	}
	cand := recurrenceCandidate{
		TargetID:    "019d0000-0000-7000-9000-000000000002",
		TargetTitle: "Other block",
		TargetText:  long,
		TitleSim:    0.6,
	}
	_, out := buildRecurrencePrompt(src, cand)
	if len(out) > 4*MaxContentLen {
		t.Errorf("prompt too long: %d bytes (truncate not effective)", len(out))
	}
}

// TestRecurrenceMinConfidenceFloor verifies that 'recurrent' carries the higher
// 0.8 floor relative to topical/factual/causal/supersedes (0.7). Welle 38b
// rationale: Phase-2 LLM-classification has more error modes than the
// established types, so the gate is one quantisation step above the others.
func TestRecurrenceMinConfidenceFloor(t *testing.T) {
	if got := defaultGenerating("recurrent"); got != 0.8 {
		t.Errorf("recurrent floor: want 0.8, got %v", got)
	}
	if !validRelationships["recurrent"] {
		t.Error("'recurrent' not in validRelationships")
	}
}

func TestRecurrenceVersionBump(t *testing.T) {
	if Version != 5 {
		t.Errorf("Version: want 5 (Welle 38b), got %d", Version)
	}
}
