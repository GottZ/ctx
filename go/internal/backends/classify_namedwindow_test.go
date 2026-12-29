package backends

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/GottZ/ctx/internal/httpx"
)

// streamErr stands in for llm.StreamError: an error event that names its
// over_window as it came.
type streamErr struct{ over json.RawMessage }

func (e *streamErr) Error() string                 { return "stream error event" }
func (e *streamErr) ProviderErrorType() string     { return "context_length_exceeded" }
func (e *streamErr) NamedWindow() json.RawMessage { return e.over }

// NamedWindow is ctx's word only (#732 point 5): read from a ctx row, from
// the body of an error status or a stream's error event, and only as a
// window a row can have; every other value, and every other provider
// class, names none.
func TestNamedWindow(t *testing.T) {
	body := func(over string) error {
		return fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400,
			Body: `{"error":{"message":"m","type":"invalid_request_error","param":null,"code":"context_length_exceeded","over_window":` + over + `}}`})
	}
	for _, c := range []struct {
		name     string
		err      error
		provider string
		want     int
	}{
		{"a window", body("4000"), ProviderCtx, 4000},
		{"the largest a row can have", body("2147483647"), ProviderCtx, 2147483647},
		{"one above it", body("2147483648"), ProviderCtx, 0},
		{"zero", body("0"), ProviderCtx, 0},
		{"negative", body("-4000"), ProviderCtx, 0},
		{"null", body("null"), ProviderCtx, 0},
		{"a string", body(`"4000"`), ProviderCtx, 0},
		{"a fraction", body("4000.5"), ProviderCtx, 0},
		{"an exponent", body("4e3"), ProviderCtx, 0},
		{"no member", fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400, Body: `{"error":{"code":"context_length_exceeded"}}`}), ProviderCtx, 0},
		{"no envelope", fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400, Body: "too long"}), ProviderCtx, 0},
		{"a llama.cpp row", body("4000"), ProviderLlamaCpp, 0},
		{"an openrouter row", body("4000"), ProviderOpenRouter, 0},
		{"the member last", fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400, Body: `{"error":{"message":"m","type":"t","param":null,"code":"context_length_exceeded","over_window":4000}}`}), ProviderCtx, 4000},
		{"other members before the error", fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400, Body: `{"id":{"a":[1,{"b":2}]},"error":{"over_window":4000}}`}), ProviderCtx, 4000},
		{"a body cut after the member", fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400, Body: `{"error":{"over_window":4000,"message":"a long relayed text cut at 1 Ki`}), ProviderCtx, 4000},
		{"a body cut inside the member", fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400, Body: `{"error":{"over_window":40`}), ProviderCtx, 0},
		{"a body cut before the member", fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400, Body: `{"error":{"message":"a long relayed text cut at 1 Ki`}), ProviderCtx, 0},
		{"an error that is no object", fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400, Body: `{"error":"too long","over_window":4000}`}), ProviderCtx, 0},
		{"a body that is no object", fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400, Body: `[{"error":{"over_window":4000}}]`}), ProviderCtx, 0},
		{"a stream's error event", &streamErr{over: json.RawMessage("4000")}, ProviderCtx, 4000},
		{"a stream's error event without one", &streamErr{}, ProviderCtx, 0},
		{"a stream's error event of a generic row", &streamErr{over: json.RawMessage("4000")}, ProviderGeneric, 0},
	} {
		if got := NamedWindow(c.err, c.provider); got != c.want {
			t.Errorf("%s (%s): %d, want %d", c.name, c.provider, got, c.want)
		}
	}
}
