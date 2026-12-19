package guard

import "testing"

// A pair no model was asked about (its prompt over its budget, #733) is in
// the plan and the audit, but it is no verdict on the block (review of #743).

func notAskedPair(id string) PairVerdict {
	return PairVerdict{CandidateID: id, Verdict: VerdictUnsure, Action: VerdictActionNone, Source: VerdictSourceLLM,
		Detail: map[string]any{VerdictDetailNotAsked: "the pair's prompt does not fit its budget"}}
}

// TestVerdictDetailSaysNotAsked: the summary a block carries says that its
// pair was not asked. Base (5bf0744b): the detail left not_asked out, and
// an unasked candidate read as one the model had judged unsure.
func TestVerdictDetailSaysNotAsked(t *testing.T) {
	if _, ok := verdictDetail(notAskedPair("c"))[VerdictDetailNotAsked]; !ok {
		t.Error("the block's verdict detail of an unasked pair does not say not_asked")
	}
}

// TestPlanNotAskedOnlyWithoutAJudgedPair: a plan is left to a person only
// when it has pairs and none was judged.
func TestPlanNotAskedOnlyWithoutAJudgedPair(t *testing.T) {
	judged := PairVerdict{CandidateID: "j", Verdict: VerdictDistinct, Action: VerdictActionNone, Source: VerdictSourceLLM, Detail: map[string]any{}}
	for _, tc := range []struct {
		name  string
		pairs []PairVerdict
		want  bool
	}{
		{"no candidate", nil, false},
		{"one unasked", []PairVerdict{notAskedPair("a")}, true},
		{"two unasked", []PairVerdict{notAskedPair("a"), notAskedPair("b")}, true},
		{"unasked and judged", []PairVerdict{notAskedPair("a"), judged}, false},
	} {
		if got := planNotAsked(VerdictPlan{Pairs: tc.pairs}); got != tc.want {
			t.Errorf("%s: planNotAsked %v, want %v", tc.name, got, tc.want)
		}
	}
}
