package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
)

// TestEventsReAuthEndsStreamOnRequiredNarrowing (Achse 02 C-2): the telemetry
// stream is never narrowed, so a server-admin key switched to
// scope_narrowing=required while its stream runs ends the stream at the next
// re-auth, as a revoked admin key does.
func TestEventsReAuthEndsStreamOnRequiredNarrowing(t *testing.T) {
	orig := sseWriteWindow
	sseWriteWindow = time.Second
	defer func() { sseWriteWindow = orig }()

	life, cancel := context.WithCancel(context.Background())
	defer cancel()
	fs := &fakeStatus{snap: statusResponse{AsOf: time.Unix(1, 0), Backends: []backends.BackendStatus{}}}
	// tick 5ms → re-auth fires at 12*5ms = 60ms.
	h := newTestHub(life, fs, eventsCfgStore(5*time.Millisecond, time.Second, 8))
	h.authenticate = func(context.Context, string, bool) (*auth.AuthResult, error) {
		return &auth.AuthResult{IsValid: true, IsAdmin: true, ScopeNarrowing: auth.ScopeNarrowingRequired}, nil
	}
	eh := &EventsHandler{hub: h}
	srv := httptest.NewServer(http.HandlerFunc(eh.HandleEvents))
	defer srv.Close()

	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body) // ends with the handler, or with ctx after 3 s
	if s := string(body); !strings.Contains(s, "event: error") || !strings.Contains(s, "session revoked") {
		t.Errorf("the stream of a key switched to required narrowing did not end with a revoke: %q", s)
	}
}
