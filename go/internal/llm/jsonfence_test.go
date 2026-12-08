package llm

import "testing"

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
