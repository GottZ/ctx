//go:build integration

package llm_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
)

//	go test -tags=integration ./internal/llm/ -run TestArchiveTemporalInputsKeepTheClocksZone -count=1 -v

// atJSONOffset is now as a reader of its JSON gets it back without the
// zone: the instant at the offset JSON keeps, in a zone fixed at that
// offset. json.Unmarshal alone hands back the process's local zone, rules
// included, when the offset is one of Local's (TZ=America/Santiago, #716
// round 3); the test pins the fixed zone itself and leaves time.Local alone.
func atJSONOffset(t *testing.T, now time.Time) time.Time {
	t.Helper()
	raw, err := json.Marshal(now)
	if err != nil {
		t.Fatal(err)
	}
	var back time.Time
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	fixed := atItsOffset(back)
	if !fixed.Equal(now) || fixed.Location() == now.Location() {
		t.Fatalf("premise: %s at its JSON offset is %s", now, fixed)
	}
	return fixed
}

// atItsOffset is t in a zone fixed at t's offset: what a decoded reading
// carries without the zone's rules, whatever time.Local is.
func atItsOffset(t time.Time) time.Time {
	_, offset := t.Zone()
	return t.In(time.FixedZone("", offset))
}

// TestArchiveTemporalInputsKeepTheClocksZone (#716 round 2, P5): the
// temporal check's calendar is built with AddDate in the location of the
// clock reading (query.timezone). JSON keeps a time's offset, not its zone:
// a reading in America/Santiago at 00:30 on 2026-08-30, a week before the
// change to summer time at midnight, renders "next Sunday" as 2026-09-05
// with the zone's rules and as 2026-09-06 at the fixed offset. The inputs
// carry the zone's name, and the reading restored in it renders the system
// prompt on the wire again.
func TestArchiveTemporalInputsKeepTheClocksZone(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Skipf("no zone data: %v", err)
	}
	now := time.Date(2026, 8, 30, 0, 30, 0, 0, loc)
	fixed := atJSONOffset(t, now)
	if llm.TemporalSystemForTest(fixed) == llm.TemporalSystemForTest(now) {
		t.Fatal("premise: the reading at its fixed offset renders the same calendar; the test would prove nothing")
	}

	f := newArchFix(t)
	answer := `{"choices":[{"index":0,"message":{"role":"assistant","content":"{\"dates\":[]}"},"finish_reason":"stop"}]}`
	b := newWireBackend(t, func(*http.Request) []byte { return []byte(answer) }, nil)
	p := seedPool(backends.Backend{ID: "w", Name: "w", Host: b.srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
		Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleTranslate}})
	if _, err := llm.NormalizeTemporal(owner(f.a, "al-a1"), f.pool, p, nil, "al-a1", backends.SensPersonal,
		"Was ist nächsten Sonntag?", now, "", 0, integrationAdmission(t)); err != nil {
		t.Fatalf("NormalizeTemporal: %v", err)
	}
	f.settle(t)
	rows := f.rows(t, "query-temporal")
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	var sent struct {
		Messages []struct{ Content string } `json:"messages"`
	}
	if err := json.Unmarshal(rows[0].req, &sent); err != nil || len(sent.Messages) != 2 {
		t.Fatalf("request %s", rows[0].req)
	}
	var in struct {
		Now  time.Time `json:"now"`
		Zone string    `json:"zone"`
	}
	if err := json.Unmarshal(rows[0].inputs, &in); err != nil {
		t.Fatal(err)
	}
	// The archived reading as a replay gets it: at its offset only (under
	// TZ=America/Santiago json.Unmarshal would hand the zone's rules back by
	// itself), then in the zone the inputs name.
	if in.Zone != loc.String() {
		t.Errorf("inputs zone %q, want %q", in.Zone, loc.String())
	}
	clock := atItsOffset(in.Now)
	if in.Zone != "" {
		z, err := time.LoadLocation(in.Zone)
		if err != nil {
			t.Fatalf("inputs zone %q: %v", in.Zone, err)
		}
		clock = clock.In(z)
	}
	if got := llm.TemporalSystemForTest(clock); got != sent.Messages[0].Content {
		t.Errorf("the archived clock (zone %q) does not render the system prompt sent:\n got %q\nwant %q", in.Zone, got, sent.Messages[0].Content)
	}
}

// TestArchiveSynthesisClockNeedsNoZone (#716 round 2, the class of P5): the
// synthesis builder reads its clock only for the date line (Format), and
// the offset that JSON keeps decides that alone. The same reading at its
// fixed offset renders the same prompt.
func TestArchiveSynthesisClockNeedsNoZone(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Skipf("no zone data: %v", err)
	}
	for _, now := range []time.Time{
		time.Date(2026, 8, 30, 0, 30, 0, 0, loc),
		time.Date(2026, 9, 6, 1, 30, 0, 0, loc),
		time.Date(2026, 4, 4, 23, 30, 0, 0, loc),
	} {
		fixed := atJSONOffset(t, now)
		dates := []llm.TemporalDate{{Ref: "nächsten Sonntag", Date: "2026-09-06"}}
		s := llm.SynthesisSettings{PromptVersion: llm.PromptVersionV52}
		sys1, usr1 := llm.RenderSynthesisForTest(s, "0123456789abcdef", now, "q", nil, nil, dates, 100)
		sys2, usr2 := llm.RenderSynthesisForTest(s, "0123456789abcdef", fixed, "q", nil, nil, dates, 100)
		if sys1 != sys2 || usr1 != usr2 {
			t.Errorf("%s: the synthesis prompt differs at the fixed offset", now)
		}
	}
}
