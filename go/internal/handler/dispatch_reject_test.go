package handler

// MW8 (D3-W4, DECISIONS amendment B1): unit gates for the rejection → 429
// mapping logic shared by the query/embed/synthesis/daily sites — the
// Retry-After header (B1 estimate), the B6-generic body (no target/depth leak,
// C2 negative probe), host extraction from both AdmissionError forms, and the
// IsRejection routing that keeps NON-rejection errors on their 500/503 path.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/llm"
)

// hintAdmitter is a fake Admitter that ALSO implements dispatch.RetryHinter,
// echoing a fixed estimate for a known origin (0 for anything else).
type hintAdmitter struct {
	origin string
	hint   time.Duration
}

func (a hintAdmitter) Acquire(context.Context, dispatch.Request) (*dispatch.Lease, context.Context, error) {
	return nil, nil, dispatch.ErrTargetSaturated
}

func (a hintAdmitter) RetryAfterHint(origin string, _ dispatch.Class) time.Duration {
	if origin == a.origin {
		return a.hint
	}
	return 0
}

// plainAdmitter implements ONLY Admitter — no RetryHinter (the shape of a test
// fake or a non-dispatcher admitter): the header must be omitted, never faked.
type plainAdmitter struct{}

func (plainAdmitter) Acquire(context.Context, dispatch.Request) (*dispatch.Lease, context.Context, error) {
	return nil, nil, dispatch.ErrTargetSaturated
}

func TestSetRejectRetryAfterWithHinter(t *testing.T) {
	adm := hintAdmitter{origin: "http://gpu:8089", hint: 12 * time.Second}
	err := &llm.AdmissionError{Err: dispatch.ErrTargetSaturated, Host: "http://gpu:8089"}
	rr := httptest.NewRecorder()
	setRejectRetryAfter(rr, adm, err, dispatch.ClassInteractive)
	if got := rr.Header().Get("Retry-After"); got != "12" {
		t.Fatalf("Retry-After = %q, want \"12\"", got)
	}
}

// The embed path rejects as an embedcache.AdmissionError (the mirror type) —
// admissionHost must read its Host too.
func TestSetRejectRetryAfterEmbedcacheError(t *testing.T) {
	adm := hintAdmitter{origin: "http://embed:8081", hint: 3 * time.Second}
	err := &embedcache.AdmissionError{Err: dispatch.ErrPrincipalSaturated, Host: "http://embed:8081"}
	rr := httptest.NewRecorder()
	setRejectRetryAfter(rr, adm, err, dispatch.ClassInteractive)
	if got := rr.Header().Get("Retry-After"); got != "3" {
		t.Fatalf("Retry-After = %q, want \"3\" (embedcache host extracted)", got)
	}
}

// classHinter records the class the mapping asks the estimator for.
type classHinter struct {
	hintAdmitter
	asked *[]dispatch.Class
}

func (a classHinter) RetryAfterHint(origin string, c dispatch.Class) time.Duration {
	*a.asked = append(*a.asked, c)
	return a.hintAdmitter.RetryAfterHint(origin, c)
}

// TestSetRejectRetryAfterClassParameter (A03-W8 (g), design/02 A03-3): the
// class is the caller's parameter — the in-house sites pass interactive (B1
// byte-identical: same estimate, same header), and the estimator is asked
// for exactly the class it was given, never a fixed one.
func TestSetRejectRetryAfterClassParameter(t *testing.T) {
	var asked []dispatch.Class
	adm := classHinter{hintAdmitter: hintAdmitter{origin: "http://gpu:8089", hint: 12 * time.Second}, asked: &asked}
	err := &llm.AdmissionError{Err: dispatch.ErrTargetSaturated, Host: "http://gpu:8089"}
	for _, c := range []dispatch.Class{dispatch.ClassInteractive, dispatch.ClassBackground} {
		rr := httptest.NewRecorder()
		setRejectRetryAfter(rr, adm, err, c)
		if got := rr.Header().Get("Retry-After"); got != "12" {
			t.Fatalf("class %v: Retry-After = %q, want \"12\"", c, got)
		}
	}
	if want := []dispatch.Class{dispatch.ClassInteractive, dispatch.ClassBackground}; !slices.Equal(asked, want) {
		t.Fatalf("estimator asked for %v, want %v (the caller's class, passed through)", asked, want)
	}
}

