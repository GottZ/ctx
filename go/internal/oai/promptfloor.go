package oai

import (
	"encoding/json"
	"sync"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
)

// The window check before the call (#721): the gateway refuses a prompt
// that cannot fit the window of the row it is about to call, instead of
// leaving that to the upstream — an engine may accept far more than the
// row's num_ctx, and the row's window is then no limit for /v1 consumers.
// It may never refuse a prompt that fits, and ctx has no tokenizer of the
// engine, so the check counts a LOWER BOUND of the engine's prompt tokens,
// with a counter the row declares (metadata.prompt_floor), and refuses only
// when that bound alone reaches the window. A row without a declaration is
// never checked; its upstream decides, as before.

// promptFloorCounters maps a declared kind to its counter over the
// request's message array. A further tokenizer family is a further row.
var promptFloorCounters = map[string]func(messages json.RawMessage) int{
	backends.PromptFloorWordDigitSplit: wordDigitFloor,
}

// promptFloors computes each declared kind's bound once per request, on the
// first row that needs it: never for a request whose message array is
// shorter than the row's window (the bound is at most its byte count), so a
// request below the window pays nothing. Safe for the walker's acquirer
// goroutine (WalkRules.OverWindow).
type promptFloors struct {
	messages json.RawMessage
	mu       sync.Mutex
	got      map[string]int
}

