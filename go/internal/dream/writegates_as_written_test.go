package dream

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
)

// Issue #625: every link meets the gate of the type it is written with, with
// the confidence it has, at the gates of the row that answered.

// asWrittenEval runs one generating evaluation of parityCand at gates and
// floor, the candidate in category cat.
func asWrittenEval(t *testing.T, gates WriteGates, floor float64, newer bool, cat, body string) string {
	t.Helper()
	mockChatJSON(t, constResp(body))
	r := newTestRouter()
	r.Gates, r.LinkFloor = &gates, &floor
	cand := parityCand()
	cand.Category = cat
	links, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(), paritySource(newer), []BlockInfo{cand})
	return parityLinks(links, err)
}

// TestEvalGatesTheTypeAsWritten: WriteLinks writes a factual link between two
// blocks of one category as topical, and a supersedes link the source
// predates is downgraded to topical: both meet the topical gate, whichever of
// the two gates is the higher one. A factual link across categories stays
// factual and keeps its own.
func TestEvalGatesTheTypeAsWritten(t *testing.T) {
	gates := func(set func(*WriteGates)) WriteGates {
		g := DefaultWriteGates()
		set(&g)
		return g
	}
	answer := func(rel, conf string) string {
		if conf == "" {
			return `[{"target_id":"` + uuidB + `","type":"` + rel + `"}]`
		}
		return `[{"target_id":"` + uuidB + `","type":"` + rel + `","confidence":` + conf + `}]`
	}
	same, other := paritySource(false).Category, "projects"
	for _, tc := range []struct {
		name  string
		gates WriteGates
		floor float64
		newer bool
		cat   string
		body  string
		want  string
	}{
		{"factual gate below the topical one, one category", gates(func(g *WriteGates) { g.Factual = 0.5 }), 0.9, false, same, answer("factual", "0.6"), "-"},
		{"factual gate above the topical one, one category", gates(func(g *WriteGates) { g.Factual = 0.9 }), 0.9, false, same, answer("factual", "0.8"), "factual 0.8"},
		{"factual gate below the topical one, two categories", gates(func(g *WriteGates) { g.Factual = 0.5 }), 0.9, false, other, answer("factual", "0.6"), "factual 0.6"},
		{"factual gate above the topical one, two categories", gates(func(g *WriteGates) { g.Factual = 0.9 }), 0.9, false, other, answer("factual", "0.8"), "-"},
		{"downgraded supersedes, topical gate the lower", gates(func(g *WriteGates) { g.Supersedes = 0.9 }), 0.9, false, same, answer("supersedes", "0.75"), "topical 0.75"},
		// A type-only answer has the floor as its confidence whatever its type
		// becomes: no lift to the supersedes gate it leaves behind.
		{"downgraded type-only supersedes above the topical gate", gates(func(g *WriteGates) { g.Supersedes = 0.95 }), 0.9, false, same, answer("supersedes", ""), "topical 0.9"},
		{"downgraded type-only supersedes below the topical gate", gates(func(g *WriteGates) { g.Supersedes, g.Topical = 0.95, 0.92 }), 0.9, false, same, answer("supersedes", ""), "-"},
		// The gate above the floor says the floor is not enough. At 1 a
		// type-only supersedes was written at 1 and retired its target.
		{"type-only supersedes at a gate of 1", gates(func(g *WriteGates) { g.Supersedes = 1 }), 0.9, true, same, answer("supersedes", ""), "-"},
		{"type-only topical above its gate", gates(func(*WriteGates) {}), 0.9, false, same, answer("topical", ""), "topical 0.9"},
	} {
		if got := asWrittenEval(t, tc.gates, tc.floor, tc.newer, tc.cat, tc.body); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestRouterWithoutAFloorUsesTheDefault: an unwired router gives a type-only
// answer the registry default, a wired floor of 0 is a floor of 0.
func TestRouterWithoutAFloorUsesTheDefault(t *testing.T) {
	zero := 0.0
	if got := (&Router{}).linkFloor(); got != LinkFloorDefault {
		t.Errorf("unwired router: floor %v, want %v", got, LinkFloorDefault)
	}
	if got := (&Router{LinkFloor: &zero}).linkFloor(); got != 0 {
		t.Errorf("wired floor 0: %v", got)
	}
}

// TestGeneratedRecurrenceVerdictMeetsBothBounds: a recurrence verdict is held
// to the same test as a link: at least its gate, at most 1. A model that
// answered 1.5 or 95 had its verdict handed to WriteLinks at that number.
func TestGeneratedRecurrenceVerdictMeetsBothBounds(t *testing.T) {
	for _, tc := range []struct {
		conf string
		gate float64
		want string
	}{
		{"0.79", 0.8, "-"}, {"0.8", 0.8, "recurrent 0.8"}, {"1", 0.8, "recurrent 1"},
		{"1.01", 0.8, "-"}, {"95", 0.8, "-"}, {"95", 0, "-"}, {"-0.5", 0, "-"}, {"0", 0, "recurrent 0"},
	} {
		mockChatJSON(t, constResp(`{"verdict":"recurrent","pattern":"parallel","confidence":`+tc.conf+`}`))
		g := DefaultWriteGates()
		g.Recurrent = tc.gate
		r := newTestRouter()
		r.Gates = &g
		links := confirmRecurrences(context.Background(), nil, r, DreamOptions(), srcBlock(uuidA), []recurrenceCandidate{recCand(uuidB)})
		if got := parityLinks(links, nil); got != tc.want {
			t.Errorf("confidence %s at gate %v: %s, want %s", tc.conf, tc.gate, got, tc.want)
		}
	}
}

// gatesRouter is a router over two rows of role dream in order: "first",
// without gates, and "second", whose entry sets gates.
func gatesRouter(entry string, gates backends.WriteGateOverrides) *Router {
	row := func(name string, prio int, mm map[string]backends.ModelSpec) backends.Backend {
		return backends.Backend{
			ID: name, Name: name, Host: name, Trust: backends.TrustFull, Locality: "lan",
			Roles: []string{backends.RoleDream}, ModelMap: mm, Priority: prio, Enabled: true,
		}
	}
	mm := map[string]backends.ModelSpec{"default": {Model: "m2"}}
	spec := mm[entry]
	spec.Model, spec.Gates = "m2", gates
	mm[entry] = spec
	r := newTestRouter()
	r.Pool = backends.NewPool(nil, nil)
	r.Pool.SeedSnapshotForTest([]backends.Backend{
		row("first", 100, map[string]backends.ModelSpec{"default": {Model: "m1"}}),
		row("second", 50, mm),
	})
	return r
}

// answeredBy answers every call on the row host with resp and fails the
// others, so the chain goes on to that row.
func answeredBy(t *testing.T, host string, resp *llm.ChatResponse) {
	t.Helper()
	mockChatJSON(t, func(_ context.Context, h, _, _ string, _ *bool, _, _ string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		if h != host {
			return nil, &httpx.StatusError{Code: 503}
		}
		return resp, nil
	})
}

// TestTheAnsweringRowsGatesDecide: the row that answered gates its answer,
// with every gate its entry names and the settings' for the rest. The same
// answer from the other row of the chain meets the settings' gate.
func TestTheAnsweringRowsGatesDecide(t *testing.T) {
	generated := func(rel, conf string) *llm.ChatResponse {
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant",
			Content: `[{"target_id":"` + uuidB + `","type":"` + rel + `","confidence":` + conf + `}]`}}
	}
	verdict := func(v, conf string) *llm.ChatResponse {
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant",
			Content: `{"verdict":"` + v + `","pattern":"parallel","confidence":` + conf + `}`}}
	}
	lower := backends.WriteGateOverrides{
		"dream.min_confidence_topical": 0.5, "dream.min_confidence_recurrent": 0.5,
		"dream.decide_min_confidence_link": 0.6, "dream.decide_min_confidence_recurrent": 0.9,
	}
	for _, tc := range []struct {
		name       string
		recurrence bool
		mode       string
		resp       *llm.ChatResponse
		first      string // the row without gates answers
		second     string // the row with gates answers
	}{
		{"generated topical", false, DecideModeOff, generated("topical", "0.6"), "-", "topical 0.6"},
		{"generated causal, a gate the row does not name", false, DecideModeOff, generated("causal", "0.6"), "-", "-"},
		{"generated recurrent", true, DecideModeOff, verdict("recurrent", "0.6"), "-", "recurrent 0.6"},
		{"decided topical", false, DecideModeAll, decideResp(map[string]float64{"D": 0.65, "E": 0.35}), "-", "topical 0.65"},
		{"decided recurrent, a raised gate", true, DecideModeAll, decideResp(map[string]float64{"A": 0.8, "C": 0.2}), "recurrent 0.8", "-"},
	} {
		for _, entry := range []string{"default", backends.RoleDream} {
			for host, want := range map[string]string{"first": tc.first, "second": tc.second} {
				resetDecideIncapable()
				answeredBy(t, host, tc.resp)
				r := gatesRouter(entry, lower)
				r.DecideMode = tc.mode
				var links []Link
				var err error
				if tc.recurrence {
					links = confirmRecurrences(context.Background(), nil, r, DreamOptions(), srcBlock(uuidA), []recurrenceCandidate{recCand(uuidB)})
				} else {
					links, err = EvaluateRelationships(context.Background(), nil, r, DreamOptions(), paritySource(false), []BlockInfo{parityCand()})
				}
				if got := roundedLinks(links, err); got != want {
					t.Errorf("%s, gates on %q, answered by %s: %s, want %s", tc.name, entry, host, got, want)
				}
			}
		}
	}
}

