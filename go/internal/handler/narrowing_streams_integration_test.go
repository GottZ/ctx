//go:build integration

package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestW9SSERequiredNarrowingEndsStream (Achse 02 C-2): a project event stream
// is never narrowed (its route is outside the narrowing's list), so a key that
// is switched to scope_narrowing=required while its stream runs answers the
// stream's next re-auth like a revoked key — the stream ends instead of
// carrying the key's whole read set on.
func TestW9SSERequiredNarrowingEndsStream(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())

	old := projectSSEReauthOverride
	projectSSEReauthOverride = 80 * time.Millisecond
	defer func() { projectSSEReauthOverride = old }()

	_, scopeA := w9SSESeedProject(t, pool, "w9req")
	hub := events.NewProjectHub(ctx, pool, config.NewStore(&config.Config{}))
	cfg := w9SSEConfig()

	initial := &auth.AuthResult{IsValid: true, TenantID: "tn-1", ReadScopes: []string{scopeA}, ScopeNarrowing: auth.ScopeNarrowingOptional}
	required := *initial
	required.ScopeNarrowing = auth.ScopeNarrowingRequired
	fake := func(context.Context, string, bool) (*auth.AuthResult, error) { return &required, nil }
	srv := w9SSEServer(t, hub, pool, cfg, initial, fake)
	defer srv.Close()
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/project/events", nil)
	req.Header.Set("X-Context-Key", "deadbeef")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET events: %v", err)
	}
	ch := readSSE(ctx, resp)
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("stream closed without a 'session revoked' error event")
			}
			if ev.name == "error" && strings.Contains(ev.data, "revoked") {
				return
			}
		case <-deadline:
			t.Fatal("the stream of a key switched to required narrowing did not end within 3 s")
		}
	}
}
