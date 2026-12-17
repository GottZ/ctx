package embedcache

// Busy failover and Retry-After on the embed walk (design/04 §4.4 AfterBusy
// and "Embed-Walk", wave F-W10).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/failover"
)

// answerServer answers every embed request with status, body and a
// Retry-After header (0 = none); 200 is an embedding.
func answerServer(t *testing.T, status int, body string, retryAfter string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if status == http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{fakeRawVector()}})
			return
		}
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

const busyBody = `{"error":{"type":"rate_limit_error","code":"server_busy","message":"The server is busy."}}`

// A busy ctx peer: the walk goes on to the next peer and is served; the
// busy answer reaches the pool as the busy hint, never as a failure.
func TestEmbedChainGoesOnAfterABusyPeer(t *testing.T) {
	failover.SetPolicySource(nil)
	busySrv, busyHits := answerServer(t, http.StatusTooManyRequests, busyBody, "3")
	okSrv, okHits := answerServer(t, http.StatusOK, "", "")
	a := peerRow("peer-a", busySrv.URL, 50)
	a.ProviderClass, a.Locality = backends.ProviderCtx, backends.LocalityLAN
	b := peerRow("peer-b", okSrv.URL, 40)
	b.ProviderClass, b.Locality = backends.ProviderCtx, backends.LocalityLAN
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
	var mu sync.Mutex
	reports := map[string]backends.ErrClass{}
	var busyRA time.Duration
	report := func(id string, c backends.ErrClass, ra time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		reports[id] = c
		if c == backends.ClassBusy {
			busyRA = ra
		}
	}
	_, served, _, _, err := EmbedChain(context.Background(), nil, []backends.Backend{a, b}, "embed", "text", embed.PrefixDocument, report, adm)
	if err != nil || served == nil || served.Name != "peer-b" {
		t.Fatalf("served %v, err %v — want peer-b after the busy peer-a", served, err)
	}
	if busyHits.Load() != 1 || okHits.Load() != 1 {
		t.Fatalf("hits busy %d ok %d, want 1 and 1", busyHits.Load(), okHits.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if reports["peer-a-id"] != backends.ClassBusy || busyRA != 3*time.Second {
		t.Fatalf("peer-a reported %s with Retry-After %v, want the busy hint for 3s", reports["peer-a-id"], busyRA)
	}
}

// Every peer busy: the peer-busy refusal; the own engine of a lower
// priority is not tried by background work.
func TestEmbedChainRefusesWhenEveryPeerIsBusy(t *testing.T) {
	failover.SetPolicySource(func() failover.Policy { return failover.PolicyAny })
	t.Cleanup(func() { failover.SetPolicySource(nil) })
	busySrv, _ := answerServer(t, http.StatusTooManyRequests, busyBody, "5")
	ownSrv, ownHits := answerServer(t, http.StatusOK, "", "")
	a := peerRow("peer", busySrv.URL, 50)
	a.ProviderClass, a.Locality = backends.ProviderCtx, backends.LocalityLAN
	own := peerRow("own", ownSrv.URL, 40)
	own.ProviderClass, own.Locality = backends.ProviderLlamaCpp, backends.LocalityLocal
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
	_, _, _, wired, err := EmbedChain(context.Background(), nil, []backends.Backend{a, own}, "embed", "text", embed.PrefixDocument, nil, adm)
	var re *dispatch.RejectionError
	if !errors.Is(err, dispatch.ErrPeerBusy) || !errors.As(err, &re) || re.RetryAfter != 5*time.Second || !wired {
		t.Fatalf("err %v (wired %v): want the peer-busy refusal with Retry-After 5s after a wire attempt", err, wired)
	}
	if ownHits.Load() != 0 {
		t.Fatal("background work went on to the own engine after a busy peer")
	}
}

// A 429 with Retry-After cools the row for the Retry-After, not a flat 60 s
// (design/04 §4.4 "Embed-Walk": report(…, retryAfterOf(err))).
func TestEmbedChainReportsTheRetryAfterOfA429(t *testing.T) {
	limited, _ := answerServer(t, http.StatusTooManyRequests, `{"error":"slow down"}`, "7")
	okSrv, _ := answerServer(t, http.StatusOK, "", "")
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
	var got time.Duration
	report := func(_ string, c backends.ErrClass, ra time.Duration) {
		if c == backends.ClassRateLimit {
			got = ra
		}
	}
	chain := []backends.Backend{embedBackend("limited", limited.URL), embedBackend("ok", okSrv.URL)}
	if _, _, _, _, err := EmbedChain(context.Background(), nil, chain, "embed", "text", embed.PrefixDocument, report, adm); err != nil {
		t.Fatal(err)
	}
	if got != 7*time.Second {
		t.Fatalf("rate-limit report carried Retry-After %v, want 7s", got)
	}
}
