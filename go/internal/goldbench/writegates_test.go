package goldbench

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
)

// TestParseWriteGates pins the -write-gates contract: the three decide gates
// by their settings keys, the rest on the registry defaults, the generating
// keys refused with their reason, anything else refused.
func TestParseWriteGates(t *testing.T) {
	if g, err := ParseWriteGates("  "); err != nil || g != nil {
		t.Fatalf("empty flag: %v, %v — want nil (registry defaults, no stamp)", g, err)
	}
	g, err := ParseWriteGates(`{"dream.decide_min_confidence_link":0.6,"dream.decide_min_confidence_recurrent":1}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := dream.DefaultWriteGates()
	want.DecideLink, want.DecideRecurrent = 0.6, 1
	if *g != want {
		t.Fatalf("gates %+v, want %+v", *g, want)
	}
	// Each of the three keys sets its own field and no other (a key mapped to
	// a neighbour's field would stamp the report with a gate it did not use).
	for key, field := range map[string]func(*dream.WriteGates) *float64{
		"dream.decide_min_confidence_link":       func(g *dream.WriteGates) *float64 { return &g.DecideLink },
		"dream.decide_min_confidence_supersedes": func(g *dream.WriteGates) *float64 { return &g.DecideSupersedes },
		"dream.decide_min_confidence_recurrent":  func(g *dream.WriteGates) *float64 { return &g.DecideRecurrent },
	} {
		got, err := ParseWriteGates(`{"` + key + `":0.33}`)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		one := dream.DefaultWriteGates()
		*field(&one) = 0.33
		if *got != one {
			t.Errorf("%s: gates %+v, want only its own field at 0.33: %+v", key, *got, one)
		}
	}
	for _, tc := range []struct{ raw, wantErr string }{
		{`{"dream.min_confidence_topical":0.6}`, "ohne Gate"},
		{`{"dream.decide_min_confidence":0.6}`, "unbekannter Schlüssel"},
		{`{"dream.decide_min_confidence_supersedes":1.5}`, "nicht in [0,1]"},
		{`{"dream.decide_min_confidence_link":-0.1}`, "nicht in [0,1]"},
		{`{"dream.decide_min_confidence_link":null}`, "null ist keine Zahl"},
		{`{"dream.decide_min_confidence_link":0.6,"dream.decide_min_confidence_supersedes":null}`, "dream.decide_min_confidence_supersedes = null"},
		{`null`, "leeres Objekt"},
		{`{}`, "leeres Objekt"},
		{`[0.6]`, "kein JSON-Objekt"},
	} {
		if _, err := ParseWriteGates(tc.raw); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: err %v, want one containing %q", tc.raw, err, tc.wantErr)
		}
	}
}

// TestScoreLinksDecide_ScoresAtTheGivenGates: a decided topical link at
// P(link) 0.65 is below the built-in decide link gate (0.7) and above a
// lowered one (0.6) — the axis must count it only at the lowered gate.
// Mutation killed: BenchDecideLinks reading DefaultWriteGates instead of its
// argument.
func TestScoreLinksDecide_ScoresAtTheGivenGates(t *testing.T) {
	const (
		src  = "019d0000-0000-7000-8000-000000000011"
		gold = "019d0000-0000-7000-8000-000000000012"
	)
	block := func(id string) blockJSON {
		return blockJSON{ID: id, Title: "t " + id, Category: "learnings", Updated: "2026-10-01", Content: "c"}
	}
	in, _ := json.Marshal(linksInput{Source: block(src), Candidates: []blockJSON{block(gold)}})
	g, _ := json.Marshal(map[string]any{"links": []map[string]string{{"target_id": gold, "type": "topical"}}})
	run := caseRun{c: &Case{ID: "gb-links-gate", Input: in, Gold: g}, tops: [][]llm.TokenLogprob{decideTops(0.65)}}

	if res, _ := scoreLinksDecide([]caseRun{run}, dream.DefaultWriteGates()); res.PrimaryScore != 0 {
		t.Fatalf("at the built-in gate the 0.65 link must not count: link_score %v", res.PrimaryScore)
	}
	lowered := dream.DefaultWriteGates()
	lowered.DecideLink = 0.6
	if res, _ := scoreLinksDecide([]caseRun{run}, lowered); res.PrimaryScore != 1 {
		t.Fatalf("at decide_link 0.6 the 0.65 link must count: link_score %v", res.PrimaryScore)
	}
}

// TestRunDecideAxesScoreAtTheConfiguredGates runs the recurrence-decide axis
// end to end (fakeChatServer answers recurrent with 1 − P(none) ≈ 0.92) on a
// one-case data set: on the registry defaults the gated verdict is the gold
// one, with -write-gates raising the decide recurrent gate above the answer
// it is not — and the report says at which gates it scored.
func TestRunDecideAxesScoreAtTheConfiguredGates(t *testing.T) {
	srv := fakeChatServer(t)
	defer srv.Close()

	dir := t.TempDir()
	block := func(id, title string) map[string]string {
		return map[string]string{"id": id, "title": title, "category": "projects", "updated": "2026-05-01", "content": "weekly sync notes"}
	}
	line, _ := json.Marshal(map[string]any{
		"id": "gb-recurrence-gate", "axis": "recurrence", "label_quality": "gold",
		"input": map[string]any{
			"block_a": block("019d0000-0000-7000-8000-000000000021", "Weekly Sync Session Report"),
			"block_b": block("019d0000-0000-7000-8000-000000000022", "Weekly Sync Session Report B"),
		},
		"gold": map[string]string{"verdict": "recurrent"},
	})
	if err := os.WriteFile(filepath.Join(dir, "recurrence.jsonl"), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(gates *dream.WriteGates) *Report {
		t.Helper()
		report, err := Run(context.Background(), Config{
			DataDir: dir, Endpoint: srv.URL, Model: "fake-model", Axes: []string{"recurrence-decide"},
			Concurrency: 1, Seed: 20260812, TimeoutSec: 30, WriteGates: gates,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		return report
	}

	def := run(nil)
	if got := def.Axes["recurrence-decide"].Secondary["accuracy_gated"]; got != 1 {
		t.Fatalf("on the registry defaults accuracy_gated = %v, want 1", got)
	}
	if def.Env.WriteGates != nil || strings.Contains(Markdown(def), "Schreib-Gates") {
		t.Fatalf("a run on the defaults must carry no gate stamp: %v", def.Env.WriteGates)
	}

	raised, err := ParseWriteGates(`{"dream.decide_min_confidence_recurrent":0.95}`)
	if err != nil {
		t.Fatal(err)
	}
	set := run(raised)
	if got := set.Axes["recurrence-decide"].Secondary["accuracy_gated"]; got != 0 {
		t.Fatalf("at decide_recurrent 0.95 accuracy_gated = %v, want 0", got)
	}
	if got := set.Axes["recurrence-decide"].PrimaryScore; got != 1 {
		t.Fatalf("the ungated accuracy must not move with the gates: %v", got)
	}
	if set.Env.WriteGates["dream.decide_min_confidence_recurrent"] != 0.95 ||
		set.Env.WriteGates["dream.decide_min_confidence_link"] != dream.DefaultWriteGates().DecideLink ||
		len(set.Env.WriteGates) != 3 {
		t.Fatalf("gate stamp %v", set.Env.WriteGates)
	}
	if md := Markdown(set); !strings.Contains(md, "`dream.decide_min_confidence_recurrent` 0.95") ||
		!strings.Contains(md, "nicht bei den Registry-Defaults") {
		t.Fatalf("markdown does not name the gates:\n%s", md)
	}

	// The defaults, named with the flag: stamped, and called what they are.
	named, err := ParseWriteGates(`{"dream.decide_min_confidence_recurrent":0.5}`)
	if err != nil {
		t.Fatal(err)
	}
	if *named != dream.DefaultWriteGates() {
		t.Fatalf("fixture: 0.5 must be the registry default of decide_recurrent, gates %+v", *named)
	}
	md := Markdown(run(named))
	if !strings.Contains(md, "`dream.decide_min_confidence_recurrent` 0.5") || !strings.Contains(md, "(die Registry-Defaults, mit -write-gates genannt") ||
		strings.Contains(md, "nicht bei den Registry-Defaults") {
		t.Fatalf("markdown of a run at the defaults:\n%s", md)
	}
}
