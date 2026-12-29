package embedcache

// EmbedBatchOn (embed-parallel, part B): one batched wire call under the
// units a batch round holds — one lease per text. The call never takes or
// releases a lease itself; it reports the row's health like an EmbedChain
// attempt, and a preempt or reap of ANY of its units stops the whole list
// with that abort class and without a health report.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
)

// listServer answers the OpenAI wire with one vector per input; hold, when
// set, blocks every request until the request's context ends.
func listServer(t *testing.T, status int, hold bool) (*httptest.Server, *[]int) {
	t.Helper()
	var mu sync.Mutex
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		sizes = append(sizes, len(req.Input))
		mu.Unlock()
		if hold {
			<-r.Context().Done()
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"index": i, "embedding": fakeRawVector()}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "usage": map[string]int{"prompt_tokens": 9}})
	}))
	t.Cleanup(srv.Close)
	return srv, &sizes
}

func listRow(url string) backends.Backend {
	return backends.Backend{
		ID: "row-id", Name: "row", Host: url, Protocol: backends.ProtocolOpenAI,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
	}
}

// heldUnits acquires n background leases on url's origin from a dispatcher
// with slots n.
func heldUnits(t *testing.T, url string, n int) ([]*dispatch.Lease, []context.Context, *dispatch.Dispatcher) {
	t.Helper()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	o, err := dispatch.NormalizeOrigin(url)
	if err != nil {
		t.Fatal(err)
	}
	d.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{o: {Slots: n}}})
	var ls []*dispatch.Lease
	var rcs []context.Context
	for range n {
		l, rc, err := d.TryAcquire(context.Background(), dispatch.Request{Target: dispatch.Target{Origin: url}, Class: dispatch.ClassBackground, Role: "embed"})
		if err != nil {
			t.Fatalf("unit: %v", err)
		}
		ls = append(ls, l)
		rcs = append(rcs, rc)
	}
	return ls, rcs, d
}

type reportLog struct {
	mu    sync.Mutex
	calls []backends.ErrClass
}

func (r *reportLog) fn(_ string, c backends.ErrClass, _ time.Duration) {
	r.mu.Lock()
	r.calls = append(r.calls, c)
	r.mu.Unlock()
}

func TestEmbedBatchOnOneListUnderItsUnits(t *testing.T) {
	srv, sizes := listServer(t, http.StatusOK, false)
	ls, rcs, d := heldUnits(t, srv.URL, 3)
	row := listRow(srv.URL)
	var rep reportLog
	vecs, att, err := EmbedBatchOn(context.Background(), &row, "embed", []string{"a", "b", "c"}, embed.PrefixDocument, rep.fn, ls, rcs)
	if err != nil || len(vecs) != 3 {
		t.Fatalf("EmbedBatchOn = %d vectors, %v; want 3, nil", len(vecs), err)
	}
	if len(*sizes) != 1 || (*sizes)[0] != 3 {
		t.Fatalf("wire calls %v, want ONE list of 3", *sizes)
	}
	if att.Backend != "row" || att.Class != "ok" || att.PromptTokens != 9 {
		t.Fatalf("attempt %+v, want row/ok/9 tokens", att)
	}
	if len(rep.calls) != 1 || rep.calls[0] != backends.ClassOK {
		t.Fatalf("reports %v, want one ok", rep.calls)
	}
	// The call holds the units, it does not end them: all three are still held.
	if held := heldOn(d, srv.URL); held != 3 {
		t.Fatalf("held units after the call = %d, want 3 (the round releases them)", held)
	}
	for _, l := range ls {
		l.Release()
	}
}

// A list refused for want of the row's key reports that class (issue #785):
// it starts the pool reload that may bring the key.
func TestEmbedBatchOnReportsAMissingKey(t *testing.T) {
	srv, _ := listServer(t, http.StatusUnauthorized, false)
	ls, rcs, _ := heldUnits(t, srv.URL, 1)
	defer ls[0].Release()
	row := listRow(srv.URL)
	row.APIKeyRef = "row-key"
	var rep reportLog
	_, att, err := EmbedBatchOn(context.Background(), &row, "embed", []string{"a"}, embed.PrefixDocument, rep.fn, ls, rcs)
	if err == nil || att.Class != "key_unresolved" || len(rep.calls) != 1 || rep.calls[0] != backends.ClassKeyUnresolved {
		t.Fatalf("attempt %+v, reports %v, err %v; want key_unresolved, reported once", att, rep.calls, err)
	}
}

func TestEmbedBatchOnFailedListReportsTheRow(t *testing.T) {
	srv, _ := listServer(t, http.StatusBadGateway, false)
	ls, rcs, _ := heldUnits(t, srv.URL, 2)
	defer func() {
		for _, l := range ls {
			l.Release()
		}
	}()
	row := listRow(srv.URL)
	var rep reportLog
	vecs, att, err := EmbedBatchOn(context.Background(), &row, "embed", []string{"a", "b"}, embed.PrefixDocument, rep.fn, ls, rcs)
	if err == nil || vecs != nil {
		t.Fatalf("EmbedBatchOn = %d vectors, %v; want the 502", len(vecs), err)
	}
	if att.Class != backends.ClassGateway.String() || len(rep.calls) != 1 || rep.calls[0] != backends.ClassGateway {
		t.Fatalf("attempt %+v, reports %v; want gateway, reported once", att, rep.calls)
	}
}

// A preempt of the SECOND unit stops the list: the text it carries runs on
// the engine as part of the one request, so the whole request gives way.
func TestEmbedBatchOnAbortOfOneUnitStopsTheList(t *testing.T) {
	srv, _ := listServer(t, http.StatusOK, true)
	ls, rcs, _ := heldUnits(t, srv.URL, 2)
	defer func() {
		for _, l := range ls {
			l.Release()
		}
	}()
	preempted, cancel := context.WithCancelCause(rcs[1])
	rcs[1] = preempted
	row := listRow(srv.URL)
	var rep reportLog
	time.AfterFunc(50*time.Millisecond, func() { cancel(dispatch.ErrPreempted) })
	done := make(chan struct{})
	var att WireAttempt
	var err error
	go func() {
		defer close(done)
		_, att, err = EmbedBatchOn(context.Background(), &row, "embed", []string{"a", "b"}, embed.PrefixDocument, rep.fn, ls, rcs)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the list ran on after one of its units was preempted")
	}
	if err == nil || att.Class != "preempted" || len(rep.calls) != 0 {
		t.Fatalf("attempt %+v, err %v, reports %v; want preempted, an error, no report", att, err, rep.calls)
	}
}

func heldOn(d *dispatch.Dispatcher, url string) int {
	o, _ := dispatch.NormalizeOrigin(url)
	for _, ts := range d.Snapshot().Targets {
		if ts.Origin == o {
			return ts.Held
		}
	}
	return 0
}
