package backends

import (
	"testing"

	"github.com/GottZ/ctx/internal/httpx"
)

// A 508 is a loop (design/04 §4.4 ClassLoop, wave F-W10): the request ran in
// a circle or over the depth limit — the row is not sick. Any provider class,
// the status alone, a ctx peer's codes and a mid-stream event alike: next,
// no cooldown, no health report, no sit-out. Before, it was an unknown 5xx
// (gateway): 30 s cooldown of the row for every caller, and on /api and
// /mcp an authenticated caller could cause it on purpose (security.md
// "Federation loop guard").
func TestLoopAnswerIsNoFailureOfTheRow(t *testing.T) {
	for _, pc := range []string{ProviderGeneric, ProviderLlamaCpp, ProviderOpenRouter, ProviderCtx, ""} {
		if got := Classify(&httpx.StatusError{Code: 508}, pc); got != ClassLoop {
			t.Errorf("%q: 508 classifies as %s, want loop", pc, got)
		}
		for _, code := range []string{"federation_loop", "federation_depth"} {
			body := `{"error":{"type":"server_error","code":"` + code + `","message":"m"}}`
			if got := Classify(&httpx.StatusError{Code: 508, Body: body}, pc); got != ClassLoop {
				t.Errorf("%q: 508 %s classifies as %s, want loop", pc, code, got)
			}
			if got, ok := GatewayCodeClass(pc, code); !ok || got != ClassLoop {
				t.Errorf("%q: code %s classifies as %s, want loop", pc, code, got)
			}
		}
	}
	if !ClassLoop.Next() || ClassLoop.Cooldown(0) != 0 || ClassLoop.Reports() || sitsOutAfter(ClassLoop) {
		t.Fatalf("loop: next %v, cooldown %v, reports %v, sits out %v — want next, 0, no report, no sit-out",
			ClassLoop.Next(), ClassLoop.Cooldown(0), ClassLoop.Reports(), sitsOutAfter(ClassLoop))
	}
	// Defense in depth: a reporter that hands a loop to the pool anyway
	// leaves no trace on the row.
	p := seedPool([]Backend{busyRow("peer", 80, ProviderCtx, LocalityLAN, "m")})
	for i := 0; i < 5; i++ {
		p.ReportFailure("peer", ClassLoop, 0)
	}
	for _, s := range p.Status() {
		if s.ConsecutiveFails != 0 || s.EffectiveState != "active" || s.LastErrorClass != "" {
			t.Fatalf("row after five loop answers: %+v — want untouched", s)
		}
	}
}
