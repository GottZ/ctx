// jsonfence.go — the one lenient markdown-fence strip for LLM JSON answers.
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
//
// Three packages carried a byte-similar copy of this trim (dream/parse.go,
// dream/recurrence.go, goldbench/axis_keywords.go) and the copies had drifted
// apart in exactly the way copies do: one tested the prefix on the untrimmed
// input, one on the trimmed one, and one tested nothing at all. This file is
// the single lenient variant; the drift is documented on the function.
//
// Source: https://github.com/GottZ/ctx
package llm

import (
	"encoding/json"
	"strings"
)

// StripJSONFence peels a leading ```json (or bare ```) markdown fence and its
// matching trailing ``` off an LLM answer and returns the body. It is
// idempotent on plain JSON: an answer that carries no fence comes back with
// nothing removed but its surrounding whitespace.
//
// The HasPrefix test runs on the TRIMMED string, and the doc comment says so
// deliberately. The dream variant this helper replaces tested the UNTRIMMED
// input and therefore silently depended on every caller trimming first — a
// contract its own comment never stated, and one a new caller had no way to
// read off the signature.
//
// A trailing ``` is removed ONLY when the answer actually opens a fence. An
// answer that merely ends in ``` without opening one is model content, not
// fence syntax, and stays untouched.
//
// Three neighbouring fence handlers stay separate on purpose — they answer
// different questions and must not collapse into this one:
//
//   - topiclabel.stripCodeFence is STRICT: it unwraps only a fence that spans
//     the ENTIRE input and returns the input unchanged otherwise, so a
//     fenced-plus-commentary answer still fails the structural label gate.
//     Making it lenient would widen that gate.
//   - llm.jsonFenceRe (temporal.go) EXTRACTS an embedded {...} object out of
//     arbitrary surrounding prose. It is a search, not a trim.
//   - rrf.jsonArrayPattern extracts a JSON integer array from free text and is
//     not about fences at all.
func StripJSONFence(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	return strings.TrimSpace(s)
}

// LeadingJSONValue returns the JSON object or array that s opens with when the
// model went on to COMMENT on it, and s unchanged in every other case.
//
// It exists for answers of the shape
//
//	```json
//	[ {"target_id": "...", ...} ]
//	```
//
//	**Reasoning:** the source block ...
//
// and its unfenced sibling `{...}\n\nBoth blocks share ...`: the model gave the
// JSON the prompt asked for and then kept talking. StripJSONFence leaves that
// commentary in place (it removes a closing fence only at the very end), and
// json.Unmarshal rejects the whole answer with "invalid character after
// top-level value". Call it on the output of StripJSONFence.
//
// This is narrower than "take the first value", on purpose. The value is
// returned only when all of the following hold; otherwise s comes back as it
// was, and the caller's own json.Unmarshal reports what it reported before:
//
//   - s opens (after whitespace) with '{' or '[' and that value decodes. Prose
//     first, a scalar, a truncated or malformed value: unchanged.
//   - The value is not empty. `[]` or `{}` followed by text stays an error: an
//     empty answer is a verdict of its own ("nothing to link"), and a caller
//     must not book it on the strength of an answer that then says something
//     else. A bare `[]` without trailing text is untouched and remains that
//     caller's sentinel.
//   - Something follows the value, and — after one closing fence — it starts
//     with neither '{', '[' nor another fence. A second value or a second
//     fenced block is a correction, a continuation or a JSON-lines answer, not
//     commentary, and picking the first of two values would be a guess.
//   - More than a stray closing fence follows. `{...} ` + "```" with no fence
//     opened is unchanged, as StripJSONFence leaves it (Welle T04-13).
//
// It is not a scanner: it never looks for JSON inside prose. The dream docs
// name "grab the first {...}" as the leniency the zero-link contract refuses;
// this helper stays on the other side of that line by taking a value only from
// the very start of the answer and only when the remainder cannot be a second
// answer.
func LeadingJSONValue(s string) string {
	t := strings.TrimLeft(s, " \t\r\n")
	if t == "" || (t[0] != '{' && t[0] != '[') {
		return s
	}
	dec := json.NewDecoder(strings.NewReader(t))
	var v json.RawMessage
	if err := dec.Decode(&v); err != nil {
		return s
	}
	rest := strings.TrimSpace(t[dec.InputOffset():])
	rest = strings.TrimSpace(strings.TrimPrefix(rest, "```"))
	if rest == "" || rest[0] == '{' || rest[0] == '[' || strings.HasPrefix(rest, "```") {
		return s
	}
	if isEmptyJSONContainer(v) {
		return s
	}
	return string(v)
}

// isEmptyJSONContainer reports whether v is `[]` or `{}` up to whitespace. v
// is a value json.Decoder already accepted, so two non-space bytes can only be
// one of those two.
func isEmptyJSONContainer(v []byte) bool {
	n := 0
	for _, b := range v {
		switch b {
		case ' ', '\t', '\r', '\n':
		default:
			n++
			if n > 2 {
				return false
			}
		}
	}
	return n == 2
}
