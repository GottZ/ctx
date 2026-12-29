package goldbench

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/promptguard"
)

// The bench scores what production does with a prompt its budget pass cut
// (#733, review of #743): the rerank judge scores the documents its prompt
// shows and ranks the others behind them, a judge or a label prompt without
// room makes no call.

func benchCase(t *testing.T, input, gold any) *Case {
	t.Helper()
	in, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	g, err := json.Marshal(gold)
	if err != nil {
		t.Fatal(err)
	}
	return &Case{ID: "budget", Input: in, Gold: g}
}

func rerankBudgetInput(query string) map[string]any {
	docs := make([]map[string]string, 15)
	for i := range docs {
		docs[i] = map[string]string{"title": "t", "category": "c", "content": strings.Repeat(`"`, 400)}
	}
	return map[string]any{"query": query, "docs": docs}
}

// TestRerankAxisScoresTheDocumentsTheJudgeShows: fifteen documents of quotes
// outgrow the judge's budget; the prompt shows a prefix. A model answering
// one score per shown document is parsed, and a relevant document the prompt
// left out ranks behind every shown one, as Rerank ranks it. Base
// (15971435): the scorer expected fifteen scores, the answer did not parse
// and the case scored 0.
func TestRerankAxisScoresTheDocumentsTheJudgeShows(t *testing.T) {
	ax := axisRerank()
	for _, tc := range []struct {
		name     string
		relevant int
		want     float64
	}{
		{"relevant shown first", 0, 1},
		{"relevant left out, last", 14, 1 / math.Log2(16)},
	} {
		c := benchCase(t, rerankBudgetInput("q"), rerankGold{RelevantIndices: []int{tc.relevant}})
		reqs, err := ax.build(c)
		if err != nil || len(reqs) != 1 {
			t.Fatalf("%s: %d requests, err %v; want one", tc.name, len(reqs), err)
		}
		shown := strings.Count(reqs[0].User, `kind="doc"`)
		if shown == 0 || shown == 15 {
			t.Fatalf("%s: premise: the prompt shows %d of 15 documents; want a prefix", tc.name, shown)
		}
		scores := make([]string, shown)
		for i := range scores {
			scores[i] = "0"
		}
		scores[0] = "10"
		res, perCase := scoreRerank([]caseRun{{c: c, reqs: reqs, outputs: []string{"[" + strings.Join(scores, ",") + "]"}}})
		if !perCase[0].Parsed || math.Abs(perCase[0].Score-tc.want) > 1e-9 || res.ParseRate != 1 {
			t.Errorf("%s: parsed %v, nDCG %v, parse rate %v; want parsed, %v", tc.name, perCase[0].Parsed, perCase[0].Score, res.ParseRate, tc.want)
		}
	}
}

// TestRerankAxisMakesNoCallWhereTheJudgeMakesNone: a query whose rendering
// leaves no document room beside it makes Rerank return the original order
// without a call; the bench sends nothing and scores that order. Base: a
// request went out with a prompt that showed no document.
func TestRerankAxisMakesNoCallWhereTheJudgeMakesNone(t *testing.T) {
	c := benchCase(t, rerankBudgetInput(strings.Repeat(`"`, 10*1024)), rerankGold{RelevantIndices: []int{0}})
	reqs, err := axisRerank().build(c)
	if err != nil || len(reqs) != 0 {
		t.Fatalf("%d requests, err %v; want none", len(reqs), err)
	}
	_, perCase := scoreRerank([]caseRun{{c: c, reqs: reqs, outputs: []string{}}})
	if perCase[0].Parsed || perCase[0].Score != 1 {
		t.Errorf("parsed %v, nDCG %v; want the original order scored (the relevant document first) and no answer parsed", perCase[0].Parsed, perCase[0].Score)
	}
}

// TestClusterLabelAxisMakesNoCallWithoutATitle: a core whose tags leave no
// title room in the label prompt gets no call in labelOne (the topic is
// quiesced, no label); the bench sends nothing and the case has no label.
// Base: a request went out with an empty user message.
func TestClusterLabelAxisMakesNoCallWithoutATitle(t *testing.T) {
	c := benchCase(t, clusterLabelInput{Titles: []string{"a title"}, TopTags: []string{strings.Repeat("<|", 20000)}},
		clusterLabelGold{Label: "a title"})
	reqs, err := axisClusterLabel().build(c)
	if err != nil || len(reqs) != 0 {
		t.Fatalf("%d requests, err %v; want none", len(reqs), err)
	}
	_, perCase := scoreClusterLabel([]caseRun{{c: c, reqs: reqs, outputs: []string{}}})
	if perCase[0].Parsed || perCase[0].Score != 0 {
		t.Errorf("parsed %v, score %v; want no label", perCase[0].Parsed, perCase[0].Score)
	}
}

func linksBudgetID(i int) string { return fmt.Sprintf("019d7330-0000-7000-9000-%012d", i) }

