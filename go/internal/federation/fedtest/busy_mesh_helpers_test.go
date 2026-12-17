// The production-near mode of the mesh for busy failover and loops (F-W10,
// F-W11): balanced instances, busy engines, header-stripping proxies.

package fedtest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/fedhop"
	"github.com/GottZ/ctx/internal/llm"
)

// defaultFirstWait is how long a balanced instance's first admission waits
// for a free unit when the request names no wait budget (Ctx-Max-Wait-Ms) —
// the stand-in of dispatch.external_max_wait, short for the tests.
const defaultFirstWait = 150 * time.Millisecond

// BalancedInstance adds an instance in the production-near mode: its chain
// comes from its Pool (Pool.Chain: equal rows form a group, busy hints and
// self-loop marks apply), every step is admitted through the dispatcher's
// group doors (llm.Admission AcquireWithAt/TryAcquireAt over its own
// dispatcher), every attempt is reported to the pool (llm.PoolReporter) and
// its answer observed (fedhop.Observe). Rows of such an instance all have
// priority 0 and model "m": they are one group.
func (m *Mesh) BalancedInstance(name string) *Instance {
	i := m.Instance(name)
	i.mu.Lock()
	i.balanced = true
	i.slots = map[string]int{}
	i.refusals = map[string]int{}
	i.mu.Unlock()
	return i
}

// Occupy makes the instance's engine busy: one slot on its origin, held by a
// lease until the returned release runs (t's cleanup runs it too).
func (i *Instance) Occupy(t *testing.T) func() {
	t.Helper()
	i.mu.RLock()
	eng := i.engine
	i.mu.RUnlock()
	if eng == nil {
		t.Fatalf("%s has no engine to occupy", i.Name)
	}
	i.SetSlots(t, eng.URL, 1)
	lease, _, err := i.disp.Acquire(context.Background(), dispatch.Request{Target: dispatch.Target{Origin: eng.URL}, Class: dispatch.ClassBackground, Role: role})
	if err != nil {
		t.Fatalf("occupy %s: %v", i.Name, err)
	}
	var once atomic.Bool
	release := func() {
		if once.CompareAndSwap(false, true) {
			lease.Release()
		}
	}
	t.Cleanup(release)
	return release
}

// SetSlots caps an origin of the instance's dispatcher at n slots.
func (i *Instance) SetSlots(t *testing.T, rawURL string, n int) {
	t.Helper()
	o, err := dispatch.NormalizeOrigin(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	i.mu.Lock()
	i.slots[o] = n
	p := dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{}}
	for origin, s := range i.slots {
		p.Targets[origin] = dispatch.TargetPolicy{Slots: s}
	}
	i.mu.Unlock()
	i.disp.UpdatePolicy(p)
}

// CtxRowVia appends a ctx row to the instance to that is reached over via
// (a proxy's URL; "" = to itself) with a consumer of kind at to's door.
func (i *Instance) CtxRowVia(to *Instance, transit bool, kind auth.ConsumerKind, via string) CtxRow {
	token := "row:" + i.Name + "->" + to.Name
	to.Consumer(token, kind, string(backends.SensCredentials))
	host := to.URL
	if via != "" {
		host = via
	}
	r := CtxRow{ID: "ctx:" + i.Name + "->" + to.Name, To: to}
	i.addRow(backends.Backend{ID: r.ID, Host: host, APIKey: token, ProviderClass: backends.ProviderCtx, Locality: backends.LocalityLAN}, transit)
	i.mu.Lock()
	i.ctxRows = append(i.ctxRows, r)
	i.mu.Unlock()
	return r
}

// rowsOf lists the instance's ctx rows as backends (host = what the row calls).
func (i *Instance) rowsOf() []backends.Backend {
	i.mu.RLock()
	defer i.mu.RUnlock()
	var out []backends.Backend
	for _, b := range i.rows {
		if b.ProviderClass == backends.ProviderCtx {
			out = append(out, b)
		}
	}
	return out
}

