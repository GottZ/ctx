package dream

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The write-gate parity matrix: what the link evaluation hands to WriteLinks
// for a fixed set of answers whose strength sits just below, on and just
// above every write gate — on the generating path (self-reported confidence,
// with and without a strength signal, at four link floors) and on the decide
// path (probabilities read off the first token). The expected lines were
// recorded on the code before the gates became settings and must not move
// while they run on their defaults: a refactor that changes one gate, one
// floor rule or the order of the post-parse steps changes a line here. One
// rule changed since, on purpose (issue #625): a type-only answer meets its
// gate at the link floor, so the lines of a floor below the gate write
// nothing where they were lifted to it.
//
// The recurrence half of the matrix needs the Phase-1 SQL and lives in
// writegates_parity_integration_test.go. Both halves drive the production
// entry points (EvaluateRelationships, DetectRecurrence) through the chatJSON
// seam with a router built without config wiring — the state every caller
// predating the gate settings is in.

// parityCand is the one candidate every matrix row links to; created between
// the two sources below so either direction can be asked for.
func parityCand() BlockInfo {
	return BlockInfo{
		ID: uuidB, Title: "cand", Category: "decisions", Content: "candidate content", Scope: "private",
		UpdatedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		CreatedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}
}

// paritySource is the dreamed block: older than the candidate (causal holds,
// supersedes is downgraded) or newer (supersedes holds, a decided causal is
// downgraded).
func paritySource(newer bool) BlockInfo {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if newer {
		at = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	}
	return BlockInfo{
		ID: uuidA, Title: "src", Category: "decisions", Content: "source content", Scope: "private",
		UpdatedAt: at, CreatedAt: at,
	}
}

// parityLinks renders what an evaluation returned, one link per entry, with
// the exact confidence (shortest round-trip form, so a change in the last
// bit shows).
func parityLinks(links []Link, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	if len(links) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(links))
	for _, l := range links {
		parts = append(parts, l.Relationship+" "+strconv.FormatFloat(l.Confidence, 'g', -1, 64))
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// parityGenerating runs one generating evaluation whose answer is body.
func parityGenerating(t *testing.T, floor float64, newer bool, body string) string {
	t.Helper()
	mockChatJSON(t, constResp(body))
	r := newTestRouter()
	r.LinkFloor = &floor
	links, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(),
		paritySource(newer), []BlockInfo{parityCand()})
	return parityLinks(links, err)
}

// parityDecided runs one decide-mode evaluation whose single candidate the
// model answers with probs (labels A..E of decideEvalSystemPrompt).
func parityDecided(t *testing.T, newer bool, probs map[string]float64) string {
	t.Helper()
	resetDecideIncapable()
	decideSeam(t, decideResp(probs))
	links, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(),
		paritySource(newer), []BlockInfo{parityCand()})
	return parityLinks(links, err)
}

// parityEvalMatrix walks the matrix and returns one line per row.
func parityEvalMatrix(t *testing.T) []string {
	t.Helper()
	var out []string
	add := func(row, got string) { out = append(out, row+" -> "+got) }

	gates := []struct {
		rel    string
		values []string
	}{
		{"topical", []string{"0.69", "0.7", "0.71"}},
		{"factual", []string{"0.69", "0.7", "0.71"}},
		{"causal", []string{"0.69", "0.7", "0.71"}},
		{"supersedes", []string{"0.69", "0.7", "0.71"}},
		{"recurrent", []string{"0.79", "0.8", "0.81"}},
	}
	// Generating, the model emitted a confidence: the floor never touches it.
	for _, g := range gates {
		for _, v := range g.values {
			body := `[{"target_id":"` + uuidB + `","type":"` + g.rel + `","confidence":` + v + `}]`
			add(fmt.Sprintf("generated %-10s conf=%-4s", g.rel, v), parityGenerating(t, 0.9, g.rel == "supersedes", body))
		}
	}
	// Generating, no strength signal (PR #12): the operator floor is the
	// link's confidence, and the gate decides over it.
	for _, g := range gates {
		for _, floor := range []float64{0, 0.6, 0.75, 0.9} {
			body := `[{"target_id":"` + uuidB + `","type":"` + g.rel + `"}]`
			add(fmt.Sprintf("floored   %-10s floor=%-4g", g.rel, floor), parityGenerating(t, floor, g.rel == "supersedes", body))
		}
	}
	// A supersedes link the source predates is downgraded to topical before
	// the gate, and gated as topical.
	for _, v := range []string{"0.69", "0.71"} {
		body := `[{"target_id":"` + uuidB + `","type":"supersedes","confidence":` + v + `}]`
		add(fmt.Sprintf("generated supersedes-older-source conf=%s", v), parityGenerating(t, 0.9, false, body))
	}

	// Decide: topical/factual/causal carry 1 − P(none), supersedes P(supersedes).
	labels := map[string]string{"topical": "D", "factual": "C", "causal": "B", "supersedes": "A"}
	for _, rel := range []string{"topical", "factual", "causal", "supersedes"} {
		for _, p := range []float64{0.69, 0.7, 0.71} {
			probs := map[string]float64{labels[rel]: p, "E": 1 - p}
			add(fmt.Sprintf("decided   %-10s p=%-4g", rel, p), parityDecided(t, rel == "supersedes", probs))
		}
	}
	// Decide, the destructive split: supersedes is the argmax at 0.5 while
	// some link is 0.95 likely — gated on P(supersedes), not on P(link).
	add("decided   supersedes-split A=0.5 D=0.45 E=0.05",
		parityDecided(t, true, map[string]float64{"A": 0.5, "D": 0.45, "E": 0.05}))
	// Decide, direction downgrades: a supersedes the source predates and a
	// causal the source postdates become topical with the confidence they had.
	for _, p := range []float64{0.69, 0.75} {
		add(fmt.Sprintf("decided   supersedes-older-source p=%g", p),
			parityDecided(t, false, map[string]float64{"A": p, "E": 1 - p}))
	}
	for _, p := range []float64{0.69, 0.71} {
		add(fmt.Sprintf("decided   causal-newer-source p=%g", p),
			parityDecided(t, true, map[string]float64{"B": p, "E": 1 - p}))
	}
	// Decide, none is the argmax: no link at all.
	add("decided   none E=0.6 D=0.4", parityDecided(t, false, map[string]float64{"E": 0.6, "D": 0.4}))
	return out
}

