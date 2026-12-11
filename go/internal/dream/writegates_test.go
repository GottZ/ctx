package dream

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/llm"
)

// distinctGates gives every gate its own value, so a lookup that reads the
// wrong field cannot pass by coincidence.
func distinctGates() WriteGates {
	return WriteGates{
		Topical: 0.11, Factual: 0.12, Causal: 0.13, Supersedes: 0.14, Recurrent: 0.15,
		DecideLink: 0.21, DecideSupersedes: 0.22, DecideRecurrent: 0.23,
	}
}

// TestWriteGates_LookupPerTypeAndPath pins which setting gates which type on
// which path. Mutations killed: any swapped case in generating/decided, a
// recurrence lookup that ignores decided, a decided topical/factual/causal
// that reads anything but DecideLink.
func TestWriteGates_LookupPerTypeAndPath(t *testing.T) {
	g := distinctGates()
	for _, tc := range []struct {
		rel                string
		generating, decide float64
	}{
		{"topical", 0.11, 0.21},
		{"factual", 0.12, 0.21},
		{"causal", 0.13, 0.21},
		{"supersedes", 0.14, 0.22},
		{"recurrent", 0.15, 0.23},
		{"bogus", 0, 0},
	} {
		if got := g.generating(tc.rel); got != tc.generating {
			t.Errorf("generating(%s) = %v, want %v", tc.rel, got, tc.generating)
		}
		if got := g.decided(tc.rel); got != tc.decide {
			t.Errorf("decided(%s) = %v, want %v", tc.rel, got, tc.decide)
		}
		if got := g.recurrence(false, tc.rel); got != tc.generating {
			t.Errorf("recurrence(generated, %s) = %v, want %v", tc.rel, got, tc.generating)
		}
		if got := g.recurrence(true, tc.rel); got != tc.decide {
			t.Errorf("recurrence(decided, %s) = %v, want %v", tc.rel, got, tc.decide)
		}
	}
}

// TestWriteGates_RouterResolution pins the nil-router and nil-Gates fallback
// to the built-in gates and that a wired router hands out its own value.
func TestWriteGates_RouterResolution(t *testing.T) {
	var nilRouter *Router
	if nilRouter.writeGates() != DefaultWriteGates() {
		t.Fatal("nil router must gate at the built-in gates")
	}
	if (&Router{}).writeGates() != DefaultWriteGates() {
		t.Fatal("a router without Gates must gate at the built-in gates")
	}
	g := distinctGates()
	if (&Router{Gates: &g}).writeGates() != g {
		t.Fatal("a wired router must gate at its own gates")
	}
}

// TestWriteGates_TwoRoutersDoNotShareGates runs the same answer through two
// routers at once — one with the topical gate lowered under the answer, one
// on the built-in gates — on both evaluation paths. Each keeps its own
// verdict: the gates travel with the router, not through package state.
// Mutation killed: a package-level gate that the last router "sets" (the
// lowered router's gate leaks into the default one, or the other way round).
// Run under -race by the gates.
func TestWriteGates_TwoRoutersDoNotShareGates(t *testing.T) {
	lowered := DefaultWriteGates()
	lowered.Topical = 0.65
	lowered.DecideLink = 0.65

	for _, mode := range []string{DecideModeOff, DecideModeEval} {
		t.Run("decide_mode="+mode, func(t *testing.T) {
			resetDecideIncapable()
			if mode == DecideModeOff {
				mockChatJSON(t, constResp(`[{"target_id":"`+uuidB+`","type":"topical","confidence":0.69}]`))
			} else {
				// Stateless on purpose: decideSeam records its calls in a
				// slice and is not safe for concurrent callers.
				mockChatJSON(t, func(context.Context, string, string, string, *bool, string, string, llm.Options, time.Duration) (*llm.ChatResponse, error) {
					return decideResp(map[string]float64{"D": 0.69, "E": 0.31}), nil
				})
			}
			const rounds = 20
			var wg sync.WaitGroup
			counts := make([][2]int, rounds)
			for i := 0; i < rounds; i++ {
				for j, gates := range []*WriteGates{&lowered, nil} {
					wg.Add(1)
					go func(i, j int, gates *WriteGates) {
						defer wg.Done()
						r := newTestRouter()
						r.DecideMode = mode
						r.Gates = gates
						links, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(),
							paritySource(false), []BlockInfo{parityCand()})
						if err != nil {
							t.Errorf("evaluate: %v", err)
							return
						}
						counts[i][j] = len(links)
					}(i, j, gates)
				}
			}
			wg.Wait()
			for i, c := range counts {
				if c[0] != 1 || c[1] != 0 {
					t.Fatalf("round %d: lowered router wrote %d links (want 1), default router %d (want 0)", i, c[0], c[1])
				}
			}
		})
	}
}