// linksBudgetInput is a links case: a source with the category given and n
// candidates of 400 quotes each (2 400 runes rendered).
func linksBudgetInput(category string, n int) linksInput {
	in := linksInput{Source: blockJSON{ID: linksBudgetID(0), Title: "source", Category: category, Updated: "2026-12-01", Content: "source content"}}
	for i := 1; i <= n; i++ {
		in.Candidates = append(in.Candidates, blockJSON{ID: linksBudgetID(i), Title: "t", Category: "c", Updated: "2026-12-01",
			Content: strings.Repeat(`"`, 400)})
	}
	return in
}

func linksBudgetGold(target string) map[string]any {
	if target == "" {
		return map[string]any{"links": []any{}}
	}
	return map[string]any{"links": []map[string]string{{"target_id": target, "type": "topical"}}}
}

// TestLinksAxisMakesNoCallWithoutRoom: a source whose category alone
// outgrows the eval's budget shows no candidate; production returns
// ErrEvalNoRoom without a call, so the bench sends nothing and scores the
// case as production ends it, without a link and without a parsed answer.
// Base (5bf0744b): a request went out with a prompt that showed no
// candidate.
func TestLinksAxisMakesNoCallWithoutRoom(t *testing.T) {
	for _, tc := range []struct {
		gold string
		want float64
	}{{"", 1}, {linksBudgetID(1), 0}} {
		c := benchCase(t, linksBudgetInput(strings.Repeat(`"`, promptguard.BudgetDreamEval/6+1), 3), linksBudgetGold(tc.gold))
		reqs, err := axisLinks(dream.DefaultWriteGates()).build(c)
		if err != nil || len(reqs) != 0 {
			t.Fatalf("gold %q: %d requests, err %v; want none", tc.gold, len(reqs), err)
		}
		res, perCase := scoreLinks([]caseRun{{c: c, reqs: reqs, outputs: []string{}}}, dream.DefaultWriteGates())
		if perCase[0].Parsed || perCase[0].Score != tc.want || res.ParseRate != 0 {
			t.Errorf("gold %q: parsed %v, score %v, parse rate %v; want no answer parsed, score %v", tc.gold, perCase[0].Parsed, perCase[0].Score, res.ParseRate, tc.want)
		}
	}
}

// TestLinksAxisScoresOnlyTheCandidatesThePromptShows: twenty-five candidates
// of quotes outgrow the eval's budget, the prompt shows a prefix. A link the
// model names to a candidate the prompt left out is dropped by production's
// answer filter, so it scores nothing; a link to a shown candidate scores as
// before. Base: the left-out candidate's gold link scored 1.
func TestLinksAxisScoresOnlyTheCandidatesThePromptShows(t *testing.T) {
	const n = 25
	for _, tc := range []struct {
		name   string
		target int
		want   float64
	}{{"shown", 1, 1}, {"left out", n, 0}} {
		c := benchCase(t, linksBudgetInput("c", n), linksBudgetGold(linksBudgetID(tc.target)))
		reqs, err := axisLinks(dream.DefaultWriteGates()).build(c)
		if err != nil || len(reqs) != 1 {
			t.Fatalf("%s: %d requests, err %v; want one", tc.name, len(reqs), err)
		}
		if shown := strings.Count(reqs[0].User, `<block id="`); shown == 0 || shown >= n {
			t.Fatalf("%s: premise: the prompt shows %d of %d candidates; want a prefix", tc.name, shown, n)
		}
		out := fmt.Sprintf(`[{"target_id": %q, "type": "topical", "confidence": 0.9}]`, linksBudgetID(tc.target))
		_, perCase := scoreLinks([]caseRun{{c: c, reqs: reqs, outputs: []string{out}}}, dream.DefaultWriteGates())
		if !perCase[0].Parsed || perCase[0].Score != tc.want {
			t.Errorf("%s: parsed %v, score %v; want parsed, %v", tc.name, perCase[0].Parsed, perCase[0].Score, tc.want)
		}
	}
}

// TestTemporalBlockAxisMakesNoCallWithoutRoom: a title that leaves the
// content no room (the temporal review shows the whole title since the
// second review of #743, and an issue's title has no cap) makes
// ValidateTemporal ask nothing; the bench sends nothing either, and the case
// finds no date. Before the fix of the axis, a request with an empty user
// message went out.
func TestTemporalBlockAxisMakesNoCallWithoutRoom(t *testing.T) {
	c := benchCase(t, temporalBlockInput{BlockCreated: "2026-12-01", Title: strings.Repeat(`"`, 20000), Content: "Am 2026-03-15 gemessen."},
		temporalBlockGold{Dates: []string{"2026-03-15"}})
	reqs, err := axisTemporalBlock().build(c)
	if err != nil || len(reqs) != 0 {
		t.Fatalf("%d requests, err %v; want none", len(reqs), err)
	}
	_, perCase := scoreTemporalBlock([]caseRun{{c: c, reqs: reqs, outputs: []string{}}})
	if perCase[0].Parsed || perCase[0].Score != 0 {
		t.Errorf("parsed %v, score %v; want no answer and no date found", perCase[0].Parsed, perCase[0].Score)
	}
}
