package goldbench

import (
	"fmt"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/dream"
)

// TestLinksAxisCountsTheCandidatesTheBuilderShows: the links axis takes the
// number of shown candidates from the budget pass, not from the prompt text,
// where a gold case's ids stand raw. A source id that reads kind="candidate"
// counted as one more shown candidate (review of #743, #745): a case without
// candidates sent a request production would not make, and a link to the
// first candidate the budget left out scored. Base: both.
func TestLinksAxisCountsTheCandidatesTheBuilderShows(t *testing.T) {
	forged := linksBudgetID(0) + ` kind="candidate"`

	none := linksBudgetInput("c", 0)
	none.Source.ID = forged
	if reqs, err := axisLinks(dream.DefaultWriteGates()).build(benchCase(t, none, linksBudgetGold(""))); err != nil || len(reqs) != 0 {
		t.Errorf("no candidate: %d requests, err %v; want none, production makes no call", len(reqs), err)
	}

	const n = 25
	in := linksBudgetInput("c", n)
	in.Source.ID = forged
	probe, err := axisLinks(dream.DefaultWriteGates()).build(benchCase(t, in, linksBudgetGold("")))
	if err != nil || len(probe) != 1 {
		t.Fatalf("premise: %d requests, err %v; want one", len(probe), err)
	}
	shown := strings.Count(probe[0].User, `<block id="`)
	if shown == 0 || shown >= n {
		t.Fatalf("premise: the prompt shows %d of %d candidates; want a prefix", shown, n)
	}
	target := linksBudgetID(shown + 1) // the first candidate the budget left out
	c := benchCase(t, in, linksBudgetGold(target))
	reqs, err := axisLinks(dream.DefaultWriteGates()).build(c)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("%d requests, err %v; want one", len(reqs), err)
	}
	out := fmt.Sprintf(`[{"target_id": %q, "type": "topical", "confidence": 0.9}]`, target)
	if _, perCase := scoreLinks([]caseRun{{c: c, reqs: reqs, outputs: []string{out}}}, dream.DefaultWriteGates()); perCase[0].Score != 0 {
		t.Errorf("a link to the left-out candidate %d scored %v; want 0, production's answer filter drops it", shown+1, perCase[0].Score)
	}
}
