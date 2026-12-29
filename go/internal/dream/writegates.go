package dream

import "github.com/GottZ/ctx/internal/backends"

// WriteGates are the strength gates on the write side of the dream pipeline:
// a link or recurrence verdict whose confidence is below the gate of its type
// is not handed to WriteLinks. They are the dream.min_confidence_* and
// dream.decide_min_confidence_* settings, read by the caller that builds the
// router (scheduler: per iteration, so the keys are hot) and carried by the
// router into the cycle — never package state, so a changed setting takes
// effect at the next cycle and two routers with different gates do not see
// each other's. A row of role dream can set its own for the model it serves
// (forRow).
//
// The two paths have their own gates because they gate different numbers.
// The generating prompts report a confidence of their own, whose scale is a
// property of the model that writes it: the built-in values were measured on
// qwen3.6 (Session 24, 2026-04-23: factual lowered from 0.9 to 0.7 — on the V5
// prompt full_agree averaged 0.87 against wrong_type 0.85, so the 0.9 gate
// dropped two correct links and no wrong type; Welle 38b, 2026-05-06:
// recurrent one quantisation step higher, the Phase-2 classification has
// more error modes). The decide path reads a probability off the first
// token's top-logprobs, calibrated differently (calibration 2026-10-03: the
// 0.70–0.90 bins hit 33–41 %), so retuning the generating gates for a model
// that reports lower must not move the decide gates, and the other way round.
//
// The value that retires a superseded block is NOT one of these: WriteLinks
// hands supersedes targets to store.ReconcileSupersedesTargets, which makes a
// target a snapshot only at a weighted confidence ≥ 0.7 of its own
// (store.SupersedesSnapshotConfidence), and the query side reads a guessed
// supersedes only at raw_confidence ≥ 0.7 (SupersedesMap). A lowered
// supersedes write gate writes the link without either.
type WriteGates struct {
	// Topical, Factual, Causal, Supersedes and Recurrent gate the model's
	// self-reported confidence of a generated link (link evaluation) or a
	// generated recurrence verdict (recurrent, supersedes) of that type.
	Topical    float64
	Factual    float64
	Causal     float64
	Supersedes float64
	Recurrent  float64
	// DecideLink gates a decided topical, factual or causal link on its
	// confidence 1 − P(none) — one number for the three, because the
	// confidence is the same quantity whatever the argmax type is
	// (decisionToLink). A decided link exists only while none is not the
	// argmax, so its confidence is above 0.5 and a gate below 0.5 cannot bind.
	DecideLink float64
	// DecideSupersedes gates a decided supersedes link (link evaluation) or
	// verdict (recurrence confirm) on P(supersedes) itself, not on 1 −
	// P(none): it is the one relationship that can retire its target.
	DecideSupersedes float64
	// DecideRecurrent gates a decided recurrent verdict on 1 − P(none). Its
	// built-in 0.5 replaced the generating 0.8 on this path only: that gate
	// was tuned to a self-reported confidence that sits at 0.85–0.95 whatever
	// the pair looks like, so it never bit; on the read probability the same
	// number cut 22 % of true recurrents (goldbench recurrence, 96 cases:
	// gated accuracy 0.823 at 0.8 vs 0.885 at 0.5, none-FP 0.0 at every
	// threshold — the largest 1 − P(none) among gold-none pairs is 0.07).
	// 0.5 is where none stops being the more likely answer; below it the
	// argmax rule already writes no verdict (decisionToRecurrenceVerdict), so
	// a lower gate cannot bind. The margin is safe here and not for link
	// evaluation because Phase 1 already requires a shared temporal value and
	// title similarity above 0.5: the pair prior is high and the
	// none-probability sharply bimodal.
	DecideRecurrent float64
}