func TestSetRejectRetryAfterNoHinter(t *testing.T) {
	err := &llm.AdmissionError{Err: dispatch.ErrTargetSaturated, Host: "http://gpu:8089"}
	rr := httptest.NewRecorder()
	setRejectRetryAfter(rr, plainAdmitter{}, err, dispatch.ClassInteractive)
	if got := rr.Header().Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After = %q, want omitted (admitter is no RetryHinter)", got)
	}
}

func TestSetRejectRetryAfterUnknownHost(t *testing.T) {
	adm := hintAdmitter{origin: "http://gpu:8089", hint: 12 * time.Second}
	// Error carries a DIFFERENT host ⇒ hint 0 ⇒ header omitted.
	err := &llm.AdmissionError{Err: dispatch.ErrTargetSaturated, Host: "http://other:1234"}
	rr := httptest.NewRecorder()
	setRejectRetryAfter(rr, adm, err, dispatch.ClassInteractive)
	if got := rr.Header().Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After = %q, want omitted (unknown host, no fabricated value)", got)
	}
}

// TestAdmissionHostAcrossAliases is the guard for the ONE errors.As branch in
// admissionHost: llm.AdmissionError and embedcache.AdmissionError are type
// ALIASES of dispatch.AdmissionError (MW11), so the same host must come out no
// matter which spelling the raising package used — and a wrapped error must
// still be unwrapped. It goes red the moment one of the aliases becomes a
// distinct type again: the branch would then stop covering that family, which
// is exactly the condition under which a second branch would be needed.
func TestAdmissionHostAcrossAliases(t *testing.T) {
	const host = "http://gpu:8089"
	cases := []struct {
		name string
		err  error
	}{
		{"llm alias", &llm.AdmissionError{Err: dispatch.ErrTargetSaturated, Host: host}},
		{"embedcache alias", &embedcache.AdmissionError{Err: dispatch.ErrTargetSaturated, Host: host}},
		{"dispatch base type", &dispatch.AdmissionError{Err: dispatch.ErrTargetSaturated, Host: host}},
		{"wrapped llm alias", fmt.Errorf("llm: synthesize: %w", &llm.AdmissionError{Err: dispatch.ErrQueueFull, Host: host})},
	}
	for _, c := range cases {
		if got := admissionHost(c.err); got != host {
			t.Errorf("%s: admissionHost = %q, want %q (one branch covers every alias)", c.name, got, host)
		}
	}
	// A non-admission error carries no host: the caller must omit the header,
	// never fabricate one.
	if got := admissionHost(errors.New("boom: a real 500-class fault")); got != "" {
		t.Errorf("plain error: admissionHost = %q, want \"\"", got)
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want int
	}{
		{0, 0},
		{-5 * time.Second, 0},
		{time.Second, 1},
		{1500 * time.Millisecond, 2}, // ceil
		{12 * time.Second, 12},
		{30 * time.Second, 30},
		{500 * time.Millisecond, 1}, // sub-second rounds up to 1
	}
	for _, c := range cases {
		if got := retryAfterSeconds(c.in); got != c.want {
			t.Errorf("retryAfterSeconds(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

// TestRejectionBodyGeneric is the C2 negative probe: the 429 body carries the
// fixed B6 text and success:false — and NOTHING that identifies the target,
// depth, backend, or which Deckel-Staffel cap fired.
func TestRejectionBodyGeneric(t *testing.T) {
	raw, err := json.Marshal(rejectionBody())
	if err != nil {
		t.Fatal(err)
	}
	body := strings.ToLower(string(raw))
	if !strings.Contains(body, "\"success\":false") {
		t.Fatalf("body not a generic fail: %s", body)
	}
	if !strings.Contains(body, "server busy") {
		t.Fatalf("body missing the §3.3 generic text: %s", body)
	}
	for _, leak := range []string{"http", "gpu", "8089", "8081", "backend", "origin", "queue", "depth", "tenant", "principal", "saturat"} {
		if strings.Contains(body, leak) {
			t.Fatalf("body leaks topology signal %q: %s", leak, body)
		}
	}
}

// TestIsRejectionRouting pins the ONE check point: every Deckel-Staffel
// sentinel (wrapped in an AdmissionError, as it arrives at the handler) routes
// to the 429 branch; a non-rejection error (ctx cancel, would-block, the
// nil-admitter wiring error, a plain fault) does NOT — it stays on its
// 500/503 path (C1: capacity ≠ fault, and a real fault must not become a 429).
func TestIsRejectionRouting(t *testing.T) {
	rejections := []error{
		&llm.AdmissionError{Err: dispatch.ErrQueueFull},
		&llm.AdmissionError{Err: dispatch.ErrPrincipalSaturated},
		&llm.AdmissionError{Err: dispatch.ErrTenantSaturated},
		&llm.AdmissionError{Err: dispatch.ErrTargetSaturated},
		&embedcache.AdmissionError{Err: dispatch.ErrTargetSaturated},
		fmt.Errorf("llm: synthesize: %w", &llm.AdmissionError{Err: dispatch.ErrTenantSaturated}),
	}
	for i, e := range rejections {
		if !dispatch.IsRejection(e) {
			t.Errorf("rejection[%d] = %v: IsRejection = false, want true", i, e)
		}
	}
	notRejections := []error{
		context.Canceled,
		dispatch.ErrWouldBlock,
		&llm.AdmissionError{Err: fmt.Errorf("llm: chat call site without dispatch admitter (I-D1)")},
		errors.New("boom: a real 500-class fault"),
		fmt.Errorf("embedding failed: %w", context.DeadlineExceeded),
	}
	for i, e := range notRejections {
		if dispatch.IsRejection(e) {
			t.Errorf("non-rejection[%d] = %v: IsRejection = true, want false (stays 500/503)", i, e)
		}
	}
}

// F-W10: a walk every ctx peer refused as busy (backends.Onward.BusyError)
// answers with the refusal's Retry-After (the peers' smallest busy hint) —
// not this dispatcher's estimate for the peer's origin, which knows nothing
// of the peer's queue — and a refusal without one with no header at all.
func TestSetRejectRetryAfterPeerBusy(t *testing.T) {
	adm := hintAdmitter{origin: "http://peer:1", hint: 30 * time.Second}
	err := &llm.AdmissionError{Err: &dispatch.RejectionError{Err: dispatch.ErrPeerBusy, RetryAfter: 4 * time.Second}, Host: "http://peer:1"}
	if !dispatch.IsRejection(err) {
		t.Fatal("the peer-busy refusal is no rejection: the query path would answer 500")
	}
	rr := httptest.NewRecorder()
	setRejectRetryAfter(rr, adm, err, dispatch.ClassInteractive)
	if got := rr.Header().Get("Retry-After"); got != "4" {
		t.Fatalf("Retry-After = %q, want \"4\" (the peers' smallest)", got)
	}
	rr = httptest.NewRecorder()
	setRejectRetryAfter(rr, adm, &llm.AdmissionError{Err: &dispatch.RejectionError{Err: dispatch.ErrPeerBusy}, Host: "http://peer:1"}, dispatch.ClassInteractive)
	if got := rr.Header().Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After = %q, want none (no peer named one)", got)
	}
}
