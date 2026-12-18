package llm

import (
	"context"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/httpx"
)

// headerTap is an httpx.Tap that keeps the requests each attempt wrote.
type headerTap struct {
	mu   sync.Mutex
	sent [][]httpx.SentRequest
}

func (h *headerTap) Begin(context.Context, httpx.Wire, string, []byte) httpx.TapAttempt {
	return &headerAttempt{tap: h}
}

type headerAttempt struct{ tap *headerTap }

func (*headerAttempt) Failed(string)                       {}
func (*headerAttempt) Response(int, [][2]string) io.Writer { return nil }
func (*headerAttempt) Done(int64, bool)                    {}
func (a *headerAttempt) Sent(reqs []httpx.SentRequest) {
	a.tap.mu.Lock()
	a.tap.sent = append(a.tap.sent, reqs)
	a.tap.mu.Unlock()
}

// TestAnthropicWireHeadersReachTheTap (#697): the Messages API wire's
// request headers reach the call archive's tap as the backend received them
// — x-api-key with the key from api_key_ref, anthropic-version (the core
// pin over a row's extra_headers), the row's own header and Content-Type,
// and what net/http adds — every one with its value, nothing more.
func TestAnthropicWireHeadersReachTheTap(t *testing.T) {
	tap := &headerTap{}
	httpx.SetTap(tap)
	t.Cleanup(func() { httpx.SetTap(nil) })
	rec := newAnthropicRecorder(t, 200, anthropicRespOK, nil)
	b := anthropicTestBackend(rec.srv.URL)
	b.ExtraHeaders = map[string]string{"X-Title": "ctx", "anthropic-version": "1999-01-01"}
	if _, err := Chat(context.Background(), b, "sys prompt", "user prompt", Options{NumPredict: 5, NumCtx: 100000}, 5*time.Second); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	_, _, received := rec.recorded()
	u, _ := url.Parse(rec.srv.URL)
	tap.mu.Lock()
	defer tap.mu.Unlock()
	if len(tap.sent) != 1 || len(tap.sent[0]) != 1 {
		t.Fatalf("the tap got %d attempts, want one with one request", len(tap.sent))
	}
	s := tap.sent[0][0]
	if s.Method != "POST" || s.Target != "/v1/messages" {
		t.Errorf("%s %s, want POST /v1/messages", s.Method, s.Target)
	}
	got := map[string][]string{}
	for _, f := range s.Header {
		got[f[0]] = append(got[f[0]], f[1])
	}
	want := map[string][]string{"Host": {u.Host}}
	for k, vs := range received {
		want[k] = vs
	}
	if len(got) != len(want) {
		t.Errorf("the tap got %d names, the backend received %d:\n\t%v\n\t%v", len(got), len(want), got, want)
	}
	for k, vs := range want {
		if !slices.Equal(got[k], vs) {
			t.Errorf("%s = %q at the tap, %q received", k, got[k], vs)
		}
	}
	for k, v := range map[string]string{"X-Api-Key": "sk-ant-test", "Anthropic-Version": AnthropicVersion, "X-Title": "ctx", "Content-Type": "application/json"} {
		if strings.Join(got[k], ",") != v {
			t.Errorf("%s = %q at the tap, want %q", k, got[k], v)
		}
	}
}
