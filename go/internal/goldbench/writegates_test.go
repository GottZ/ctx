package goldbench

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
)

// TestParseWriteGates pins the -write-gates contract: every write gate by its
// settings key, the ones not named on the registry defaults, anything else
// refused.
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
	// Each key sets its own field and no other (a key mapped to a neighbour's
	// field would stamp the report with a gate it did not use).
	for _, key := range backends.WriteGateKeys {
		got, err := ParseWriteGates(`{"` + key + `":0.33}`)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		want := dream.DefaultWriteGates().ByKey()
		want[key] = 0.33
		if stamp := stampWriteGates(got); !maps.Equal(stamp, want) {
			t.Errorf("%s: gates %v, want only its own at 0.33: %v", key, stamp, want)
		}
	}
	for _, tc := range []struct{ raw, wantErr string }{
		{`{"dream.min_confidence_topical":null}`, "null ist keine Zahl"},
		{`{"dream.link_floor_confidence":0.6}`, "unbekannter Schlüssel"},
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
			DataDir: dir, Endpoint: srv.URL, Trust: backends.TrustFull, Model: "fake-model", Axes: []string{"recurrence-decide"},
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
		len(set.Env.WriteGates) != len(backends.WriteGateKeys) {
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

// gateCase is a links case with one source and the candidates of ids, all of
// one category, and the gold links of gold (target → type).
func gateCase(t *testing.T, ids []string, gold map[string]string) *Case {
	t.Helper()
	block := func(id, updated string) blockJSON {
		return blockJSON{ID: id, Title: "t " + id, Category: "learnings", Updated: updated, Content: "c"}
	}
	in := linksInput{Source: block(gateID(0), "2026-10-02")}
	for _, id := range ids {
		in.Candidates = append(in.Candidates, block(id, "2026-10-01"))
	}
	links := []map[string]string{}
	for _, id := range ids {
		if rel, ok := gold[id]; ok {
			links = append(links, map[string]string{"target_id": id, "type": rel})
		}
	}
	rawIn, _ := json.Marshal(in)
	rawGold, _ := json.Marshal(map[string]any{"links": links})
	return &Case{ID: "gb-links-generated-gate", Input: rawIn, Gold: rawGold}
}

// TestScoreLinksGatedCountsTheTypeWritten: link_score_gated scores the links
// with the type production writes, and leaves out what the write refuses for
// the pair: a factual link of one category is topical, a causal link needs the
// older source, a supersedes the newer one, one category and a close title.
func TestScoreLinksGatedCountsTheTypeWritten(t *testing.T) {
	src, dst := gateID(0), gateID(1)
	for _, tc := range []struct {
		name, category, title, updated, gold, answer string
		gated, ungated                               float64
	}{
		{"factual of one category", "learnings", "other", "2026-10-01", "topical", "factual", 1, 0.5},
		{"factual across categories", "projects", "other", "2026-10-01", "factual", "factual", 1, 1},
		{"causal from the newer source", "learnings", "other", "2026-10-01", "causal", "causal", 0, 1},
		{"causal from the older source", "learnings", "other", "2026-10-03", "causal", "causal", 1, 1},
		{"causal of one day", "learnings", "other", "2026-10-02", "causal", "causal", 1, 1},
		{"supersedes", "learnings", "the title", "2026-10-01", "supersedes", "supersedes", 1, 1},
		{"supersedes of one day", "learnings", "the title", "2026-10-02", "supersedes", "supersedes", 1, 1},
		{"supersedes under another title", "learnings", "other", "2026-10-01", "supersedes", "supersedes", 0, 1},
		{"supersedes across categories", "projects", "the title", "2026-10-01", "supersedes", "supersedes", 0, 1},
		{"supersedes from the older source is topical", "learnings", "the title", "2026-10-03", "topical", "supersedes", 1, 0.5},
	} {
		in, _ := json.Marshal(linksInput{
			Source:     blockJSON{ID: src, Title: "the title", Category: "learnings", Updated: "2026-10-02", Content: "c"},
			Candidates: []blockJSON{{ID: dst, Title: tc.title, Category: tc.category, Updated: tc.updated, Content: "c"}},
		})
		gold, _ := json.Marshal(map[string]any{"links": []map[string]string{{"target_id": dst, "type": tc.gold}}})
		c := &Case{ID: "gb-links-written", Input: in, Gold: gold}
		res, _ := scoreLinks(gateRun(t, c, `[{"target_id":"`+dst+`","type":"`+tc.answer+`","confidence":0.9}]`), dream.DefaultWriteGates())
		if res.Secondary["link_score_gated"] != tc.gated || res.PrimaryScore != tc.ungated {
			t.Errorf("%s: gated %v, ungated %v; want %v and %v", tc.name, res.Secondary["link_score_gated"], res.PrimaryScore, tc.gated, tc.ungated)
		}
	}
}

func gateID(n int) string { return fmt.Sprintf("019d0000-0000-7000-8000-0000000000%02d", n) }

// gateRun is the run of c whose one answer is out, its request built.
func gateRun(t *testing.T, c *Case, out string) []caseRun {
	t.Helper()
	reqs, err := axisLinks(dream.DefaultWriteGates()).build(c)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("build: %d requests, %v", len(reqs), err)
	}
	return []caseRun{{c: c, reqs: reqs, outputs: []string{out}}}
}

// TestScoreLinksGatedAtTheGeneratingGates: the axis links names what
// production would write of an answer at the generating gates, next to the
// ungated score every earlier run has: the answer filter, the gate of the
// type as written, the floor of a type-only link.
func TestScoreLinksGatedAtTheGeneratingGates(t *testing.T) {
	good, extra := gateID(1), gateID(2)
	link := func(id, rel, conf string) string {
		if conf == "" {
			return `{"target_id":"` + id + `","type":"` + rel + `"}`
		}
		return `{"target_id":"` + id + `","type":"` + rel + `","confidence":` + conf + `}`
	}
	gates := func(raw string) dream.WriteGates {
		if raw == "" {
			return dream.DefaultWriteGates()
		}
		g, err := ParseWriteGates(raw)
		if err != nil {
			t.Fatal(err)
		}
		return *g
	}
	for _, tc := range []struct {
		name, gates, out           string
		score, precision, recall   float64 // gated
		ungatedPrec, ungatedRecall float64
	}{
		{"the extra link falls at the default gate", "", "[" + link(good, "topical", "0.8") + "," + link(extra, "topical", "0.6") + "]", 1, 1, 1, 0.5, 1},
		{"and stands at a lowered one", `{"dream.min_confidence_topical":0.55}`, "[" + link(good, "topical", "0.8") + "," + link(extra, "topical", "0.6") + "]", 1, 0.5, 1, 0.5, 1},
		{"the gold link falls at a raised one", `{"dream.min_confidence_topical":0.9}`, "[" + link(good, "topical", "0.8") + "]", 0, 0, 0, 1, 1},
		{"factual of one category meets the topical gate", `{"dream.min_confidence_factual":0.5}`, "[" + link(good, "factual", "0.6") + "]", 0, 0, 0, 1, 1},
		{"a type-only link has the floor", `{"dream.min_confidence_topical":0.95}`, "[" + link(good, "topical", "") + "]", 0, 0, 0, 1, 1},
		{"an answer that does not parse writes nothing", "", "nothing", 0, 0, 0, 0, 0},
	} {
		c := gateCase(t, []string{good, extra}, map[string]string{good: "topical"})
		res, _ := scoreLinks(gateRun(t, c, tc.out), gates(tc.gates))
		for key, want := range map[string]float64{
			"link_score_gated": tc.score, "link_precision_gated": tc.precision, "link_recall_gated": tc.recall,
			"link_precision": tc.ungatedPrec, "link_recall": tc.ungatedRecall,
		} {
			if got := res.Secondary[key]; got != want {
				t.Errorf("%s: %s = %v, want %v", tc.name, key, got, want)
			}
		}
		if base, _ := scoreLinks(gateRun(t, c, tc.out), dream.DefaultWriteGates()); base.PrimaryScore != res.PrimaryScore {
			t.Errorf("%s: the primary score moved with the gates: %v, %v", tc.name, base.PrimaryScore, res.PrimaryScore)
		}
	}
}

// TestScoreRecurrenceGatedAtTheGeneratingGates: accuracy_gated counts a
// verdict below its gate, or one above 1, as none; the accuracy does not read
// the gates.
func TestScoreRecurrenceGatedAtTheGeneratingGates(t *testing.T) {
	run := func(gold, verdict, conf string) caseRun {
		return caseRun{c: &Case{ID: "gb-rec", Gold: []byte(`{"verdict":"` + gold + `"}`)},
			outputs: []string{`{"verdict":"` + verdict + `","pattern":"parallel","confidence":` + conf + `}`}}
	}
	runs := []caseRun{run("recurrent", "recurrent", "0.75"), run("none", "supersedes", "0.6"), run("none", "none", "0.9"), run("recurrent", "recurrent", "95")}
	res, _ := scoreRecurrence(runs, dream.DefaultWriteGates())
	if res.PrimaryScore != 0.75 || res.Secondary["accuracy_gated"] != 0.5 {
		t.Errorf("default gates: accuracy %v, gated %v; want 0.75 and 0.5", res.PrimaryScore, res.Secondary["accuracy_gated"])
	}
	lowered, err := ParseWriteGates(`{"dream.min_confidence_recurrent":0.7}`)
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := scoreRecurrence(runs, *lowered); res.PrimaryScore != 0.75 || res.Secondary["accuracy_gated"] != 0.75 {
		t.Errorf("recurrent gate 0.7: accuracy %v, gated %v; want 0.75 and 0.75", res.PrimaryScore, res.Secondary["accuracy_gated"])
	}
}