// over reports that the prompt cannot fit b's window: b declares a known
// counter, its window is known, and the counted bound reaches it. An engine
// needs at least one token beside the prompt, so a prompt of num_ctx tokens
// fits no window of num_ctx either.
func (f *promptFloors) over(b *backends.Backend) bool {
	kind := b.PromptFloor()
	count, ok := promptFloorCounters[kind]
	if !ok || b.NumCtx <= 0 || len(f.messages) < b.NumCtx {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	n, done := f.got[kind]
	if !done {
		n = count(f.messages)
		if f.got == nil {
			f.got = map[string]int{}
		}
		f.got[kind] = n
	}
	return n >= b.NumCtx
}

// wordDigitFloor is the counter of backends.PromptFloorWordDigitSplit over a
// message array as the route checked it (parseMessages): the text of the
// system, developer, user and tool messages — string content and text parts,
// in order, read as ONE text (a run across two of them counts once, so the
// count never exceeds the sum over the separate texts the template renders).
// Assistant messages are not counted: a template may drop or reshape their
// reasoning and trim their content. Tools, names, images and every other
// key count nothing; the bound only gets smaller for it.
//
// What it counts, and why that is at most the engine's token count:
//
//   - every maximal run of ASCII letters and non-ASCII bytes that holds at
//     least one ASCII letter, and every ASCII digit. The engine's
//     pre-tokenizer never puts two ASCII letters with an ASCII non-letter
//     between them into one piece, and gives every ASCII digit a piece of
//     its own, so distinct runs and digits lie in distinct pieces, and every
//     piece is at least one token. Only ASCII is classified: what is a
//     letter outside ASCII depends on the Unicode version of each side, and
//     a non-ASCII character here never splits or starts a run — it can only
//     join runs, which lowers the count;
//   - nothing inside a span from '<' to the next '>' of at most
//     promptFloorSpanMax bytes without whitespace or a further '<': such a
//     span may be a special token, one token whatever it spells. A span
//     that breaks keeps its units.
//
// Measured (#721) over 43 961 logged calls and 11 235 archived wire bodies
// served with one such tokenizer (by SGLang and by another engine): at most
// 0.734 of the engine's prompt_tokens, typically 0.64; never above it, and
// never above the exact count of 20 017 synthetic texts, special-token
// strings among them.
func wordDigitFloor(messages json.RawMessage) int {
	var c floorCounter
	it, ok := newArrayIter(messages)
	if !ok {
		return 0
	}
	for i := 0; ; i++ {
		m, more := it.next()
		if !more {
			break
		}
		vals, perr := messageMembers(i, m)
		if perr != nil {
			continue
		}
		role, perr := messageRole(i, vals[msgRole])
		if perr != nil || role == "assistant" {
			continue
		}
		c.content(vals[msgContent])
	}
	return c.total()
}

// promptFloorSpanMax bounds a span that may be a special token: '<', at most
// this many bytes, '>'. Special tokens are a few dozen bytes at most.
const promptFloorSpanMax = 64

// floorCounter is wordDigitFloor's state over the decoded text, one byte at
// a time (a non-ASCII rune is its UTF-8 bytes, each one ≥ 0x80).
type floorCounter struct {
	n    int  // committed units
	pend int  // units inside an open span
	open bool // after a '<' that may start a special token
	span int  // bytes since that '<'
	run  bool // inside a run of ASCII letters and non-ASCII bytes
	has  bool // the run holds an ASCII letter
}

// content feeds a message's content: a string, or the text of its text parts.
func (c *floorCounter) content(v []byte) {
	if s, ok := stringContent(v); ok {
		c.text(s)
		return
	}
	it, ok := newArrayIter(v)
	if !ok {
		return
	}
	for {
		p, more := it.next()
		if !more {
			return
		}
		pit, ok := newMemberIter(p)
		if !ok {
			continue
		}
		var typ, text []byte
		for {
			k, pv, more := pit.next()
			if !more {
				break
			}
			switch {
			case cmpKeyName(k, "type") == 0:
				typ = pv
			case cmpKeyName(k, "text") == 0:
				text = pv
			}
		}
		if t, ok := stringContent(typ); ok && cmpKeyName(t, "text") == 0 {
			if s, ok := stringContent(text); ok {
				c.text(s)
			}
		}
	}
}

// text feeds the content of one JSON string, decoded (escapes resolved).
func (c *floorCounter) text(raw []byte) {
	d := strDecoder{raw: raw}
	var buf [4096]byte
	for {
		k := d.read(buf[:])
		if k == 0 {
			return
		}
		for _, b := range buf[:k] {
			c.byte(b)
		}
	}
}

// The byte classes of the counter: a letter of a run, a non-ASCII byte of a
// run, and every other ASCII byte (a run boundary).
const (
	floorBoundary = iota
	floorRunASCII
	floorRunOther
)

var floorClass = func() (t [256]uint8) {
	for b := range t {
		switch {
		case b >= utf8.RuneSelf:
			t[b] = floorRunOther
		case 'a' <= b|0x20 && b|0x20 <= 'z':
			t[b] = floorRunASCII
		}
	}
	return t
}()

// byte is one step of the counter.
func (c *floorCounter) byte(b byte) {
	if c.open {
		if c.span++; c.span > promptFloorSpanMax {
			c.n, c.pend, c.open = c.n+c.pend, 0, false
		}
	}
	switch floorClass[b] {
	case floorRunASCII:
		c.run, c.has = true, true
		return
	case floorRunOther:
		c.run = true
		return
	}
	c.byteBoundary(b)
}

// byteBoundary is the step for an ASCII byte that is no letter: it ends the
// run, and opens, closes or breaks a span, or counts a digit.
func (c *floorCounter) byteBoundary(b byte) {
	c.endRun()
	switch {
	case b == '>' && c.open:
		c.pend, c.open = 0, false
	case b == '<':
		c.n, c.pend, c.open, c.span = c.n+c.pend, 0, true, 0
	case c.open && (b == ' ' || '\t' <= b && b <= '\r'):
		c.n, c.pend, c.open = c.n+c.pend, 0, false
	case '0' <= b && b <= '9':
		c.unit()
	}
}

func (c *floorCounter) endRun() {
	if c.run && c.has {
		c.unit()
	}
	c.run, c.has = false, false
}

func (c *floorCounter) unit() {
	if c.open {
		c.pend++
	} else {
		c.n++
	}
}

// total ends the text: an open span never closed is no special token.
func (c *floorCounter) total() int {
	c.endRun()
	return c.n + c.pend
}
