package oai

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
)

// countingSite is a request's site that counts what archiveCall asks it.
type countingSite struct {
	ca                 *auth.ConsumerAuth
	rr                 *requestRecording
	sites, decodes, lo int
}

func (s *countingSite) archiveSite() (string, string, callarchive.Site) {
	s.sites++
	return "gateway-chat", "0190f000-0000-7000-8000-00000000a001", gatewaySite(s.ca, s.rr, backends.SensCredentials, chatArchiveInputs{Role: "chat"})
}

func (s *countingSite) archiveDecode(_ *backends.Backend, lo, _ int) map[string]any {
	s.decodes++
	s.lo = lo
	return map[string]any{"block": lo}
}

// TestArchiveCallBuildsNothingWhileOff (#680 layer 4): with the archive off
// a request's wire calls get their context back as it was and the site is
// never asked; a consumer that does not record gets the refusal on each wire
// call and is asked once; a recording consumer's request is one call — the
// site asked once, the same call on every wire call — with one attempt per
// wire call, its number, row, model and decode.
func TestArchiveCallBuildsNothingWhileOff(t *testing.T) {
	t.Cleanup(func() { callarchive.SetEnabled(nil) })
	b := &backends.Backend{Name: "row-1", ProviderClass: "generic"}
	ca := &auth.ConsumerAuth{ConsumerID: "0190f000-0000-7000-8000-00000000c001", TenantID: "t-1", TenantScope: "s-1"}
	rc := context.WithValue(context.Background(), struct{ k int }{1}, "lease")

	callarchive.SetEnabled(nil)
	var a requestArchive
	off := &countingSite{ca: ca, rr: &requestRecording{}}
	for n := range 2 {
		if got := archiveCall(rc, &a, off, b, "m", n, 0, 0); got != rc {
			t.Fatalf("archive off: wire call %d got another context", n)
		}
	}
	if off.sites != 0 || off.decodes != 0 || a.callID() != "" {
		t.Errorf("archive off: site asked %d, decode %d, call %q — want nothing", off.sites, off.decodes, a.callID())
	}

	callarchive.SetEnabled(func() bool { return true })
	var q requestArchive
	quiet := &countingSite{ca: ca}
	for n := range 2 {
		got := archiveCall(rc, &q, quiet, b, "m", n, 0, 0)
		if callarchive.CallFrom(got) != nil || callarchive.RefusalFrom(got) != callarchive.RefusedConsumer {
			t.Fatalf("a consumer that does not record: wire call %d carries call %v refusal %d", n, callarchive.CallFrom(got), callarchive.RefusalFrom(got))
		}
	}
	if quiet.sites != 1 || quiet.decodes != 0 {
		t.Errorf("a consumer that does not record: site asked %d, decode %d — want once, none", quiet.sites, quiet.decodes)
	}

	var r requestArchive
	rec := &countingSite{ca: ca, rr: &requestRecording{}}
	first := archiveCall(rc, &r, rec, b, "m-1", 0, 0, 2)
	second := archiveCall(rc, &r, rec, b, "m-1", 1, 2, 3)
	c1, c2 := callarchive.CallFrom(first), callarchive.CallFrom(second)
	if c1 == nil || c1 != c2 || r.callID() != c1.ID || rec.sites != 1 || rec.decodes != 2 {
		t.Fatalf("a recording consumer: calls %p %p, site asked %d, decode %d — want one call, the site once", c1, c2, rec.sites, rec.decodes)
	}
	if c1.Consumer != ca.ConsumerID || c1.HomeTenant != "t-1" || c1.HomeScope != "s-1" || c1.Group != "0190f000-0000-7000-8000-00000000a001" ||
		c1.Pipeline != "gateway-chat" || c1.Caller != ca.ConsumerID || c1.Sensitivity != string(backends.SensCredentials) {
		t.Errorf("call %+v", c1)
	}
	if first.Value(struct{ k int }{1}) != "lease" {
		t.Error("the wire call's own context was not kept under the call")
	}
	a1, a2 := callarchive.AttemptFrom(first), callarchive.AttemptFrom(second)
	if a1 == nil || a2 == nil || a1.Index != 0 || a2.Index != 1 || a1.Backend != "row-1" || a1.Model != "m-1" ||
		a1.ProviderClass != "generic" || a2.Decode["block"] != 2 {
		t.Errorf("attempts %+v %+v", a1, a2)
	}
}
