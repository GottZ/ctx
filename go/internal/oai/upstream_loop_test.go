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
}