// DefaultWriteGates returns the built-in gates: the registry defaults of the
// eight gate settings (pinned equal by a config test), and the gates of every
// router built without config wiring (Router.Gates nil — tests, callers
// predating the settings, the bench without a -write-gates flag).
func DefaultWriteGates() WriteGates {
	return WriteGates{
		Topical:          0.7,
		Factual:          0.7,
		Causal:           0.7,
		Supersedes:       0.7,
		Recurrent:        0.8,
		DecideLink:       0.7,
		DecideSupersedes: 0.7,
		DecideRecurrent:  0.5,
	}
}

// field is the gate of the setting key, nil for any other key. The keys are
// the settings' own (backends.WriteGateKeys), so a measured value goes
// unchanged into the settings, a row or a bench flag.
func (g *WriteGates) field(key string) *float64 {
	switch key {
	case "dream.min_confidence_topical":
		return &g.Topical
	case "dream.min_confidence_factual":
		return &g.Factual
	case "dream.min_confidence_causal":
		return &g.Causal
	case "dream.min_confidence_supersedes":
		return &g.Supersedes
	case "dream.min_confidence_recurrent":
		return &g.Recurrent
	case "dream.decide_min_confidence_link":
		return &g.DecideLink
	case "dream.decide_min_confidence_supersedes":
		return &g.DecideSupersedes
	case "dream.decide_min_confidence_recurrent":
		return &g.DecideRecurrent
	default:
		return nil
	}
}

// Set gives the gate of the setting key the value v; false for a key that is
// no gate.
func (g *WriteGates) Set(key string, v float64) bool {
	f := g.field(key)
	if f == nil {
		return false
	}
	*f = v
	return true
}

// ByKey is every gate under its setting key.
func (g WriteGates) ByKey() map[string]float64 {
	out := make(map[string]float64, len(backends.WriteGateKeys))
	for _, key := range backends.WriteGateKeys {
		out[key] = *g.field(key)
	}
	return out
}

// forRow is g with the gates the row that answered sets for its model
// (model_map entry of role dream, backends.WriteGateOverrides): a confidence
// is on the scale of the model that reports it, and the rows of one chain can
// serve different models — a fallback, a tenant's own backend (issue #625). A
// row that sets none, and every gate it does not name, keeps g's.
func (g WriteGates) forRow(served *backends.Backend) WriteGates {
	if served == nil {
		return g
	}
	for key, v := range served.ModelFor(backends.RoleDream).Gates {
		g.Set(key, v)
	}
	return g
}

// generating is the gate of a generated link or verdict of type rel. An
// unknown type gets 0; validRelationships rejects it before any gate is read.
func (g WriteGates) generating(rel string) float64 {
	switch rel {
	case "topical":
		return g.Topical
	case "factual":
		return g.Factual
	case "causal":
		return g.Causal
	case "supersedes":
		return g.Supersedes
	case "recurrent":
		return g.Recurrent
	default:
		return 0
	}
}

// decided is the gate of a decided link or verdict of type rel. A decided
// link that a direction check downgraded to topical keeps the confidence it
// was decided with and meets the link gate, as it always did.
func (g WriteGates) decided(rel string) float64 {
	switch rel {
	case "topical", "factual", "causal":
		return g.DecideLink
	case "supersedes":
		return g.DecideSupersedes
	case "recurrent":
		return g.DecideRecurrent
	default:
		return 0
	}
}

// recurrence is the gate the DetectRecurrence loop applies to one verdict:
// the decide gates for a decided verdict, the generating ones for a
// generated verdict — a decide-capable chain that fell back to the
// generating prompt for a pair answers in the generating scale.
func (g WriteGates) recurrence(decided bool, verdict string) float64 {
	if decided {
		return g.decided(verdict)
	}
	return g.generating(verdict)
}

// defaultGenerating is the built-in generating gate of rel: the parser's
// provisional confidence of a link named without a strength signal (Floored),
// which applyLinkFloor replaces with the configured floor before any gate
// reads it. Kept at the built-in value so parseLinks — and BenchParseLinks on
// top of it — answer exactly what they answered before the gates were
// settings.
func defaultGenerating(rel string) float64 {
	return DefaultWriteGates().generating(rel)
}
