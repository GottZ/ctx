package oai

import (
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/httpx"
)

// A walk whose every failed attempt was a loop answers 508 federation_loop
// (x-should-retry false): the request is circular wherever this instance can
// send it, so the instance before it passes this row by without a cooldown
// (ClassLoop) instead of cooling it for every caller (F-W10). Any other
// failure among them keeps the route's mapping by the last attempt.
func TestMapAttemptFailureAllLoops(t *testing.T) {
	peer := &backends.Backend{Name: "peer", ProviderClass: backends.ProviderCtx}
	loop := failedAttempt{b: peer, err: &httpx.StatusError{Code: 508, Body: `{"error":{"code":"federation_loop"}}`}}
	down := failedAttempt{b: &backends.Backend{Name: "own"}, err: &httpx.StatusError{Code: 503}}

	a := mapAttemptFailure(loop, []failedAttempt{loop, loop}, "loop", answerContext{})
	if a.code != CodeFederationLoop || a.shouldRetry {
		t.Fatalf("all loops: code %q, retry %v — want federation_loop, no retry", a.code, a.shouldRetry)
	}
	a = mapAttemptFailure(loop, []failedAttempt{down, loop}, "loop", answerContext{})
	if a.code != CodeUpstreamUnavailable {
		t.Fatalf("a gateway failure and a loop: code %q, want upstream_unavailable", a.code)
	}
	// A row that is no ctx row is a loop only by the federation code it
	// names: an instance behind a generic row.
	named := failedAttempt{b: &backends.Backend{Name: "generic"}, err: &httpx.StatusError{Code: 508, Body: `{"error":{"code":"federation_depth"}}`}}
	a = mapAttemptFailure(named, []failedAttempt{named}, "loop", answerContext{})
	if a.code != CodeFederationLoop || a.shouldRetry {
		t.Fatalf("a generic row naming federation_depth: code %q, retry %v — want federation_loop, no retry", a.code, a.shouldRetry)
	}
}

// A 508 of a row that is no ctx row and names no federation code (an engine,
// a proxy, LiteSpeed's "Resource Limit Is Reached") is an unknown 5xx as
// before F-W10: 503 upstream_unavailable with a retry, never 508.
func TestMapAttemptFailureForeign508(t *testing.T) {
	for _, pc := range []string{backends.ProviderLlamaCpp, backends.ProviderGeneric, backends.ProviderOpenRouter, ""} {
		f := failedAttempt{b: &backends.Backend{Name: "engine", ProviderClass: pc},
			err: &httpx.StatusError{Code: 508, Body: "<html>508 Resource Limit Is Reached</html>"}}
		a := mapAttemptFailure(f, []failedAttempt{f, f}, "engine", answerContext{})
		if a.code != CodeUpstreamUnavailable || !a.shouldRetry || a.class != backends.ClassGateway.String() {
			t.Errorf("%q: 508 without a federation code: code %q, retry %v, class %q — want upstream_unavailable, retry, gateway",
				pc, a.code, a.shouldRetry, a.class)
		}
	}
}
