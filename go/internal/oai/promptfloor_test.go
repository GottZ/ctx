package oai

// The counter of the window check before the call (#721): its count of a
// message array never exceeds the engine's token count. The fixture holds
// synthetic texts — prose, code, minified JSON, base64, hex, CJK,
// Devanagari, Arabic with marks, emoji, contractions, special-token strings
// and random mixes of them — with the exact count of the engine's
// tokenizer, special tokens recognised (a chat template rendered to one
// string) and not (content encoded as data), and the reference count of the
// counter from the measurement that produced it.

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
)

type floorFixture struct {
	Name          string `json:"name"`
	Text          string `json:"text"`
	TokensSpecial int    `json:"tokens_special"`
	TokensData    int    `json:"tokens_data"`
	Units         int    `json:"units"`
}

func readFloorFixtures(t *testing.T) []floorFixture {
	t.Helper()
	f, err := os.Open("testdata/prompt_floor_word_digit_split.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []floorFixture
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var x floorFixture
		if err := json.Unmarshal(sc.Bytes(), &x); err != nil {
			t.Fatal(err)
		}
		out = append(out, x)
	}
	if err := sc.Err(); err != nil || len(out) < 100 {
		t.Fatalf("fixture: %d items, %v", len(out), err)
	}
	return out
}

func messagesOf(t *testing.T, msgs ...map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(msgs) // escapes <, > and & as \u003c… — the decoder's path
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestWordDigitFloorNeverAboveTheTokenizer: for every fixture text, as one
// user message and split over a system message and text parts, the count is
// the reference count and at most both exact token counts.
func TestWordDigitFloorNeverAboveTheTokenizer(t *testing.T) {
	for _, x := range readFloorFixtures(t) {
		limit := min(x.TokensSpecial, x.TokensData)
		whole := wordDigitFloor(messagesOf(t, map[string]any{"role": "user", "content": x.Text}))
		if whole != x.Units || whole > limit {
			t.Errorf("%s: count %d, reference %d, tokens %d/%d", x.Name, whole, x.Units, x.TokensSpecial, x.TokensData)
		}
		r := []rune(x.Text)
		a, b, c := string(r[:len(r)/3]), string(r[len(r)/3:2*len(r)/3]), string(r[2*len(r)/3:])
		split := wordDigitFloor(messagesOf(t,
			map[string]any{"role": "system", "content": a},
			map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": b}, {"type": "text", "text": c}}}))
		if split > whole {
			t.Errorf("%s: split over messages and parts counts %d, the whole text %d", x.Name, split, whole)
		}
	}
}

// TestWordDigitFloorRoles: system, developer, user and tool text counts;
// assistant content, names, tool calls and image parts do not.
func TestWordDigitFloorRoles(t *testing.T) {
	for _, tc := range []struct {
		name string
		msgs []map[string]any
		want int
	}{
		{"user string", []map[string]any{{"role": "user", "content": "one two 34"}}, 4},
		{"developer and tool, read as one text", []map[string]any{{"role": "developer", "content": "a b"}, {"role": "tool", "content": "c", "tool_call_id": "x1"}}, 2},
		{"assistant not counted", []map[string]any{{"role": "user", "content": "a"}, {"role": "assistant", "content": "b c d e f"}}, 1},
		{"image parts and names count nothing", []map[string]any{{"role": "user", "name": "alpha beta", "content": []map[string]any{
			{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,QUJDREVGR0g="}}, {"type": "text", "text": "word"}}}}, 1},
		{"a run across two parts counts once", []map[string]any{{"role": "user", "content": []map[string]any{{"type": "text", "text": "ab"}, {"type": "text", "text": "cd"}}}}, 1},
		{"special tokens count nothing", []map[string]any{{"role": "user", "content": "<|im_start|>x<think>y</think>z<|reserved_token_12|>"}}, 3},
		{"a span with whitespace is no special token", []map[string]any{{"role": "user", "content": "<a b>"}}, 2},
		{"a span past 64 bytes is no special token", []map[string]any{{"role": "user", "content": "<" + strings.Repeat("ab1", 22) + ">"}}, 44},
		{"non-ASCII joins a run, alone it counts nothing", []map[string]any{{"role": "user", "content": "Größe 東京 Ελλάδα"}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := wordDigitFloor(messagesOf(t, tc.msgs...)); got != tc.want {
				t.Fatalf("count %d, want %d", got, tc.want)
			}
		})
	}
	// JSON escapes are read as what they decode to.
	if got := wordDigitFloor(json.RawMessage(`[{"role":"user","content":"\u0041\u0042 \u003cthink\u003e c\nd \ud83d\ude00e"}]`)); got != 4 {
		t.Fatalf("escaped text: count %d, want 4 (AB, c, d, the emoji with e)", got)
	}
}

// TestPromptFloorsOver: only a row that declares a known counter and a
// window is checked; a message array shorter than the window is never
// counted (the count cannot reach it); the count is made once per kind.
func TestPromptFloorsOver(t *testing.T) {
	msgs := messagesOf(t, map[string]any{"role": "user", "content": strings.Repeat("word ", 300)})
	declared := func(numCtx int) *backends.Backend {
		return &backends.Backend{NumCtx: numCtx, Metadata: map[string]any{"prompt_floor": backends.PromptFloorWordDigitSplit}}
	}
	f := &promptFloors{messages: msgs}
	for _, tc := range []struct {
		name string
		b    *backends.Backend
		want bool
	}{
		{"window below the count", declared(299), true},
		{"window at the count", declared(300), true},
		{"window above the count", declared(301), false},
		{"no window", declared(0), false},
		{"no declaration", &backends.Backend{NumCtx: 10}, false},
		{"unknown declaration", &backends.Backend{NumCtx: 10, Metadata: map[string]any{"prompt_floor": "other"}}, false},
	} {
		if got := f.over(tc.b); got != tc.want {
			t.Errorf("%s: over = %v, want %v", tc.name, got, tc.want)
		}
	}
	if len(f.got) != 1 || f.got[backends.PromptFloorWordDigitSplit] != 300 {
		t.Fatalf("counts made %v, want one count of 300", f.got)
	}
	short := &promptFloors{messages: msgs}
	if short.over(declared(len(msgs) + 1)) || len(short.got) != 0 {
		t.Fatalf("a message array shorter than the window was counted: %v", short.got)
	}
	// The skip is exactly "shorter than the window": a digit string counts
	// one per byte, so an array barely longer than the window is over it.
	digits := messagesOf(t, map[string]any{"role": "user", "content": strings.Repeat("7", 1000)})
	if f := (&promptFloors{messages: digits}); !f.over(declared(1000)) {
		t.Fatalf("1000 digits in a %d-byte array against a window of 1000: not over", len(digits))
	}
}

// BenchmarkWordDigitFloor is the check's cost on a message array at the
// gateway's default body cap (8 MiB): the one pass the count makes. A
// request whose message array is shorter than the row's window does not
// pay it at all (promptFloors.over).
func BenchmarkWordDigitFloor(b *testing.B) {
	for _, tc := range []struct{ name, unit string }{
		{"prose", "The window of the row is 393216 tokens; Größe und Übergabe. "},
		{"code", "func f(x int) map[string]any { return map[string]any{\"a\": x<<2} }\n"},
		{"cjk", "東京都の天気は晴れです。"},
	} {
		content := strings.Repeat(tc.unit, (8<<20)/len(tc.unit))
		raw, _ := json.Marshal([]map[string]any{{"role": "user", "content": content}})
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				_ = wordDigitFloor(raw)
			}
		})
	}
}
