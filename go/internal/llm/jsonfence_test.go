package llm

import (
	"strings"
	"testing"
)

// TestStripJSONFence pins the lenient variant. The row that carries the
// behaviour decision of Welle T04-13 is "trailing fence, never opened": an
// answer ending in ``` without opening one keeps its ```, because at that
// point the backticks are model content and not fence syntax. dream's
// recurrence parser used to swallow them and no longer does.
func TestStripJSONFence(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"plain object", `{"a":1}`, `{"a":1}`},
		{"plain array", `[1,2,3]`, `[1,2,3]`},
		{"json fence with newlines", "```json\n{\"a\":1}\n```", `{"a":1}`},
		{"json fence without newlines", "```json{\"a\":1}```", `{"a":1}`},
		{"bare fence", "```\n{\"a\":1}\n```", `{"a":1}`},
		{"fence with surrounding whitespace", "  \n ```json\n{\"a\":1}\n```  \n ", `{"a":1}`},
		{"plain json with surrounding whitespace", "  \n\t{\"a\":1}\r\n  ", `{"a":1}`},
		{"opening fence, never closed", "```json\n{\"a\":1}", `{"a":1}`},
		{"trailing fence, never opened", "{\"a\":1} ```", "{\"a\":1} ```"},
		{"trailing fence, never opened, no space", "{\"a\":1}```", "{\"a\":1}```"},
		{"trailing fence, never opened, newline", "{\"a\":1}\n```", "{\"a\":1}\n```"},
		{"backticks inside a json string value", "{\"a\":\"x```y\"}", "{\"a\":\"x```y\"}"},
		{"empty", "", ""},
		{"whitespace only", "   \n\t ", ""},
		{"fence marker only", "```", ""},
		{"json fence marker only", "```json", ""},
		{"invalid utf8 body stays byte-identical", "\xff\xfe{\"a\":1}", "\xff\xfe{\"a\":1}"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripJSONFence(tc.raw); got != tc.want {
				t.Errorf("StripJSONFence(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// TestStripJSONFenceIdempotent: applying the strip twice must not change the
// result. A second pass over an already unwrapped body is what happens when a
// caller chain grows a second tolerance point, and it must be a no-op.
func TestStripJSONFenceIdempotent(t *testing.T) {
	raws := []string{
		`{"a":1}`,
		"```json\n{\"a\":1}\n```",
		"```\n[1,2]\n```",
		"{\"a\":1} ```",
		"",
	}
	for _, raw := range raws {
		once := StripJSONFence(raw)
		if twice := StripJSONFence(once); twice != once {
			t.Errorf("not idempotent for %q: once=%q twice=%q", raw, once, twice)
		}
	}
}

// TestLeadingJSONValue pins the one shape the helper acts on — a non-empty
// object or array followed by commentary — and, as importantly, everything
// that comes back untouched so that the caller's json.Unmarshal keeps
// reporting the error it reported before the helper existed.
func TestLeadingJSONValue(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		// Acts: value, then commentary.
		{"object, then prose", "{\"a\":1}\n\nBoth blocks share the topic.", `{"a":1}`},
		{"array, closing fence, then prose", "[{\"a\":1}]\n```\n\n**Reasoning:** because.", `[{"a":1}]`},
		{"leading whitespace", " \n\t{\"a\":1} trailing", `{"a":1}`},
		{"braces and brackets inside strings", "{\"a\":\"}]\"} tail", "{\"a\":\"}]\"}"},
		{"inner whitespace is kept verbatim", "{ \"a\" : 1 }\nx", "{ \"a\" : 1 }"},
		{"braces later in the prose do not matter", "[1]\n\nsee {this} and [that]", `[1]`},
		{"title shapes with placeholders", "{\"a\":1}\n\nBoth follow \"Session digest {id} seg {N}\" and \"A[XX] W3\".", `{"a":1}`},
		{"wiki and markdown links", "[1]\n\nsee [[Some Title]] and [the docs](https://example.org/x)", `[1]`},
		{"inline code", "{\"a\":1}\n\n**Reasoning:** both touch `parseLinks` and `run_store`.", `{"a":1}`},
		{"a numbered list", "{\"a\":1}\n\n1. same topic\n2. same day", `{"a":1}`},
		// Documented limit: a correction without a second JSON value is prose.
		{"a correction in prose only", "{\"a\":1}\n\nOn reflection, these are unrelated.", `{"a":1}`},
		{"a correction in non-JSON notation", "{\"a\":1}\n\nCorrected: {'a': 2}", `{"a":1}`},

		// Does not act: nothing follows.
		{"plain object", `{"a":1}`, `{"a":1}`},
		{"plain array", `[1,2,3]`, `[1,2,3]`},
		{"plain array with surrounding whitespace", " [1] \n", " [1] \n"},
		{"empty array alone", `[]`, `[]`},

		// Does not act: only a stray closing fence follows (T04-13).
		{"object, then unopened fence", "{\"a\":1} ```", "{\"a\":1} ```"},
		{"object, newline, unopened fence", "{\"a\":1}\n```", "{\"a\":1}\n```"},

		// Does not act: the value is empty.
		{"empty array, then prose", "[]\n\nNo candidate is related.", "[]\n\nNo candidate is related."},
		{"spaced empty array, then prose", "[ ] candidate A: unrelated", "[ ] candidate A: unrelated"},
		{"empty object, then prose", "{}\nI could not decide.", "{}\nI could not decide."},
		{"multi-line empty object, then prose", "{\n}\nnothing", "{\n}\nnothing"},

		// Does not act: a second value or a second fenced block follows.
		{"second object", `{"a":1}{"b":2}`, `{"a":1}{"b":2}`},
		{"second array on the next line", "[1]\n[2]", "[1]\n[2]"},
		{"closing fence, then second value", "[1]\n```\n[2]", "[1]\n```\n[2]"},
		{"closing fence, then second fenced block", "[1]\n```\n```json\n[2]\n```", "[1]\n```\n```json\n[2]\n```"},

		// Does not act: the commentary holds another value or another fence,
		// anywhere — the model corrected or continued itself (PR #603 review,
		// first gap: only the first byte of the remainder used to be checked).
		{"prose, then a second fenced value", "[1]\n```\n\nWait, I used a wrong ID. Let me redo this properly.\n\n```json\n[2]", "[1]\n```\n\nWait, I used a wrong ID. Let me redo this properly.\n\n```json\n[2]"},
		{"prose, then a second inline value", "{\"a\":1}\n\nWait, let me reconsider.\n\n{\"a\":2}", "{\"a\":1}\n\nWait, let me reconsider.\n\n{\"a\":2}"},
		{"prose, then a second value cut off", "[1]\n\nCorrected: [{\"a\":", "[1]\n\nCorrected: [{\"a\":"},
		{"prose, then a fence without JSON", "[1]\n```\n\nReasoning:\n```\nplain text\n```", "[1]\n```\n\nReasoning:\n```\nplain text\n```"},
		{"prose, then a lone fence", "[1]\n```\n\nReasoning: done.\n```", "[1]\n```\n\nReasoning: done.\n```"},
		{"a numeric citation is a value", "[1]\n\nsee [1]", "[1]\n\nsee [1]"},
		{"an empty array in prose is a value", "{\"a\":1}\n\nit returns [] when empty", "{\"a\":1}\n\nit returns [] when empty"},
		{"a value in inline code", "{\"a\":1}\n\nreally `{\"a\":2}`", "{\"a\":1}\n\nreally `{\"a\":2}`"},

		// Does not act: the value is the first piece of a larger structure
		// (PR #603 review, second gap: objects without the opening bracket).
		{"objects without the opening bracket", "{\"a\":1},\n{\"a\":2}\n]", "{\"a\":1},\n{\"a\":2}\n]"},
		{"object, comma, then the cut", "{\"a\":1},", "{\"a\":1},"},
		{"object, comma, second object cut off", "{\"a\":1},\n{\"a\":", "{\"a\":1},\n{\"a\":"},
		{"object, stray closing bracket", "{\"a\":1}\n]", "{\"a\":1}\n]"},
		{"object, stray closing brace", "{\"a\":1}}", "{\"a\":1}}"},
		{"object, then a key", "{\"a\":1}\"b\":2}", "{\"a\":1}\"b\":2}"},
		{"object, then a colon", "{\"a\":1}: x", "{\"a\":1}: x"},

		// Does not act: no complete leading object or array.
		{"truncated object", `{"a":`, `{"a":`},
		{"invalid number", `[{"c": 045}] tail`, `[{"c": 045}] tail`},
		{"prose first", `Sure: {"a":1}`, `Sure: {"a":1}`},
		{"scalar null", "null and then prose", "null and then prose"},
		{"scalar number", "42 tail", "42 tail"},
		{"scalar string", `"x" tail`, `"x" tail`},
		{"empty", "", ""},
		{"whitespace only", " \n ", " \n "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := LeadingJSONValue(tc.in); got != tc.want {
				t.Errorf("LeadingJSONValue(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestLeadingJSONValueAfterStripJSONFence walks the composition the two dream
// parsers use on the answer shape that motivated the helper: a fenced value
// followed by commentary. StripJSONFence removes the opening fence only (the
// closing one is not at the end), LeadingJSONValue takes the value.
func TestLeadingJSONValueAfterStripJSONFence(t *testing.T) {
	raw := "```json\n[\n  {\"target_id\": \"x\", \"type\": \"topical\", \"confidence\": 0.9}\n]\n```\n\n**Reasoning:**\n\n- strong topical match."
	want := "[\n  {\"target_id\": \"x\", \"type\": \"topical\", \"confidence\": 0.9}\n]"
	if got := LeadingJSONValue(StripJSONFence(raw)); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// Idempotent: a second pass over an already extracted value is a no-op.
	if got := LeadingJSONValue(want); got != want {
		t.Errorf("not idempotent: %q", got)
	}
}

// TestLeadingJSONValueWindow pins the bound on the remainder scan
// (valueWindow): a bracket followed by more valid JSON than the window holds
// counts as a value even when a syntax error comes later, and a degenerate
// remainder of nested brackets is refused without decoding each of them to
// json's nesting limit (that took seconds before the bound).
func TestLeadingJSONValueWindow(t *testing.T) {
	for name, tail := range map[string]string{
		"valid JSON longer than the window, then a syntax error": "[" + strings.Repeat(" ", valueWindow) + "x",
		"nested brackets, then a letter":                         strings.Repeat("[", 16000) + "x",
	} {
		in := "{\"a\":1}\n\nsee " + tail
		if got := LeadingJSONValue(in); got != in {
			t.Errorf("%s: LeadingJSONValue took %q", name, got)
		}
	}
	// Just inside the window the syntax error is seen, and the bracket is prose.
	in := "{\"a\":1}\n\nsee [" + strings.Repeat(" ", valueWindow-3) + "x"
	if got := LeadingJSONValue(in); got != `{"a":1}` {
		t.Errorf("syntax error inside the window: got %q", got)
	}
}

// TestLeadingJSONValueBracketCap pins the cap on the number of brackets the
// remainder scan decodes (maxCommentaryBrackets, 64; PR #603 review, second
// round). The window alone bounded each decode, not their number: a remainder
// of brackets that each fail just inside the window cost 242 ms at 32 KB and
// 8 s at 1 MB. Past the cap the remainder is not commentary. The recordings
// hold at most 6 brackets in a remainder that was taken as commentary.
func TestLeadingJSONValueBracketCap(t *testing.T) {
	const head = "{\"a\":1}\n\nsee "
	if got := LeadingJSONValue(head + strings.Repeat("{id} ", 64)); got != `{"a":1}` {
		t.Errorf("64 brackets of prose: got %q, want the value", got)
	}
	for name, tail := range map[string]string{
		"65 brackets of prose":               strings.Repeat("{id} ", 65),
		"32 KB of brackets failing late":     strings.Repeat(strings.Repeat("[", valueWindow-1)+"x", 128),
		"brackets of prose spread over text": strings.Repeat("A[XX] and so on ", 70),
	} {
		in := head + tail
		if got := LeadingJSONValue(in); got != in {
			t.Errorf("%s: LeadingJSONValue took %q", name, got[:min(len(got), 40)])
		}
	}
}

// TestLeadingJSONValueAfterStripJSONFence_Correction walks the same
// composition on the recorded correction shape of the PR #603 review: a fenced
// array, a sentence that withdraws it, and a second fenced array. StripJSONFence
// removes the outer fences only, so the remainder after the first array still
// holds the second fence and the second array; the answer must stay an error,
// never the withdrawn first array.
func TestLeadingJSONValueAfterStripJSONFence_Correction(t *testing.T) {
	raw := "```json\n[{\"target_id\": \"wrong\"}]\n```\n\nWait, I used a wrong ID. Let me redo this properly.\n\n```json\n[{\"target_id\": \"right\"}]\n```"
	stripped := StripJSONFence(raw)
	if got := LeadingJSONValue(stripped); got != stripped {
		t.Errorf("LeadingJSONValue took %q out of a corrected answer", got)
	}
}
