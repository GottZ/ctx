package recblocks

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxMediaTypeLen bounds the media type a block names from a data URL or an
// audio format field: RFC 6838 allows 127 characters each for type and
// subtype, so a longer one is no media type and the block names none. A
// fixed bound of the format, not a policy.
const maxMediaTypeLen = 255

// request decomposes a present request body and returns its format.
func (b *builder) request(in Input, body []byte) string {
	if !utf8.Valid(body) {
		b.raw(body)
		return formatNotUTF8
	}
	if !json.Valid(body) {
		b.raw(body)
		return formatNotJSON
	}
	if !b.routedRequest(route(in), trimWS(body)) {
		b.jsonBlock(sideRequest, body, true)
	}
	return formatJSON
}

// routedRequest applies the rule of the route to a valid JSON body; false
// when the body is not what the route reads (nothing added then).
func (b *builder) routedRequest(rt string, body []byte) bool {
	o, ok := parseObject(body)
	if !ok {
		return false
	}
	switch rt {
	case opChat:
		return b.chatRequest(o, body)
	case opEmbed:
		return b.embedRequest(o, body)
	case opRerank:
		return b.rerankRequest(o, body)
	}
	return false
}

// chatRequest: an object with an array "messages".
func (b *builder) chatRequest(o object, body []byte) bool {
	v, ok := o.get(keyMessages)
	if !ok || !isArray(v) {
		return false
	}
	walkArray(v, func(i int, m []byte) bool {
		addr := "request/messages/" + strconv.Itoa(i)
		b.message(addr, addr, m)
		return true
	})
	if t, ok := o.get(keyTools); ok {
		b.jsonBlock("request/tools", t, true)
	}
	b.params(body, "messages", "tools")
	return true
}

// embedRequest: an object with "input".
func (b *builder) embedRequest(o object, body []byte) bool {
	in, ok := o.get(keyInput)
	if !ok {
		return false
	}
	const addr = "request/input"
	if s, ok := decodeString(in); ok {
		b.text(Block{Address: addr, Kind: kindText}, s)
	} else if !isArray(in) {
		b.jsonBlock(addr, in, true)
	} else if allNumbers(in) {
		b.tokens(addr, in)
	} else {
		walkArray(in, func(i int, e []byte) bool {
			b.embedInput(addr+"/"+strconv.Itoa(i), e)
			return true
		})
	}
	b.params(body, "input")
	return true
}

// embedInput is one element of an input array that is not one token list:
// a string, a token list (or a lone token), or other JSON.
func (b *builder) embedInput(addr string, e []byte) {
	if s, ok := decodeString(e); ok {
		b.text(Block{Address: addr, Kind: kindText}, s)
		return
	}
	if isNumber(e) || isArray(e) && allNumbers(e) {
		b.tokens(addr, e)
		return
	}
	b.jsonBlock(addr, e, true)
}

// tokens appends a token list, its raw JSON: not translatable.
func (b *builder) tokens(addr string, raw []byte) {
	b.add(Block{Address: addr, Kind: kindTokens, Inline: true}, raw)
}

// rerankRequest: an object with "query" and/or "documents".
func (b *builder) rerankRequest(o object, body []byte) bool {
	q, hasQ := o.get(keyQuery)
	d, hasD := o.get(keyDocuments)
	if !hasQ && !hasD {
		return false
	}
	if hasQ {
		b.textOrJSON("request/query", q)
	}
	if hasD {
		b.documents(d)
	}
	b.params(body, "query", "documents")
	return true
}

func (b *builder) documents(d []byte) {
	if !isArray(d) {
		b.jsonBlock("request/documents", d, true)
		return
	}
	walkArray(d, func(i int, doc []byte) bool {
		addr := "request/documents/" + strconv.Itoa(i)
		if o, ok := parseObject(doc); ok {
			if s, ok := o.str(keyText); ok {
				b.text(Block{Address: addr, Kind: kindText}, s)
				return true
			}
		}
		b.textOrJSON(addr, doc)
		return true
	})
}

// textOrJSON appends a string value as text, any other as raw JSON.
func (b *builder) textOrJSON(addr string, v []byte) {
	if s, ok := decodeString(v); ok {
		b.text(Block{Address: addr, Kind: kindText}, s)
		return
	}
	b.jsonBlock(addr, v, true)
}

