package embedcache

// Equal-priority balance on the embed walk (balance.md): rows of the same
// priority and model share the load through the dispatcher's choice; a busy
// row does not hold a request while its peer is free; another model at the
// same priority is no peer.

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
)

func slotPolicy(t *testing.T, d *dispatch.Dispatcher, slots int, urls ...string) {
	t.Helper()
	p := dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{}}
	for _, u := range urls {
		o, err := dispatch.NormalizeOrigin(u)
		if err != nil {
			t.Fatal(err)
		}
		p.Targets[o] = dispatch.TargetPolicy{Slots: slots}
	}
	d.UpdatePolicy(p)
}

func peerRow(name, url string, prio int) backends.Backend {
	b := embedBackend(name, url)
	b.Priority = prio
	b.Route.Pooled = true // as Pool.Chain hands it out
	return b
}

// A busy peer does not hold the next request: it goes to the free one.
func TestEmbedChainSpreadsOverEqualRows(t *testing.T) {
	a := newEmbedServer(t, 0, http.StatusOK)
	b := newEmbedServer(t, 0, http.StatusOK)
	release := make(chan struct{})
	gate := func(input string) {
		if strings.Contains(input, "hold") {
			<-release
		}
	}
	a.gate, b.gate = gate, gate
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	slotPolicy(t, d, 1, a.srv.URL, b.srv.URL)
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
	chain := []backends.Backend{peerRow("a", a.srv.URL, 50), peerRow("b", b.srv.URL, 50)}

	first := make(chan error, 1)
	go func() {
		_, _, _, _, err := EmbedChain(context.Background(), nil, chain, "embed", "hold", embed.PrefixDocument, nil, adm)
		first <- err
	}()
	waitFor(t, "the first request on the wire", func() bool { return a.hits()+b.hits() == 1 })

	// The second must not wait behind the held one: it is served while the
	// first still holds its target.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	_, served, _, _, err := EmbedChain(ctx2, nil, chain, "embed", "free", embed.PrefixDocument, nil, adm)
	if err != nil {
		close(release)
		t.Fatalf("second request waited on the busy row while its peer was free: %v", err)
	}
	if a.hits() != 1 || b.hits() != 1 {
		t.Fatalf("hits a=%d b=%d, want one each (the second went to the free peer)", a.hits(), b.hits())
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if served == nil || (served.Name != "a" && served.Name != "b") {
		t.Fatalf("served = %v", served)
	}
	if chain[0].Name != "a" || chain[1].Name != "b" {
		t.Fatalf("the walk reordered the caller's chain: %s, %s", chain[0].Name, chain[1].Name)
	}
}

// Idle peers share sequential requests (rotation), so neither is a mere
// fallback.
func TestEmbedChainIdlePeersShare(t *testing.T) {
	a := newEmbedServer(t, 0, http.StatusOK)
	b := newEmbedServer(t, 0, http.StatusOK)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	slotPolicy(t, d, 2, a.srv.URL, b.srv.URL)
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
	chain := []backends.Backend{peerRow("a", a.srv.URL, 50), peerRow("b", b.srv.URL, 50)}
	for i := 0; i < 10; i++ {
		if _, _, _, _, err := EmbedChain(context.Background(), nil, chain, "embed", "x", embed.PrefixDocument, nil, adm); err != nil {
			t.Fatal(err)
		}
	}
	if a.hits() != 5 || b.hits() != 5 {
		t.Fatalf("hits a=%d b=%d, want 5/5", a.hits(), b.hits())
	}
}

// Rows of different priority, or of another model at the same priority,
// keep the fixed order: the head serves, the other is a fallback only.
func TestEmbedChainNoBalanceAcrossPriorityOrModel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		chain func(a, b string) []backends.Backend
	}{
		{"priority", func(a, b string) []backends.Backend {
			return []backends.Backend{peerRow("a", a, 50), peerRow("b", b, 40)}
		}},
		{"model", func(a, b string) []backends.Backend {
			rb := peerRow("b", b, 50)
			rb.ModelMap = map[string]backends.ModelSpec{"default": {Model: "other-embed"}}
			return []backends.Backend{peerRow("a", a, 50), rb}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newEmbedServer(t, 0, http.StatusOK)
			b := newEmbedServer(t, 0, http.StatusOK)
			d := dispatch.New(nil, dispatch.DefaultSettings())
			t.Cleanup(d.Close)
			slotPolicy(t, d, 2, a.srv.URL, b.srv.URL)
			adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
			chain := tc.chain(a.srv.URL, b.srv.URL)
			for i := 0; i < 6; i++ {
				if _, _, _, _, err := EmbedChain(context.Background(), nil, chain, "embed", "x", embed.PrefixDocument, nil, adm); err != nil {
					t.Fatal(err)
				}
			}
			if a.hits() != 6 || b.hits() != 0 {
				t.Fatalf("hits a=%d b=%d, want 6/0", a.hits(), b.hits())
			}
		})
	}
}

// A failing peer is still a fallback inside the walk: a transport failure
// on the chosen member goes on to the other member.
func TestEmbedChainFailsOverWithinTheGroup(t *testing.T) {
	good := newEmbedServer(t, 0, http.StatusOK)
	bad := newEmbedServer(t, 0, http.StatusServiceUnavailable)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	slotPolicy(t, d, 2, good.srv.URL, bad.srv.URL)
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
	chain := []backends.Backend{peerRow("bad", bad.srv.URL, 50), peerRow("good", good.srv.URL, 50)}
	for i := 0; i < 4; i++ {
		_, served, _, _, err := EmbedChain(context.Background(), nil, chain, "embed", "x", embed.PrefixDocument, nil, adm)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if served.Name != "good" {
			t.Fatalf("served by %s", served.Name)
		}
	}
	if good.hits() != 4 {
		t.Fatalf("good hits = %d, want 4", good.hits())
	}
}
