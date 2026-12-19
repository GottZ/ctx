package goldbench

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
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
