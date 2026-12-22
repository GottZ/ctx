package httpx

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestErrorText: what a reader of an error body gets is the server's own
// words, per shape a server answers in, never the input it repeats. "echo"
// stands where a client's text would.
func TestErrorText(t *testing.T) {
	for _, c := range []struct{ name, body, want string }{
		{"openai", `{"error":{"message":"too long","type":"invalid_request_error","param":"echo","code":"context_length_exceeded"}}`,
			"too long\ninvalid_request_error\ncontext_length_exceeded"},
		{"flat", `{"object":"error","message":"too long","type":"BadRequestError","param":null,"code":400}`, "too long\nBadRequestError"},
		{"error string", `{"error":"too long"}`, "too long"},
		{"detail string", `{"detail":"too long"}`, "too long"},
		{"list of errors", `[{"error":{"code":400,"message":"too long","status":"INVALID_ARGUMENT"}}]`, "too long"},
		{"plain text", "  too long\n", "too long"},
		{"html", "<html>too long</html>", "<html>too long</html>"},
		{"empty", "", ""},
		{"empty object", "{}", ""},
		{"openai names the parameter", `{"error":{"message":"Invalid 'input': too long","type":"invalid_request_error","param":null,"code":null}}`,
			"Invalid 'input': too long\ninvalid_request_error"},
		{"other members of a server", `{"Message":"a","OriginalMessage":"b","error_message":"c","error_msg":"d","details":[{"message":"e"}],"errors":[{"message":"f"}],"error":{"metadata":{"previous_errors":[{"message":"g"}]}}}`,
			"a\nb\nc\nd\ne\nf\ng"},
		{"text in brackets", "[worker 3] too long", "[worker 3] too long"},
		{"text behind a number in brackets", "[400] too long", "[400] too long"},
		{"text in brackets in a member", `{"detail":"[worker 3] too long"}`, "[worker 3] too long"},
		{"text behind a json value", `{"code":400} too long`, `{"code":400} too long`},
		{"plain python list", `[{'msg': 'a', 'input': 'echo'}]`, "[{'msg': 'a'"},
		{"validation list", `{"detail":[{"type":"missing","loc":["body","echo"],"msg":"a","input":"echo"},{"msg":"b","input":{"message":"echo","error":["echo"]},"ctx":{"error":"echo"}}]}`,
			"missing\na\nb"},
		{"echo beside the error", `{"request":{"message":"echo"},"error":{"message":"a"},"prompt":"echo"}`, "a"},
		{"python dict in the message", `{"message":"1 validation error:\n  {'msg': 'a', 'input': 'echo'}"}`, "1 validation error:\n  {'msg': 'a'"},
		{"pydantic's own text", `{"message":"a [type=string_type, input_value='echo', input_type=str]"}`, "a [type=string_type,"},
		{"plain python dict", `{'error': 'a', 'input': 'echo'}`, "{'error': 'a'"},
		{"json text in a member", `{"error":{"message":"a","metadata":{"raw":"{\"error\":{\"message\":\"b\"},\"input\":\"echo\"}","provider_name":"echo"}}}`, "a\nb"},
		{"json text cut in a member", `{"error":{"metadata":{"raw":"{\"message\":\"b"}}}`, "b"},
		{"escaped json in prose", `{"message":"upstream: {\"msg\":\"a\",\"input\":\"echo\"}"}`, `upstream: {"msg":"a"`},
		{"cut in the echo", `{"detail":[{"msg":"a","input":{"text":"echo`, "a"},
		{"cut in a server's string", `{"error":{"code":400,"message":"too lo`, "too lo"},
		{"cut in a key", `{"error":{"message":"a","inp`, "a"},
		{"cut before a value", `{"error":{"message":`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := strings.TrimSpace((&StatusError{Code: 400, Body: c.body}).ErrorText()); got != c.want {
				t.Errorf("ErrorText = %q, want %q", got, c.want)
			}
		})
	}
}

// TestErrorTextOfACutBody cuts one body at every byte, as the read limit of
// the wire clients may: the text is always a prefix of the uncut one (an
// escape or a rune split by the cut included) and never holds the echo.
func TestErrorTextOfACutBody(t *testing.T) {
	message := "zu lang – „\"x\"“ \U0001f600 \t over the window"
	doc, err := json.Marshal(map[string]any{"error": map[string]any{"message": message, "zinput": "echo"}, "zz": "echo"})
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{string(doc), strings.ReplaceAll(string(doc), "\U0001f600", `\ud83d\ude00`)} {
		if got := errorText(body); got != message {
			t.Fatalf("uncut: %q, want %q", got, message)
		}
		start := strings.Index(body, message[:4])
		for n := start; n <= len(body); n++ {
			got := errorText(body[:n])
			if strings.Contains(got, "echo") || !strings.HasPrefix(message, strings.TrimRight(strings.TrimRight(got, "\ufffd"), " ")) {
				t.Fatalf("cut at %d (%q): %q is no prefix of %q", n, body[max(0, n-12):n], got, message)
			}
			if n >= start+4 && got == "" {
				t.Fatalf("cut at %d: nothing of %q", n, body[start:n])
			}
		}
	}
}