// parityEvalGolden is the matrix as the code before the gate settings
// answered it, but for the floors below a gate (issue #625).
const parityEvalGolden = `generated topical    conf=0.69 -> -
generated topical    conf=0.7  -> topical 0.7
generated topical    conf=0.71 -> topical 0.71
generated factual    conf=0.69 -> -
generated factual    conf=0.7  -> factual 0.7
generated factual    conf=0.71 -> factual 0.71
generated causal     conf=0.69 -> -
generated causal     conf=0.7  -> causal 0.7
generated causal     conf=0.71 -> causal 0.71
generated supersedes conf=0.69 -> -
generated supersedes conf=0.7  -> supersedes 0.7
generated supersedes conf=0.71 -> supersedes 0.71
generated recurrent  conf=0.79 -> -
generated recurrent  conf=0.8  -> recurrent 0.8
generated recurrent  conf=0.81 -> recurrent 0.81
floored   topical    floor=0    -> -
floored   topical    floor=0.6  -> -
floored   topical    floor=0.75 -> topical 0.75
floored   topical    floor=0.9  -> topical 0.9
floored   factual    floor=0    -> -
floored   factual    floor=0.6  -> -
floored   factual    floor=0.75 -> factual 0.75
floored   factual    floor=0.9  -> factual 0.9
floored   causal     floor=0    -> -
floored   causal     floor=0.6  -> -
floored   causal     floor=0.75 -> causal 0.75
floored   causal     floor=0.9  -> causal 0.9
floored   supersedes floor=0    -> -
floored   supersedes floor=0.6  -> -
floored   supersedes floor=0.75 -> supersedes 0.75
floored   supersedes floor=0.9  -> supersedes 0.9
floored   recurrent  floor=0    -> -
floored   recurrent  floor=0.6  -> -
floored   recurrent  floor=0.75 -> -
floored   recurrent  floor=0.9  -> recurrent 0.9
generated supersedes-older-source conf=0.69 -> -
generated supersedes-older-source conf=0.71 -> topical 0.71
decided   topical    p=0.69 -> -
decided   topical    p=0.7  -> topical 0.7
decided   topical    p=0.71 -> topical 0.71
decided   factual    p=0.69 -> -
decided   factual    p=0.7  -> factual 0.7
decided   factual    p=0.71 -> factual 0.71
decided   causal     p=0.69 -> -
decided   causal     p=0.7  -> causal 0.7
decided   causal     p=0.71 -> causal 0.71
decided   supersedes p=0.69 -> -
decided   supersedes p=0.7  -> supersedes 0.7
decided   supersedes p=0.71 -> supersedes 0.71
decided   supersedes-split A=0.5 D=0.45 E=0.05 -> -
decided   supersedes-older-source p=0.69 -> -
decided   supersedes-older-source p=0.75 -> topical 0.75
decided   causal-newer-source p=0.69 -> -
decided   causal-newer-source p=0.71 -> topical 0.71
decided   none E=0.6 D=0.4 -> -
`

// TestWriteGateParity_Eval pins the evaluation half of the matrix.
func TestWriteGateParity_Eval(t *testing.T) {
	got := strings.Join(parityEvalMatrix(t), "\n") + "\n"
	if got != parityEvalGolden {
		t.Fatalf("write-gate parity moved — got:\n%s\nwant:\n%s", got, parityEvalGolden)
	}
}