// StripProxy is an HTTP proxy in front of to that removes every Ctx-… and
// X-Ctx-… header in both directions — a gateway that forwards no unknown
// header (design/04 §5.1 L4).
func (m *Mesh) StripProxy(t *testing.T, to *Instance) (string, *atomic.Int64) {
	t.Helper()
	target, err := url.Parse(to.URL)
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.Transport = m.transport
	rp.ModifyResponse = func(resp *http.Response) error {
		stripCtx(resp.Header)
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		stripCtx(r.Header)
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &hits
}

func stripCtx(h http.Header) {
	for k := range h {
		if l := strings.ToLower(k); strings.HasPrefix(l, "ctx-") || strings.HasPrefix(l, "x-ctx-") {
			delete(h, k)
		}
	}
}

// stepAcquirer gives the mesh's walk the group doors (llm.StepAcquirer):
// the first admission of a request waits for a free unit of the group at
// most its wait budget (Ctx-Max-Wait-Ms, else defaultFirstWait) and is then
// refused as busy (errOverBudget) — the external class's wait budget, as a
// poll over the non-blocking door; every later one is the non-blocking door.
type stepAcquirer struct{ acquirer }

func (s stepAcquirer) adm() llm.Admission {
	return llm.Admission{Admitter: s.i.disp, Class: dispatch.ClassBackground}
}

func terms(timeoutOf func(*backends.Backend) time.Duration) func(*backends.Backend) (time.Duration, llm.AdmitOptions) {
	return func(b *backends.Backend) (time.Duration, llm.AdmitOptions) { return timeoutOf(b), llm.AdmitOptions{} }
}

func (s stepAcquirer) FirstAt(ctx context.Context, chain []backends.Backend, i int, r string, usable func(*backends.Backend) bool, timeoutOf func(*backends.Backend) time.Duration) (*dispatch.Lease, context.Context, error) {
	budget := defaultFirstWait
	if w, ok := fedhop.InboundFrom(ctx).Wait(); ok && w < budget {
		budget = w
	}
	deadline := time.Now().Add(budget)
	for {
		lease, runCtx, err := s.adm().TryAcquireAt(ctx, chain, i, r, usable, terms(timeoutOf))
		if err == nil || !errors.Is(err, dispatch.ErrWouldBlock) {
			return lease, runCtx, err
		}
		if time.Now().After(deadline) {
			return nil, nil, &llm.AdmissionError{Err: errOverBudget, Backend: chain[i].Name, Host: chain[i].Host}
		}
		select {
		case <-ctx.Done():
			return nil, nil, &llm.AdmissionError{Err: ctx.Err(), Backend: chain[i].Name, Host: chain[i].Host}
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func (s stepAcquirer) NextAt(ctx context.Context, chain []backends.Backend, i int, r string, usable func(*backends.Backend) bool, timeoutOf func(*backends.Backend) time.Duration) (*dispatch.Lease, context.Context, error) {
	return s.adm().TryAcquireAt(ctx, chain, i, r, usable, terms(timeoutOf))
}

// ownDoorRetryAfter is the Retry-After of a balanced instance's refusal at
// its own door (its wait budget ran out, or the non-blocking door found the
// group full) — a step of dispatch.external_retry_after_steps, the stand-in
// of the production dispatcher's value. 2 s, not the 5 s a busy answer
// without Retry-After holds a row out (backends busyHintDefault): a
// peer-busy refusal that carries 2 got it from the peers' answers over the
// wire, through the walk (Onward.BusyError) — not from this fixture.
const ownDoorRetryAfter = "2"

// setRetryAfter is the Retry-After of a balanced instance's busy answer:
// the walk's for a peer-busy refusal (the production value of
// Onward.BusyError, written like handler setRejectRetryAfter writes it),
// ownDoorRetryAfter for its own door.
func setRetryAfter(w http.ResponseWriter, err error) {
	var re *dispatch.RejectionError
	switch {
	case errors.Is(err, dispatch.ErrPeerBusy):
		if errors.As(err, &re) && re.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int((re.RetryAfter+time.Second-1)/time.Second)))
		}
	case errors.Is(err, errOverBudget), errors.Is(err, dispatch.ErrWouldBlock):
		w.Header().Set("Retry-After", ownDoorRetryAfter)
	}
}

// Kinds of a balanced instance's 429 (refusalKey).
const (
	refusalPeerBusy = "peer-busy"
	refusalOwnDoor  = "own-door"
)

// noteRefusal counts one 429 of the instance by kind and Retry-After.
func (i *Instance) noteRefusal(err error, retryAfter string) {
	kind := refusalOwnDoor
	if errors.Is(err, dispatch.ErrPeerBusy) {
		kind = refusalPeerBusy
	}
	i.mu.Lock()
	i.refusals[kind+"|"+retryAfter]++
	i.mu.Unlock()
}

// refusalCounts is the count of every 429 of the instances by kind and
// Retry-After ("peer-busy|2"; an empty Retry-After reads "peer-busy|").
func refusalCounts(is ...*Instance) map[string]int {
	out := map[string]int{}
	for _, i := range is {
		i.mu.RLock()
		for k, n := range i.refusals {
			out[k] += n
		}
		i.mu.RUnlock()
	}
	return out
}

// allLoop reports whether every wire attempt met a loop (and there was one).
func allLoop(attempts []llm.ChainAttempt) bool {
	for _, a := range attempts {
		if a.Class != backends.ClassLoop.String() {
			return false
		}
	}
	return len(attempts) > 0
}

// sendResult is the outcome of one client request.
type sendResult struct {
	status     int
	retryAfter string
	err        error
}

// SendCtx is Send with a deadline and the Retry-After of the answer.
func (m *Mesh) SendCtx(ctx context.Context, to *Instance, token string) sendResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to.URL+"/v1/chat/completions", strings.NewReader(string(requestBody)))
	if err != nil {
		return sendResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := m.client.Do(req)
	if err != nil {
		return sendResult{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	return sendResult{status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After")}
}
