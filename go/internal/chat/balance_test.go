package chat

// Equal-priority balance on the chat stream walk (balance.md): a turn does
// not queue behind a busy row while an equal row is free, and the backend
// event names the row that serves.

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
	"github.com/GottZ/ctx/internal/llm"
)

func TestRunStreamTakesTheFreeEqualRow(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	mk := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[name]++
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, sseDelta("hi")+sseTail)
		}))
	}
	a, b := mk("a"), mk("b")
	defer a.Close()
	defer b.Close()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	pol := dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{}}
	for _, u := range []string{a.URL, b.URL} {
		o, err := dispatch.NormalizeOrigin(u)
		if err != nil {
			t.Fatal(err)
		}
		pol.Targets[o] = dispatch.TargetPolicy{Slots: 1}
	}
	d.UpdatePolicy(pol)
	adm := interactiveStreamAdmission(t, d)

	// Row a's only slot is held.
	holder, _, err := d.Acquire(context.Background(), dispatch.Request{
		Target: dispatch.Target{Origin: a.URL}, Class: dispatch.ClassInteractive, Role: "chat",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()

	ra, rb := streamBackend("a", a.URL), streamBackend("b", b.URL)
	for _, r := range []*backends.Backend{&ra, &rb} {
		r.Priority = 80
		r.Route.Pooled = true // as Pool.Chain hands it out
	}
	e := streamEngine()
	sink := newEventSink()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	so := e.runStream(ctx, []backends.Backend{ra, rb},
		[]llm.ChatMsg{{Role: "user", Content: "hi"}}, false, false, 0, 1, "sess", "key-s", backends.SensPublic, adm, sink)
	if !so.served || so.err != nil {
		t.Fatalf("turn waited on the busy row while its equal peer was free: served %v err %v", so.served, so.err)
	}
	mu.Lock()
	defer mu.Unlock()
	if so.backend.Name != "b" || hits["b"] != 1 || hits["a"] != 0 {
		t.Fatalf("served by %s, hits %v", so.backend.Name, hits)
	}
	if ev := sink.last("backend"); ev == nil || ev["backend"] != "b" || ev["fallback"] != false {
		t.Fatalf("backend event = %v, want b without fallback", ev)
	}
}
