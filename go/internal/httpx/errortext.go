package httpx

import (
	"encoding/json"
	"regexp"
	"strings"
)

// errorTextKeys are the members of an error body a server writes its own
// words into: OpenAI's envelope and the flat form of vLLM and SGLang (error,
// message, type, code), llama.cpp's type, Ollama's error string, FastAPI's
// detail (a string, or a list whose entries carry msg), a list of errors, and
// the relayed answer of a provider (OpenRouter's error.metadata.raw). Every
// other member is not the server's word: input is the client's own text
// repeated.
var errorTextKeys = map[string]bool{
	"error": true, "errors": true, "message": true, "type": true, "code": true,
	"detail": true, "msg": true, "metadata": true, "raw": true,
}

// echoedInput is where a text starts to repeat the client's input: the entry
// of a validation error printed as a Python dict (SGLang and vLLM put the
// list of them into message) or as JSON, and pydantic's own rendering.
var echoedInput = regexp.MustCompile(`["']input\\*["']\s*:|\binput_value=`)

// ErrorText is what the server itself wrote into the answer, for a reader
// that looks for its wording: the strings of the members in errorTextKeys, a
// member's JSON text read the same way, each up to the point where it repeats
// the client's input. A body that is no JSON counts as one text. Body is cut
// to what the wire clients read of it, so a JSON body may end anywhere: what
// stands before the cut counts, a cut string included.
func (e *StatusError) ErrorText() string { return errorText(e.Body) }

func errorText(body string) string {
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "{") || strings.HasPrefix(body, "[") {
		w := errorWalk{src: body, dec: json.NewDecoder(strings.NewReader(body))}
		w.value(true)
		if w.json {
			return strings.Join(w.texts, "\n")
		}
	}
	if at := echoedInput.FindStringIndex(body); at != nil {
		body = body[:at[0]]
	}
	return body
}

// errorWalk reads one JSON value token by token and collects the server's
// texts. json turns true with the first token inside the outer value: a text
// that only starts like JSON (a Python dict) never gets there.
type errorWalk struct {
	src   string
	dec   *json.Decoder
	texts []string
	json  bool
}

// value reads the next value; own says it stands under the server's members.
// false ends the walk: the body is cut or malformed there.
func (w *errorWalk) value(own bool) bool {
	t, err := w.dec.Token()
	if err != nil {
		if own {
			w.cutString()
		}
		return false
	}
	switch t := t.(type) {
	case string:
		w.json = true
		if own {
			w.texts = append(w.texts, errorText(t))
		}
	case json.Delim:
		for w.dec.More() {
			member := own
			if t == '{' {
				key, err := w.dec.Token()
				if err != nil {
					return false
				}
				name, _ := key.(string)
				member = own && errorTextKeys[name]
			}
			w.json = true
			if !w.value(member) {
				return false
			}
		}
		if _, err := w.dec.Token(); err != nil {
			return false
		}
	}
	return true
}

// cutString collects the string the body ends in the middle of.
func (w *errorWalk) cutString() {
	rest, ok := strings.CutPrefix(strings.TrimLeft(w.src[w.dec.InputOffset():], " \t\r\n:,"), `"`)
	if !ok {
		return
	}
	// The cut may split an escape; the longest one is \uXXXX.
	for n := 0; n < len(`\uXXXX`) && n <= len(rest); n++ {
		var s string
		if json.Unmarshal([]byte(`"`+rest[:len(rest)-n]+`"`), &s) == nil {
			w.texts = append(w.texts, errorText(s))
			return
		}
	}
}
