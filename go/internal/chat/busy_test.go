package chat

// Busy failover on the chat stream walk (design/04 §4.4, wave F-W10): a ctx
// peer's busy answer before the first byte moves the turn on to the next
// row the busy rule keeps; with every peer busy the turn ends with the
// saturation event (retryable), not with an error of the row.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/failover"
	"github.com/GottZ/ctx/internal/llm"
)

func TestRunStreamGoesOnAfterABusyPeer(t *testing.T) {
	failover.SetPolicySource(nil)
	var mu sync.Mutex
	hits := map[string]int{}
	busy := map[string]bool{"a": true}
	mk := func(name string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			hits[name]++
			b := busy[name]
			mu.Unlock()
			if b {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprint(w, `{"error":{"type":"rate_limit_error","code":"server_busy","message":"The server is busy."}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, sseDelta("hi")+sseTail)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	a, b := mk("a"), mk("b")
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := interactiveStreamAdmission(t, d)
	ra, rb := streamBackend("a", a.URL), streamBackend("b", b.URL)
	ra.ProviderClass, ra.Locality, ra.Priority = backends.ProviderCtx, backends.LocalityLAN, 80
	rb.ProviderClass, rb.Locality, rb.Priority = backends.ProviderCtx, backends.LocalityLAN, 70
	e := streamEngine()
	run := func() streamOutcome {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return e.runStream(ctx, []backends.Backend{ra, rb},
			[]llm.ChatMsg{{Role: "user", Content: "hi"}}, false, false, 0, 1, "sess", "key-s", backends.SensPublic, adm, newEventSink())
	}
	if so := run(); !so.served || so.err != nil || so.backend.Name != "b" {
		t.Fatalf("served %v by %s, err %v — want b after the busy peer a", so.served, so.backend.Name, so.err)
	}
	mu.Lock()
	busy["b"] = true
	mu.Unlock()
	so := run()
	if so.served || !llm.IsAdmissionError(so.err) {
		t.Fatalf("every peer busy: served %v, err %v — want the peer-busy refusal (an admission error: the saturation event)", so.served, so.err)
	}
}