// TestADecideSeriesGatesEachPairAtItsRow: the pairs of one series can be
// answered by different rows; each link keeps the gate of its own.
func TestADecideSeriesGatesEachPairAtItsRow(t *testing.T) {
	resetDecideIncapable()
	const uuidC = "019d0000-0000-7000-8000-0000000000c3"
	first, second := parityCand(), parityCand()
	second.ID = uuidC
	mockChatJSON(t, func(_ context.Context, h, _, _ string, _ *bool, _, user string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		// Only the pair with uuidC reaches the second row.
		if h == "first" && strings.Contains(user, "<candidate>\nID: "+uuidC) {
			return nil, &httpx.StatusError{Code: 503}
		}
		return decideResp(map[string]float64{"D": 0.65, "E": 0.35}), nil
	})
	r := gatesRouter("default", backends.WriteGateOverrides{"dream.decide_min_confidence_link": 0.6})
	r.DecideMode = DecideModeAll
	links, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(), paritySource(false), []BlockInfo{first, second})
	if err != nil || len(links) != 1 || links[0].TargetID != uuidC {
		t.Fatalf("links %+v, err %v; want the one the second row answered", links, err)
	}
}

// roundedLinks is parityLinks with the float noise of 1 − P(none) removed.
func roundedLinks(links []Link, err error) string {
	for i := range links {
		links[i].Confidence = float64(int(links[i].Confidence*1000+0.5)) / 1000
	}
	return parityLinks(links, err)
}

// TestWriteGateKeysNameEveryGate: the keys a row may set (backends) are
// exactly the gates there are, each its own field.
func TestWriteGateKeysNameEveryGate(t *testing.T) {
	if n := reflect.TypeFor[WriteGates]().NumField(); len(backends.WriteGateKeys) != n {
		t.Fatalf("%d keys for %d gates", len(backends.WriteGateKeys), n)
	}
	seen := map[*float64]string{}
	var g WriteGates
	for _, key := range backends.WriteGateKeys {
		f := g.field(key)
		if f == nil {
			t.Errorf("%s has no gate", key)
			continue
		}
		if other, dup := seen[f]; dup {
			t.Errorf("%s and %s set one gate", key, other)
		}
		seen[f] = key
	}
	if g.Set("dream.link_floor_confidence", 1) {
		t.Error("a key that is no gate was set")
	}
	d := distinctGates()
	if got := d.ByKey(); got["dream.min_confidence_causal"] != d.Causal || got["dream.decide_min_confidence_recurrent"] != d.DecideRecurrent {
		t.Errorf("ByKey %v of %+v", got, d)
	}
}