// param is one member params writes: its decoded key, and where the member's
// key and value stand in the body.
type param struct {
	key         []byte
	rawKey, val span
}

// params appends the request's remaining top-level members — all of body's
// but skip — as one object: keys sorted ascending, each key and value as
// written, compact; the last occurrence of a key named twice. None
// remaining: none.
func (b *builder) params(body []byte, skip ...string) {
	n := 0
	walkObject(body, func(_, _ span) { n++ })
	ps := make([]param, 0, n)
	walkObject(body, func(rawKey, val span) {
		k, _ := decodeString(rawKey.of(body))
		if !slices.Contains(skip, string(k)) {
			ps = append(ps, param{key: k, rawKey: rawKey, val: val})
		}
	})
	if len(ps) == 0 {
		return
	}
	slices.SortStableFunc(ps, func(x, y param) int { return bytes.Compare(x.key, y.key) })
	out := append(make([]byte, 0, len(body)), '{') // never more than the body holds
	for i, p := range ps {
		if i+1 < len(ps) && bytes.Equal(p.key, ps[i+1].key) {
			continue // a later occurrence of the key wins
		}
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(append(append(out, p.rawKey.of(body)...), ':'), p.val.of(body)...)
	}
	b.jsonBlock("request/params", append(out, '}'), true)
}

// msgMeta is what every content block of one message carries.
type msgMeta struct {
	role, name, toolCallID string
	kind                   string // text, or tool_result for a tool or function message
}

// message decomposes one chat message at base (request/messages/{i} or
// response/choices/{idx}); textAddr is the address of a string content
// (the message's own in a request, base/content in an answer). Its blocks
// come in a fixed order: reasoning, content, refusal, tool calls, the
// legacy function_call.
func (b *builder) message(base, textAddr string, raw []byte) {
	o, ok := parseObject(raw)
	if !ok {
		b.jsonBlock(base, raw, true)
		return
	}
	m := msgMeta{role: o.text(keyRole), name: o.text(keyName), kind: kindText}
	if m.role == "tool" || m.role == "function" {
		m.kind, m.toolCallID = kindToolResult, o.text(keyToolCallId)
	}
	if r, ok := reasoningOf(o); ok {
		b.text(Block{Address: base + "/reasoning", Kind: kindText, Role: m.role, Name: "reasoning"}, r)
	}
	if c, ok := o.get(keyContent); ok && !isNull(c) {
		b.content(base, textAddr, c, m)
	}
	if r, ok := o.str(keyRefusal); ok {
		b.text(Block{Address: base + "/refusal", Kind: kindText, Role: m.role, Name: "refusal"}, r)
	}
	if tc, ok := o.get(keyToolCalls); ok && !isNull(tc) {
		b.toolCalls(base, m.role, tc)
	}
	if fc, ok := o.get(keyFunctionCall); ok && !isNull(fc) {
		b.functionCall(base+"/function_call", m.role, fc)
	}
}

// functionCall is the legacy single call of a message ({name, arguments}):
// a tool_call block like toolCall's, without an id.
func (b *builder) functionCall(addr, role string, raw []byte) {
	blk := Block{Address: addr, Kind: kindToolCall, Role: role}
	o, ok := parseObject(raw)
	if !ok {
		b.text(blk, raw)
		return
	}
	blk.Name = o.text(keyName)
	args, ok := o.get(keyArguments)
	if !ok {
		b.text(blk, raw)
		return
	}
	if s, ok := decodeString(args); ok {
		b.text(blk, s)
		return
	}
	b.text(blk, args)
}

// reasoningOf is a message's or a delta's reasoning: "reasoning_content",
// else "reasoning", when it is a string.
func reasoningOf(o object) ([]byte, bool) {
	if s, ok := o.str(keyReasoningContent); ok {
		return s, true
	}
	return o.str(keyReasoning)
}

// content decomposes a message's content: a string, or an array of parts.
func (b *builder) content(base, textAddr string, c []byte, m msgMeta) {
	if s, ok := decodeString(c); ok {
		b.text(Block{Address: textAddr, Kind: m.kind, Role: m.role, Name: m.name, ToolCallID: m.toolCallID}, s)
		return
	}
	if !isArray(c) {
		b.add(Block{Address: textAddr, Kind: kindJSON, Role: m.role, Name: m.name, ToolCallID: m.toolCallID,
			Translatable: true, Inline: true}, c)
		return
	}
	walkArray(c, func(j int, p []byte) bool {
		b.part(base+"/content/"+strconv.Itoa(j), p, m)
		return true
	})
}

