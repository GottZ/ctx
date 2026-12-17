package chat

// Busy failover on the chat stream walk (design/04 §4.4, wave F-W10): a ctx
// peer's busy answer before the first byte moves the turn on to the next
// row the busy rule keeps; with every peer busy the turn ends with the
// saturation event (retryable), not with an error of the row.

import (
	"context"
	"errors"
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

// The chat walk hands a busy answer to the pool like every other walker: the
// row carries the busy hint for its Retry-After, so the turns after it go to
// the equal row that is free and the busy peer gets no new load until the
// hint has run out (the review of F-W10, finding 1: 8 of 20 turns hit the
// busy peer, busy_remaining_s stayed 0).
func TestRunStreamBusyPeerHintsThePool(t *testing.T) {
	failover.SetPolicySource(nil)
	var mu sync.Mutex
	hits := map[string]int{}
	mk := func(name string, busy bool) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			hits[name]++
			mu.Unlock()
			if busy {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "30")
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
	peerSrv, ownSrv := mk("peer", true), mk("own", false)
	peer, own := streamBackend("peer", peerSrv.URL), streamBackend("own", ownSrv.URL)
	peer.ID, peer.ProviderClass, peer.Locality, peer.Priority, peer.Scope = "peer", backends.ProviderCtx, backends.LocalityLAN, 80, backends.GlobalScope
	own.ID, own.ProviderClass, own.Locality, own.Priority, own.Scope = "own", backends.ProviderLlamaCpp, backends.LocalityLocal, 80, backends.GlobalScope
	pool := backends.NewPool(nil, nil)
	pool.SeedSnapshotForTest([]backends.Backend{peer, own})
	provider := NewPoolProvider(pool, nil)

	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := interactiveStreamAdmission(t, d)
	e := streamEngine()
	e.provider = provider

	const turns = 20
	for k := range turns {
		chain, err := provider.ChatChain(context.Background(), backends.SensPublic, "")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		so := e.runStream(ctx, chain, []llm.ChatMsg{{Role: "user", Content: "hi"}}, false, false, 0, 1,
			fmt.Sprintf("sess-%d", k), "key-s", backends.SensPublic, adm, newEventSink())
		cancel()
		if !so.served || so.err != nil {
			t.Fatalf("turn %d: served %v err %v — want the free equal row", k, so.served, so.err)
		}
	}
	mu.Lock()
	peerHits := hits["peer"]
	mu.Unlock()
	busyLeft := 0
	for _, s := range pool.Status() {
		if s.Name == "peer" {
			busyLeft = s.BusyRemaining
		}
	}
	if peerHits > 1 || busyLeft <= 0 {
		t.Fatalf("busy peer: %d hits in %d turns, busy_remaining_s %d — want at most the one hit that found it busy, and the hint set", peerHits, turns, busyLeft)
	}
}

// A turn whose walk met a busy peer and has no row left ends with the
// saturation event — the peer-busy refusal, retryable —, also when another
// row failed before it (the second review of F-W10, N1: the turn ended with
// the busy answer as a row error, "busy", not retryable, naming the row).
func TestRunStreamBusyAfterAGatewayFailureIsTheRefusal(t *testing.T) {
	failover.SetPolicySource(nil)
	mk := func(status int, body string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	down := mk(http.StatusServiceUnavailable, `{"error":{"message":"upstream down"}}`)
	busy := mk(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","code":"server_busy","message":"The server is busy."}}`)
	ra, rb := streamBackend("a", down.URL), streamBackend("b", busy.URL)
	ra.ProviderClass, ra.Locality, ra.Priority = backends.ProviderCtx, backends.LocalityLAN, 80
	rb.ProviderClass, rb.Locality, rb.Priority = backends.ProviderCtx, backends.LocalityLAN, 70
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := interactiveStreamAdmission(t, d)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	so := streamEngine().runStream(ctx, []backends.Backend{ra, rb}, []llm.ChatMsg{{Role: "user", Content: "hi"}}, false, false, 0, 1,
		"sess", "key-s", backends.SensPublic, adm, newEventSink())
	if so.served || !llm.IsAdmissionError(so.err) || !errors.Is(so.err, dispatch.ErrPeerBusy) {
		t.Fatalf("a gateway failure, then a busy peer: served %v, err %v — want the peer-busy refusal (the saturation event)", so.served, so.err)
	}
}
