package backends

import (
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/httpx"
)

// A 508 of a ctx row, or one that names a federation code, is a loop
// (design/04 §4.4 ClassLoop, wave F-W10): the request ran in a circle or
// over the depth limit — the row is not sick. A ctx row's status alone, its
// codes, a federation code in the body of any provider class and a
// mid-stream event alike: next, no cooldown, no health report, no sit-out.
// Before, it was an unknown 5xx (gateway): 30 s cooldown of the row for
// every caller, and on /api and /mcp an authenticated caller could cause it
// on purpose (security.md "Federation loop guard").
func TestLoopAnswerIsNoFailureOfTheRow(t *testing.T) {
	if got := Classify(&httpx.StatusError{Code: 508}, ProviderCtx); got != ClassLoop {
		t.Errorf("ctx: 508 without a body classifies as %s, want loop", got)
	}
	if got := Classify(&httpx.StatusError{Code: 508, Body: "<html>loop</html>"}, ProviderCtx); got != ClassLoop {
		t.Errorf("ctx: 508 with a body without a code classifies as %s, want loop", got)
	}
	for _, pc := range []string{ProviderGeneric, ProviderLlamaCpp, ProviderOpenRouter, ProviderCtx, ""} {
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

// A 508 of a row that is no ctx row and names no federation code stays
// what it was before F-W10: an unknown 5xx (gateway) — reported, cooled,
// out of its group's choice. A server that answers 508 for its own reasons
// (LiteSpeed/CloudLinux "Resource Limit Is Reached", a proxy, an engine)
// says nothing about a circle of this request; as a loop it would never be
// reported, stay a healthy member of its group and draw load with every
// fast 508, and /v1 would answer 508 without a retry (the independent
// review of F-W10).
func TestForeign508IsAnUnknown5xx(t *testing.T) {
	bodies := []string{
		"",
		"<html><body><h1>508 Resource Limit Is Reached</h1></body></html>",
		`{"error":{"code":"server_busy","message":"m"}}`,
		`{"error":"loop detected"}`,
	}
	for _, pc := range []string{ProviderGeneric, ProviderLlamaCpp, ProviderOpenRouter, ""} {
		for _, body := range bodies {
			if got := Classify(&httpx.StatusError{Code: 508, Body: body}, pc); got != ClassGateway {
				t.Errorf("%q: 508 %q classifies as %s, want gateway (unknown 5xx)", pc, body, got)
			}
		}
	}

	// A walker reports what Classify says (ReportFunc when Reports): the
	// row is cooled and leaves its group's choice; the other member serves.
	p := seedPool([]Backend{
		busyRow("engine", 80, ProviderLlamaCpp, LocalityLAN, "m"),
		busyRow("other", 80, ProviderGeneric, LocalityLAN, "m"),
	})
	resource := &httpx.StatusError{Code: 508, Body: "<html>508 Resource Limit Is Reached</html>"}
	if c := Classify(resource, ProviderLlamaCpp); c.Reports() {
		p.ReportFailure("engine", c, 0)
	}
	chain, err := p.Chain(RoleChat, SensPublic, "")
	if err != nil {
		t.Fatal(err)
	}
	var mark RouteMark
	for _, b := range chain {
		if b.Name == "engine" {
			mark = b.Route
		}
	}
	if !mark.Cooled && !mark.SitsOut {
		t.Fatalf("engine after a 508 without a federation code: %+v — want cooled or sitting out", mark)
	}
	if members, _ := Balanced(chain, 0, RoleChat, hasModel(RoleChat), ""); !slices.Equal(namesAt(chain, members), []string{"other"}) {
		t.Fatalf("group = %v, want [other] — the row answering 508 must draw no load", namesAt(chain, members))
	}
	for _, s := range p.Status() {
		if s.Name == "engine" && (s.ConsecutiveFails != 1 || s.LastErrorClass != ClassGateway.String()) {
			t.Fatalf("engine status: fails %d, class %q — want 1, gateway", s.ConsecutiveFails, s.LastErrorClass)
		}
	}
}
