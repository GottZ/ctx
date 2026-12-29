package goldbench

import (
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
)

// decideTops is a first-token read-out with P(topical)=p, P(none)=1−p.
func decideTops(p float64) []llm.TokenLogprob {
	return []llm.TokenLogprob{{Token: "D", Logprob: math.Log(p)}, {Token: "E", Logprob: math.Log(1 - p)}}
}

// TestScoreLinksDecide_PrecisionSeesTheTieRule pins why the axis reports
// link_precision next to link_score: the gold link (0.97, the anchor) is hit
// either way, so link_score is 1.0 with and without the tie rule, while the
// rule drops the non-tie 0.80 link and only precision shows it.
func TestScoreLinksDecide_PrecisionSeesTheTieRule(t *testing.T) {
	const (
		src  = "019d0000-0000-7000-8000-000000000001"
		gold = "019d0000-0000-7000-8000-000000000002"
		far  = "019d0000-0000-7000-8000-000000000003"
	)
	block := func(id string) blockJSON {
		return blockJSON{ID: id, Title: "t " + id, Category: "learnings", Updated: "2026-10-01", Content: "c"}
	}
	in, _ := json.Marshal(linksInput{Source: block(src), Candidates: []blockJSON{block(gold), block(far)}})
	g, _ := json.Marshal(map[string]any{"links": []map[string]string{{"target_id": gold, "type": "topical"}}})
	run := caseRun{
		c:    &Case{ID: "gb-links-test", Input: in, Gold: g},
		tops: [][]llm.TokenLogprob{decideTops(0.97), decideTops(0.80)},
	}

	res, _ := scoreLinksDecide([]caseRun{run}, dream.DefaultWriteGates())
	sec := res.Secondary
	if res.PrimaryScore != 1 || sec["link_score_no_tie"] != 1 {
		t.Fatalf("link_score %v / no_tie %v, want 1 / 1", res.PrimaryScore, sec["link_score_no_tie"])
	}
	if sec["link_precision"] != 1 || sec["link_precision_no_tie"] != 0.5 {
		t.Fatalf("precision %v / no_tie %v, want 1 / 0.5", sec["link_precision"], sec["link_precision_no_tie"])
	}
	if sec["link_recall"] != 1 || sec["link_recall_no_tie"] != 1 {
		t.Fatalf("recall %v / no_tie %v, want 1 / 1", sec["link_recall"], sec["link_recall_no_tie"])
	}
}

// TestLinksDecideCaseIsOneSeries: the axis sends a case's candidates as
// production sends one source block's decide series — one nonce for all of
// them, a new one for the next case.
func TestLinksDecideCaseIsOneSeries(t *testing.T) {
	block := func(id string) blockJSON {
		return blockJSON{ID: id, Title: "t " + id, Category: "learnings", Updated: "2026-10-01", Content: "c"}
	}
	in, _ := json.Marshal(linksInput{Source: block("019d0000-0000-7000-8000-000000000001"),
		Candidates: []blockJSON{block("019d0000-0000-7000-8000-000000000002"), block("019d0000-0000-7000-8000-000000000003")}})
	def := axisRegistry()["links-decide"]
	nonces := func() []string {
		t.Helper()
		reqs, err := def.build(&Case{ID: "gb-links-series", Input: in})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range reqs {
			m := regexp.MustCompile(`id=([0-9a-f]{16})`).FindStringSubmatch(r.User)
			if m == nil || !strings.Contains(r.System, "id="+m[1]) {
				t.Fatalf("slot without a consistent nonce: %q", r.User)
			}
			out = append(out, m[1])
		}
		return out
	}
	a, b := nonces(), nonces()
	if len(a) != 2 || a[0] != a[1] {
		t.Errorf("one case, %v: want one nonce for its candidates", a)
	}
	if a[0] == b[0] {
		t.Error("two builds of a case share a nonce — a series nonce outlived its series")
	}
}

// TestScoreLinksDecide_DirectionByTheCasesDates: the axis judges the
// direction of a supersedes and of a causal answer by the case's dates, as
// production does by the blocks' (finishDecideLinks): the wrong way round
// either is scored as topical, the right way round and between two blocks of
// one day it keeps its type.
func TestScoreLinksDecide_DirectionByTheCasesDates(t *testing.T) {
	const (
		src = "019d0000-0000-7000-8000-000000000001"
		tgt = "019d0000-0000-7000-8000-000000000002"
	)
	letters := map[string]string{"supersedes": "A", "causal": "B"}
	for _, tc := range []struct{ typ, source, target, want string }{
		{"supersedes", "2026-10-02", "2026-10-01", "supersedes"},
		{"supersedes", "2026-10-01", "2026-10-02", "topical"},
		{"supersedes", "2026-10-01", "2026-10-01", "supersedes"},
		{"causal", "2026-10-01", "2026-10-02", "causal"},
		{"causal", "2026-10-02", "2026-10-01", "topical"},
		{"causal", "2026-10-01", "2026-10-01", "causal"},
	} {
		t.Run(tc.typ+" "+tc.source+" to "+tc.target, func(t *testing.T) {
			block := func(id, updated string) blockJSON {
				return blockJSON{ID: id, Title: "t " + id, Category: "learnings", Updated: updated, Content: "c"}
			}
			in, _ := json.Marshal(linksInput{Source: block(src, tc.source), Candidates: []blockJSON{block(tgt, tc.target)}})
			g, _ := json.Marshal(map[string]any{"links": []map[string]string{{"target_id": tgt, "type": tc.typ}}})
			res, _ := scoreLinksDecide([]caseRun{{
				c:    &Case{ID: "gb-links-direction", Input: in, Gold: g},
				tops: [][]llm.TokenLogprob{{{Token: letters[tc.typ], Logprob: math.Log(0.95)}, {Token: "E", Logprob: math.Log(0.05)}}},
			}}, dream.DefaultWriteGates())
			if res.Confusion[tc.typ][tc.want] != 1 {
				t.Errorf("scored as %v, want %s", res.Confusion[tc.typ], tc.want)
			}
		})
	}
}
