package recblocks

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// The decomposition walks a body that json.Valid accepted with the small
// scanner below instead of decoding it into a generic tree: a member's or
// an element's value is a sub-slice of the decomposition's own copy of the
// body (zero copies, its raw bytes exactly as written), and nothing recurses
// — a container's end is found with a depth count, so no nesting reaches the
// stack. Nothing lists a container either: an array's elements and an
// object's members are met one by one (walkArray, walkObject), and an object
// keeps only the members the walk can ask for (key), so a body of millions
// of tiny pieces costs time, never a list of its size (issue #574;
// TestSplitHoldsNoListOfItsPieces). The scanner trusts the validation (it is
// never handed anything else) and is bounds-safe regardless: on malformed
// bytes it stops at the end instead of panicking.

// key is a member name the walk asks an object for.
type key uint8

const (
	keyArguments key = iota
	keyChoices
	keyContent
	keyData
	keyDelta
	keyDocuments
	keyError
	keyFile
	keyFileData
	keyFormat
	keyFunction
	keyFunctionCall
	keyId
	keyImageUrl
	keyIndex
	keyInput
	keyInputAudio
	keyMessage
	keyMessages
	keyName
	keyQuery
	keyReasoning
	keyReasoningContent
	keyRefusal
	keyResults
	keyRole
	keyText
	keyToolCallId
	keyToolCalls
	keyTools
	keyType
	keyUrl
)

// keyNames are the keys as a body writes them; parseObject drops every
// member of another name.
var keyNames = map[string]key{
	"arguments":         keyArguments,
	"choices":           keyChoices,
	"content":           keyContent,
	"data":              keyData,
	"delta":             keyDelta,
	"documents":         keyDocuments,
	"error":             keyError,
	"file":              keyFile,
	"file_data":         keyFileData,
	"format":            keyFormat,
	"function":          keyFunction,
	"function_call":     keyFunctionCall,
	"id":                keyId,
	"image_url":         keyImageUrl,
	"index":             keyIndex,
	"input":             keyInput,
	"input_audio":       keyInputAudio,
	"message":           keyMessage,
	"messages":          keyMessages,
	"name":              keyName,
	"query":             keyQuery,
	"reasoning":         keyReasoning,
	"reasoning_content": keyReasoningContent,
	"refusal":           keyRefusal,
	"results":           keyResults,
	"role":              keyRole,
	"text":              keyText,
	"tool_call_id":      keyToolCallId,
	"tool_calls":        keyToolCalls,
	"tools":             keyTools,
	"type":              keyType,
	"url":               keyUrl,
}

// member is one member of a JSON object the walk can ask for.
type member struct {
	key key
	val []byte // the value as written
}

// object is a JSON object's members under a key — each once, the last
// occurrence when the object names it twice (as encoding/json reads it).
type object []member

// get returns the value of k.
func (o object) get(k key) ([]byte, bool) {
	for i := range o {
		if o[i].key == k {
			return o[i].val, true
		}
	}
	return nil, false
}

// str returns the decoded string value of k; ok=false when the key is
// absent or its value is not a string.
func (o object) str(k key) ([]byte, bool) {
	v, ok := o.get(k)
	if !ok {
		return nil, false
	}
	return decodeString(v)
}

// text is str as a Go string, "" when absent or not a string.
func (o object) text(k key) string {
	s, _ := o.str(k)
	return string(s)
}

// obj returns the object value of k; ok=false when the key is absent or
// its value is not an object.
func (o object) obj(k key) (object, bool) {
	v, ok := o.get(k)
	if !ok {
		return nil, false
	}
	return parseObject(v)
}

func isWS(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func skipWS(b []byte, i int) int {
	for i < len(b) && isWS(b[i]) {
		i++
	}
	return i
}

// trimWS is b without leading and trailing JSON whitespace.
func trimWS(b []byte) []byte {
	i, j := skipWS(b, 0), len(b)
	for j > i && isWS(b[j-1]) {
		j--
	}
	return b[i:j:j]
}

// stringEnd is the index after the closing quote of the string that starts
// at b[i].
func stringEnd(b []byte, i int) int {
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(b)
}

// containerEnd is the index after the object or array that starts at b[i].
func containerEnd(b []byte, i int) int {
	depth := 0
	for j := i; j < len(b); j++ {
		switch b[j] {
		case '"':
			j = stringEnd(b, j) - 1
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return j + 1
			}
		}
	}
	return len(b)
}