// part decomposes one content part.
func (b *builder) part(addr string, raw []byte, m msgMeta) {
	blk := Block{Address: addr, Role: m.role, Name: m.name, ToolCallID: m.toolCallID}
	o, ok := parseObject(raw)
	if ok {
		switch o.text(keyType) {
		case "text":
			if s, ok := o.str(keyText); ok {
				blk.Kind = m.kind
				b.text(blk, s)
				return
			}
		case "image_url":
			b.imagePart(blk, o, raw)
			return
		case "input_audio":
			b.audioPart(blk, o, raw)
			return
		case "file":
			b.filePart(blk, o, raw)
			return
		}
	}
	blk.Kind, blk.Translatable, blk.Inline = kindJSON, true, true
	b.add(blk, raw)
}

// imagePart: the URL, inline only when it is not a data URL; a part without
// a URL string is its raw JSON, not inline.
func (b *builder) imagePart(blk Block, o object, raw []byte) {
	blk.Kind = kindImage
	url, ok := o.str(keyImageUrl)
	if !ok {
		if io, isObj := o.obj(keyImageUrl); isObj {
			url, ok = io.str(keyUrl)
		}
	}
	if !ok {
		b.add(blk, raw)
		return
	}
	mt, isData := dataURLMediaType(url)
	blk.MediaType, blk.Inline = mt, !isData
	b.add(blk, url)
}

// audioPart: the base64 data, the media type from the format field.
func (b *builder) audioPart(blk Block, o object, raw []byte) {
	blk.Kind = kindAudio
	a, ok := o.obj(keyInputAudio)
	if !ok {
		b.add(blk, raw)
		return
	}
	if f, ok := a.str(keyFormat); ok && len(f) > 0 && len("audio/")+len(f) <= maxMediaTypeLen {
		blk.MediaType = "audio/" + string(f)
	}
	if d, ok := a.str(keyData); ok {
		b.add(blk, d)
		return
	}
	b.add(blk, raw)
}

// filePart: the raw part, the media type from a data URL in file.file_data.
func (b *builder) filePart(blk Block, o object, raw []byte) {
	blk.Kind = kindFile
	if f, ok := o.obj(keyFile); ok {
		if d, ok := f.str(keyFileData); ok {
			blk.MediaType, _ = dataURLMediaType(d)
		}
	}
	b.add(blk, raw)
}

// dataURLMediaType reports whether s is a data URL ("data:", any case) and
// returns its media type: the header up to the first ';' or ',' ("" when
// there is none within maxMediaTypeLen bytes).
func dataURLMediaType(s []byte) (string, bool) {
	const scheme = "data:"
	if len(s) < len(scheme) || !strings.EqualFold(string(s[:len(scheme)]), scheme) {
		return "", false
	}
	head := s[len(scheme):]
	head = head[:min(len(head), maxMediaTypeLen+1)]
	end := bytes.IndexAny(head, ";,")
	if end < 0 {
		return "", true
	}
	return string(head[:end]), true
}

// toolCalls decomposes a message's tool calls at base/tool_calls/{k}.
func (b *builder) toolCalls(base, role string, v []byte) {
	if !isArray(v) {
		b.jsonBlock(base+"/tool_calls", v, true)
		return
	}
	walkArray(v, func(k int, c []byte) bool {
		b.toolCall(base+"/tool_calls/"+strconv.Itoa(k), role, c)
		return true
	})
}

// toolCall: the function's arguments — decoded when they are a JSON string,
// else as written; the whole call as written when it has no function object
// or the function no arguments.
func (b *builder) toolCall(addr, role string, raw []byte) {
	blk := Block{Address: addr, Kind: kindToolCall, Role: role}
	o, ok := parseObject(raw)
	if !ok {
		b.text(blk, raw)
		return
	}
	blk.ToolCallID = o.text(keyId)
	fn, ok := o.obj(keyFunction)
	if !ok {
		b.text(blk, raw)
		return
	}
	blk.Name = fn.text(keyName)
	args, ok := fn.get(keyArguments)
	if !ok {
		b.text(blk, raw)
		return
	}
	if s, ok := decodeString(args); ok {
		b.text(blk, s)
		return
	}
	b.text(blk, args)
}
