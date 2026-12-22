package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

// errorTextKeys are the members of an error body a server writes its own
// words into, in lower case: OpenAI's envelope and the flat form of vLLM and
// SGLang (error, message, type, code), llama.cpp's type, Ollama's error
// string, FastAPI's detail (a string, or a list whose entries carry msg),
// gRPC gateways' details, a list of errors, AWS's Message and SageMaker's
// OriginalMessage, and what a relay passes on (OpenRouter's
// error.metadata.raw and previous_errors). Every other member is not the
// server's word: input is the client's own text repeated.
var errorTextKeys = map[string]bool{
	"error": true, "errors": true, "message": true, "msg": true, "type": true, "code": true,
	"detail": true, "details": true, "error_message": true, "error_msg": true, "originalmessage": true,
	"metadata": true, "raw": true, "previous_errors": true,
}

// echoedInput is where a text starts to repeat the client's input: the input
// member of a validation error printed as a Python dict (SGLang and vLLM put
// the list of them into message) or as JSON, and pydantic's own rendering. A
// member follows a brace or a comma: OpenAI's "Invalid 'input': maximum
// context length is 8192 tokens." names the parameter and repeats nothing.
var echoedInput = regexp.MustCompile(`[{,]\s*\\*["']input\\*["']\s*:|\binput_value=`)

// ErrorText is what the server itself wrote into the answer, for a reader
// that looks for its wording: the strings of the members in errorTextKeys, a
// member's JSON text read the same way, each up to the point where it repeats
// the input member of a validation error. A body that is no JSON counts as
// one text. Body is cut to what the wire clients read of it, so a JSON body
// may end anywhere: what stands before the cut counts, a cut string included.
func (e *StatusError) ErrorText() string { return errorText(e.Body) }

func errorText(body string) string {
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "{") || strings.HasPrefix(body, "[") {
		w := errorWalk{src: body, dec: json.NewDecoder(strings.NewReader(body))}
		_, err := w.value(true)
		if err == nil {
			_, err = w.dec.Token() // io.EOF behind the one value
		}
		// Any other end is a text that only starts like JSON: a Python dict,
		// "[worker 3] …".
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return strings.Join(w.texts, "\n")
		}
	}
	if at := echoedInput.FindStringIndex(body); at != nil {
		body = body[:at[0]]
	}
	return body
}

// errorWalk reads one JSON value token by token and collects the server's
// texts.
type errorWalk struct {
	src   string
	dec   *json.Decoder
	texts []string
}

// value reads the next value, or the brace that closes the one around it
// (closed); own says it stands under the server's members. The error is the
// decoder's: io.EOF or io.ErrUnexpectedEOF where the body was cut. (After a
// Decoder.More at the cut it is another one, so More is not asked.)
func (w *errorWalk) value(own bool) (closed bool, err error) {
	t, err := w.dec.Token()
	if err != nil {
		if own && errors.Is(err, io.ErrUnexpectedEOF) {
			w.cutString()
		}
		return false, err
	}
	switch t := t.(type) {
	case string:
		if own {
			w.texts = append(w.texts, errorText(t))
		}
	case json.Delim:
		if t == '}' || t == ']' {
			return true, nil
		}
		for {
			member := own
			if t == '{' {
				key, err := w.dec.Token()
				if err != nil || key == json.Delim('}') {
					return false, err
				}
				name, _ := key.(string)
				member = own && errorTextKeys[strings.ToLower(name)]
			}
			if closed, err := w.value(member); err != nil || closed {
				return false, err
			}
		}
	}
	return false, nil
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
