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
	"errors"
	"io"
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
//     caller's sentinel. This helper knows only these two byte forms; a
//     caller whose parser reads further shapes as the empty verdict (dream's
//     lone empty-array wrapper, a recurrence object without a verdict) must
//     refuse those itself whenever the result differs from its input, as
//     parseLinksRaw and parseRecurrenceResponse do.
//   - More than a stray closing fence follows. `{...} ` + "```" with no fence
//     opened is unchanged, as StripJSONFence leaves it (Welle T04-13).
//   - What follows — after at most one closing fence — is commentary, which
//     here has a fixed meaning (isCommentary): it does not begin with a JSON
//     structural character (`{ } [ ] , : "`), it holds no further fence
//     anywhere and at most 64 brackets (maxCommentaryBrackets), and no
//     further JSON object or array begins anywhere in it.
//
// The last rule is the one that keeps a correction or a fragment from being
// read as commentary. A second value, fenced or inline, after a sentence such
// as "Wait, I used a wrong ID. Let me redo this properly." can be a correction
// as well as a restatement, and only a guess tells the two apart; objects
// without their opening bracket (`{...},\n{...}\n]`) mean the first object is
// one entry of a list. Taking the first value would book a verdict the answer
// does not stand behind. A further JSON object or array "begins" at a '{' or
// '[' from which json.Decoder either reads a complete value or runs out of
// input inside one (a correction the output cap cut off) — input meaning at
// most the next 256 bytes, so 256 bytes of valid JSON in a row count as a
// value even if a syntax error follows (valueWindow). So `[1]`, `[]`, `{}` and
// an inline `{"a":2}` in the commentary make the whole answer an error, while
// brackets that cannot open JSON stay prose: `{id}`, `A[XX]`, `[see above]`,
// `[[Some Title]]`, a markdown link. Inline code in single backticks is prose
// too; any further triple-backtick fence is not, with or without JSON in it.
// The rule finds a second JSON value, not a second answer: a correction
// written only in prose ("On reflection, these are unrelated.") or in a
// notation that is not JSON (single quotes, Python literals, YAML, key: value)
// is commentary, and the first value is taken.
// When in doubt the rule refuses: every answer it refuses was a parse error
// before this helper existed, and a parse error costs a retry where a wrongly
// accepted answer costs a wrong verdict or the multi-day inert cooldown.
//
// It never takes a value out of prose. The dream docs name "grab the first
// {...}" as the leniency the zero-link contract refuses; this helper stays on
// the other side of that line by taking a value only from the very start of
// the answer, and it looks into the remainder only to refuse.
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
	if rest == "" || !isCommentary(rest) || isEmptyJSONContainer(v) {
		return s
	}
	return string(v)
}

// isCommentary reports whether rest, the non-empty text after a leading JSON
// value and at most one closing fence, is commentary in the sense of
// LeadingJSONValue: it does not begin with a JSON structural character, holds
// no further fence and at most maxCommentaryBrackets brackets, and no JSON
// object or array begins anywhere in it.
func isCommentary(rest string) bool {
	if strings.ContainsRune(`{}[],:"`, rune(rest[0])) || strings.Contains(rest, "```") {
		return false
	}
	if strings.Count(rest, "{")+strings.Count(rest, "[") > maxCommentaryBrackets {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if (rest[i] == '{' || rest[i] == '[') && opensJSONValue(rest[i:]) {
			return false
		}
	}
	return true
}

// maxCommentaryBrackets caps how many '{' and '[' a remainder may hold and
// still be commentary; past it, the answer stays a parse error. The window
// below bounds each decode, not their number: a remainder of brackets that
// each fail just inside the window cost 144 ms at 32 KB, 523 ms at 100 KB and
// 5.7 s at 1 MB before the cap (PR #603 review, second round). With the cap
// the scan decodes at most 64 × 256 bytes; the worst remainder left, 64 such
// brackets in 1 MB of prose, takes 0.9 ms. 64 is ten times the most brackets
// a remainder taken as commentary held in the recorded link and recurrence
// answers (6; the longest such remainder was 1.8 KB), and the cap only ever
// refuses more — every answer it refuses was a parse error before this helper
// existed.
const maxCommentaryBrackets = 64

// valueWindow bounds what opensJSONValue reads from one bracket. Without it
// the scan in isCommentary is quadratic on a degenerate tail: 32 000 nested
// '[' followed by a letter took 10 s, because every bracket decodes up to
// json's nesting limit before the syntax error. With it each decode reads at
// most 256 bytes. The bound only ever refuses more: a window that ends inside
// a value reads as a value the input cut off.
const valueWindow = 256

// opensJSONValue reports whether a JSON value begins at the start of s:
// json.Decoder reads a complete value there, or the input — or valueWindow —
// ends inside one. A syntax error — `{id}`, `[see above]` — means no value
// begins there.
func opensJSONValue(s string) bool {
	if len(s) > valueWindow {
		s = s[:valueWindow]
	}
	var v json.RawMessage
	err := json.NewDecoder(strings.NewReader(s)).Decode(&v)
	return err == nil || errors.Is(err, io.ErrUnexpectedEOF)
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