// valueEnd is the index after the value that starts at b[i].
func valueEnd(b []byte, i int) int {
	if i >= len(b) {
		return len(b)
	}
	switch b[i] {
	case '"':
		return stringEnd(b, i)
	case '{', '[':
		return containerEnd(b, i)
	}
	j := i
	for j < len(b) && b[j] != ',' && b[j] != '}' && b[j] != ']' && b[j] != ':' && !isWS(b[j]) {
		j++
	}
	return j
}

// span is a piece of a body by its position (a stored body is far under
// 4 GiB: bytea ends at 1).
type span struct{ from, to uint32 }

func (s span) of(b []byte) []byte { return b[s.from:s.to:s.to] }

// walkObject calls fn for every member of v in document order, where its key
// (with the quotes) and its value stand in v; false when v is not an object.
func walkObject(v []byte, fn func(rawKey, val span)) bool {
	if len(v) == 0 || v[0] != '{' {
		return false
	}
	i := skipWS(v, 1)
	for i < len(v) && v[i] == '"' {
		ke := stringEnd(v, i)
		rawKey := span{uint32(i), uint32(ke)} //nolint:gosec // G115: positions in a body, see span
		i = skipWS(v, ke)
		if i < len(v) && v[i] == ':' {
			i = skipWS(v, i+1)
		}
		ve := valueEnd(v, i)
		fn(rawKey, span{uint32(i), uint32(ve)}) //nolint:gosec // G115: as above
		i = skipWS(v, ve)
		if i < len(v) && v[i] == ',' {
			i = skipWS(v, i+1)
		}
	}
	return true
}

// parseObject returns the members of v under a key; ok=false when v is not
// an object.
func parseObject(v []byte) (object, bool) {
	var o object
	ok := walkObject(v, func(rawKey, value span) {
		name, _ := decodeString(rawKey.of(v))
		k, known := keyNames[string(name)]
		if !known {
			return
		}
		val := value.of(v)
		for i := range o {
			if o[i].key == k {
				o[i].val = val
				return
			}
		}
		o = append(o, member{key: k, val: val})
	})
	return o, ok
}

// isArray reports whether v is an array.
func isArray(v []byte) bool { return len(v) > 0 && v[0] == '[' }

// walkArray calls fn for every element of v in order, with its position and
// its value as written, until fn returns false; nothing when v is not an
// array.
func walkArray(v []byte, fn func(i int, e []byte) bool) {
	if !isArray(v) {
		return
	}
	i := skipWS(v, 1)
	for n := 0; i < len(v) && v[i] != ']'; n++ {
		ve := valueEnd(v, i)
		if ve <= i || !fn(n, v[i:ve:ve]) {
			return
		}
		i = skipWS(v, ve)
		if i < len(v) && v[i] == ',' {
			i = skipWS(v, i+1)
		}
	}
}

// decodeString returns the string v encodes; ok=false when v is not a
// string. Without an escape it is the bytes between the quotes (a sub-slice
// of v: the body is valid UTF-8 and json.Valid rejects control bytes in a
// string, so encoding/json would yield exactly these bytes); with one, what
// encoding/json decodes.
func decodeString(v []byte) ([]byte, bool) {
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return nil, false
	}
	inner := v[1 : len(v)-1 : len(v)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		return inner, true
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return nil, false
	}
	return []byte(s), true
}

func isNull(v []byte) bool { return string(v) == "null" }

func isNumber(v []byte) bool { return len(v) > 0 && (v[0] == '-' || v[0] >= '0' && v[0] <= '9') }

// allNumbers reports whether every element of the array v is a number (true
// for none).
func allNumbers(v []byte) bool {
	all := true
	walkArray(v, func(_ int, e []byte) bool {
		all = isNumber(e)
		return all
	})
	return all
}

// plainIndex reads v as a choice's or a tool call's "index": a JSON number
// written as a non-negative integer that fits 31 bits; ok=false for anything
// else (a fraction, an exponent, a sign, a string).
func plainIndex(v []byte) (int, bool) {
	n, err := strconv.ParseUint(string(v), 10, 31)
	if err != nil {
		return 0, false
	}
	return int(n), true
}
