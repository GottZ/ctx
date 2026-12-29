package dream

import (
	"log/slog"
	"math"
	"regexp"
	"sort"
	"time"
)

// uuidPattern validates UUID format for target_id fields.
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// validRelationships defines the allowed relationship types.
var validRelationships = map[string]bool{
	"topical":    true,
	"factual":    true,
	"causal":     true,
	"supersedes": true,
	"recurrent":  true,
}

// supersedesTitleSimThreshold is the pg_trgm similarity floor for V8.
const supersedesTitleSimThreshold = 0.25

// LinkFloorDefault is the registry default of dream.link_floor_confidence
// (pinned equal by a config test) and the floor of a router built without
// config wiring (Router.LinkFloor nil).
const LinkFloorDefault = 0.9

// applyLinkFloor gives every Floored link (the model named a type and no
// confidence — PR #12 drift forms) the operator's confidence for such an
// answer (dream.link_floor_confidence). It then meets the gate of the type it
// is written with like any other link: a gate above the floor says that this
// confidence is not enough, and drops it (issue #625). Before, the link was
// lifted to its gate, so the answer with the least information passed a gate
// an explicit confidence just below it did not, and at a supersedes gate of 1
// it retired its target. Links whose confidence the model emitted are never
// touched.
// Pure function — no I/O, no shared state.
func applyLinkFloor(links []Link, floor float64) []Link {
	for i := range links {
		if links[i].Floored {
			links[i].Confidence = min(floor, 1)
		}
	}
	return links
}

// meetsGate is the one test of a confidence against a write gate, for a link
// and for a recurrence verdict: at least the gate and no more than 1. NaN and
// both infinities fail it at every gate of [0,1].
func meetsGate(confidence, gate float64) bool {
	return confidence >= gate && confidence <= 1
}

// generatedCounts is what finishGeneratedLinks did to one answer, for the
// llmlog row of its call.
type generatedCounts struct {
	downgraded int // supersedes links downgraded for their direction
	valid      int // links the answer filter and the gates left
	capped     int // links over MaxLinksPerCycle
}

// finishGeneratedLinks runs the post-parse steps of the generating link
// evaluation over the links of one answer: the floor of the type-only ones,
// the supersedes direction, the answer filter with the write gates, the hard
// cap. shown are the candidates the prompt showed; a link to any other one is
// no answer. The generating twin of finishDecideLinks, shared with the
// goldbench axis links, so the bench gates what production gates.
//
// Each link meets the gate of the type it is written with (issue #625): a
// supersedes link downgraded for its direction the topical gate, and so a
// factual link between two blocks of one category, which WriteLinks writes as
// topical (coerceCategoryFactual). The categories are the ones the cycle
// read; WriteLinks holds a link to the same gates again (Link.gate) at the
// type its own read of the categories gives it.
func finishGeneratedLinks(source BlockInfo, shown []BlockInfo, links []Link, floor float64, gates WriteGates) ([]Link, generatedCounts) {
	var n generatedCounts
	links = applyLinkFloor(links, floor)
	links, n.downgraded = enforceSupersedesDirection(links, source.CreatedAt, shown)
	category := make(map[string]string, len(shown))
	for _, c := range shown {
		category[c.ID] = c.Category
	}
	for i := range links {
		links[i].gate = gates.generating
	}
	valid := filterValidCandidates(links, blockIDSet(shown), func(l Link) float64 {
		return gates.generating(coerceCategoryFactual(l.Relationship, source.Category, category[l.TargetID]))
	})
	n.valid = len(valid)
	valid, n.capped = applyHardCap(valid, MaxLinksPerCycle)
	return valid, n
}

// blockIDSet is the ids of blocks, the answer filter of an evaluation.
func blockIDSet(blocks []BlockInfo) map[string]bool {
	ids := make(map[string]bool, len(blocks))
	for _, b := range blocks {
		ids[b.ID] = true
	}
	return ids
}

// filterValidCandidates rejects LLM links that fail any of:
//   - target_id not in UUID format (LLM emitted free-text)
//   - target_id not present in the candidate set (LLM hallucinated an ID)
//   - relationship not in validRelationships
//   - confidence > 1.0 or NaN or ±Inf (defensive — JSON unmarshalling never
//     yields NaN/Inf, but malformed Link slices from non-LLM sources are
//     still rejected)
//   - confidence below gate(link), its write gate on the caller's path
//     (WriteGates.generating or WriteGates.decided of the row that answered)
//
// Pure function — no I/O, no shared state.
func filterValidCandidates(links []Link, candidateIDs map[string]bool, gate func(Link) float64) []Link {
	var valid []Link
	for _, l := range links {
		if !uuidPattern.MatchString(l.TargetID) {
			continue
		}
		if !candidateIDs[l.TargetID] {
			continue
		}
		if !validRelationships[l.Relationship] {
			continue
		}
		if !meetsGate(l.Confidence, gate(l)) {
			continue
		}
		valid = append(valid, l)
	}
	return valid
}

// applyTieDistance keeps the anchor (the most confident link) and every link
// whose odds stay within maxOdds of the anchor's odds — the near-ties — and
// drops the rest. Returns the kept links (input order preserved) and the
// number dropped.
//
// Why a distance and not a fixed threshold: the decide-mode link probability
// 1 − P(none) is overconfident (calibration 2026-10-03: the 0.70–0.90 bins hit
// 33–41 %), so no single threshold separates good from weak links, but the
// ranking does (gold link = top-1 in 50/54 cases). Measured on the odds scale
// because the probabilities saturate near 1: 0.97 vs 0.93 looks close yet is
// odds 32 vs 13. Being relative to each block's own anchor, the rule adapts to
// how sharp that block's evidence is — a candidate within the factor is a tie
// and is written, one beyond it is not a tie, whatever its absolute value.
//
// maxOdds <= 0 disables the rule (input returned untouched — routers without
// config wiring keep the pre-rule behaviour byte for byte); 1 keeps the anchor
// and exact ties only.
func applyTieDistance(links []Link, maxOdds float64) ([]Link, int) {
	if maxOdds <= 0 || len(links) < 2 {
		return links, 0
	}
	anchor := links[0].Confidence
	for _, l := range links[1:] {
		anchor = math.Max(anchor, l.Confidence)
	}
	limit := logOdds(anchor) - math.Log(maxOdds)
	out := make([]Link, 0, len(links))
	for _, l := range links {
		// 1e-12 absorbs float noise on exact ties at maxOdds == 1.
		if logOdds(l.Confidence) >= limit-1e-12 {
			out = append(out, l)
		}
	}
	return out, len(links) - len(out)
}

// logOdds is ln(p / (1 − p)), clamped so p = 0 or 1 stays finite.
func logOdds(p float64) float64 {
	const eps = 1e-9
	p = math.Min(math.Max(p, eps), 1-eps)
	return math.Log(p / (1 - p))
}

// applyHardCap caps a link slice to max entries with tier-local
// type-diversity tie-break. Returns the (possibly trimmed) slice and the
// number of dropped entries. Output is confidence-DESC sorted.
//
// Algorithm:
//  1. Sort stable by Confidence DESC.
//  2. Walk equal-confidence tiers. Within each tier, prefer types not yet
//     present in the output, then duplicates of already-picked types. The
//     "seen" set is rebuilt PER TIER from the output — diversity preference
//     applies only at the tie-break boundary; a higher-confidence link is
//     never displaced by a lower-confidence link from a different type.
//  3. Stop when cap is reached.
//
// This addresses the V3 topical-monoculture (86% live) at quantisation tiers
// (qwen3.6 emits {0.7, 0.75, 0.8, 0.85, 0.9, 0.95}) without sacrificing
// confidence ordering. Below cap: input returned untouched.
func applyHardCap(links []Link, max int) ([]Link, int) {
	if len(links) <= max {
		return links, 0
	}
	sort.SliceStable(links, func(i, j int) bool {
		return links[i].Confidence > links[j].Confidence
	})
	out := make([]Link, 0, max)
	i := 0
	for i < len(links) && len(out) < max {
		tierEnd := i + 1
		for tierEnd < len(links) && links[tierEnd].Confidence == links[i].Confidence {
			tierEnd++
		}
		seen := make(map[string]bool, len(out))
		for _, l := range out {
			seen[l.Relationship] = true
		}
		var novel, dup []Link
		for _, l := range links[i:tierEnd] {
			if !seen[l.Relationship] {
				novel = append(novel, l)
				seen[l.Relationship] = true
			} else {
				dup = append(dup, l)
			}
		}
		for _, l := range novel {
			if len(out) >= max {
				break
			}
			out = append(out, l)
		}
		for _, l := range dup {
			if len(out) >= max {
				break
			}
			out = append(out, l)
		}
		i = tierEnd
	}
	return out, len(links) - len(out)
}

// V5/V6 check: drop links to archived targets or different-scope targets.
// Returns (accepted, reason) — reason populated only when not accepted.
func acceptScopeAndArchived(targetScope, sourceScope string, targetArchived bool) (bool, string) {
	if targetArchived {
		return false, "target archived"
	}
	if targetScope != sourceScope {
		return false, "cross-scope"
	}
	return true, ""
}

// V10 coerce: factual edges between same-category blocks are nearly always
// topical ties (Bulk-test 2026-04-21, n=100, 10 iters: +10pp accuracy when
// coerced). factual semantics require SPEC→IMPL direction across categories
// (spec in decisions/reference, impl in projects).
// Returns the (possibly mutated) link relationship.
func coerceCategoryFactual(rel, srcCat, tgtCat string) string {
	if rel == "factual" && srcCat == tgtCat {
		return "topical"
	}
	return rel
}

// V8 check: supersedes requires same category, source meaningfully NEWER than
// target (source = the authoritative replacement), and title similarity ≥
// titleSimThreshold (caller computes via pg_trgm).
//
// Welle 46 Convention-Switch (2026-05-22): direction inverted from
// "source older than target" to "source newer than target", and switched from
// updated_at to created_at. Audit (Sub-Agent 2 Semantic-Stichprobe) found ALL
// 15 supersedes-Links in production inverted relative to natural-language
// semantics ("A supersedes B" → A is the newer authoritative version).
// Migration 042 truncates context_dream_links + resets dream_checked_at; the
// Re-Dream-Pass writes the new corpus under the English convention.
// Downstream consumers (SupersedesMap, filterSuperseded, ApplySupersedes,
// PromoteToCanonical) were aligned with this filter in Welle 46.
func acceptSupersedes(srcCat, tgtCat string, srcCreated, tgtCreated time.Time, titleSim float64) (bool, string) {
	if srcCat != tgtCat {
		return false, "different category"
	}
	if !srcCreated.After(tgtCreated) {
		return false, "source not newer"
	}
	if titleSim < supersedesTitleSimThreshold {
		return false, "low title similarity"
	}
	return true, ""
}

// enforceSupersedesDirection is the post-parse hard-constraint that runs
// after parseLinks but before filterValidCandidates. For every link with
// relationship='supersedes', it requires that the source candidate's timestamp
// is strictly after the target candidate's timestamp.
//
// Welle 46 (2026-05-22): inverted links are DOWNGRADED to 'topical' instead
// of dropped. The reasoning: the LLM emitted a supersedes claim between two
// blocks A and B that ARE related — the relation label is just directionally
// wrong relative to created_at. A swap to "B supersedes A" is not possible at
// this layer because Link only carries TargetID (source is the current dream
// block, fixed by the caller). Dropping the link discards the information
// that A and B are topically connected. Downgrading to 'topical' preserves
// the edge in the graph at the conservative cost of one relationship class:
// 'topical' is the documented fallback per V5 prompt ("when in doubt: topical")
// and matches what coerceCategoryFactual does for same-category factual links.
// Audit-Trail: the returned downgrade count feeds
// entry.Metadata["supersedes_direction_downgraded"] in the caller
// (evaluate.go) so the rate of inversion stays observable. (The caller
// previously measured len(in)-len(out), which is structurally zero since the
// Welle-46 switch from drop to downgrade — the telemetry was dead.)
//
// candidates[].UpdatedAt is used as approximation for CreatedAt because the
// rrf.SearchResult struct only carries UpdatedAt. For the Dream corpus,
// UpdatedAt >= CreatedAt; a link inverted by UpdatedAt is also inverted by
// CreatedAt (exception: blocks updated after creation can flip the inequality;
// rare and conservative). The final created_at check in acceptSupersedes
// (writelinks.go) is the authoritative gate — this is defense in depth.
func enforceSupersedesDirection(links []Link, sourceCreated time.Time, candidates []BlockInfo) ([]Link, int) {
	if len(links) == 0 {
		return links, 0
	}
	candByID := make(map[string]time.Time, len(candidates))
	for _, c := range candidates {
		candByID[c.ID] = c.UpdatedAt
	}
	downgraded := 0
	out := make([]Link, 0, len(links))
	for _, l := range links {
		if l.Relationship == "supersedes" {
			tgtTS, ok := candByID[l.TargetID]
			if !ok {
				// Target not in candidates — filterValidCandidates will drop it later.
				out = append(out, l)
				continue
			}
			if !sourceCreated.After(tgtTS) {
				// Inverted direction → downgrade to topical (conservative: preserves
				// the edge, discards the directional spec-claim). Sub-Agent-2 Audit
				// 2026-05-22 found this is the dominant LLM-error pattern.
				slog.Debug("dream: supersedes downgraded to topical (inverted direction)",
					"target_id", l.TargetID,
					"source_created", sourceCreated,
					"target_updated", tgtTS,
				)
				l.Relationship = "topical"
				downgraded++
			}
		}
		out = append(out, l)
	}
	return out, downgraded
}

// enforceCausalDirection is the decide-mode twin of enforceSupersedesDirection
// for V9: a causal link whose source does not predate its target is
// downgraded to topical instead of being left for WriteLinks to drop.
//
// Why before the tie distance and not only at write time: applyTieDistance
// anchors on the most confident link of the block. A causal anchor that
// acceptCausal rejects later has by then dropped every other link as "not a
// tie" — live 2026-10-04..07, 59 of 899 evaluations (6.6 %) had such an anchor
// and 40 wrote no eval link at all, which books the block inert. 254 of 645
// gated causal decisions pointed the wrong way (39 %). The downgrade keeps the
// edge the model saw and discards only the directional claim, exactly as for
// supersedes.
//
// Candidate CreatedAt is used when set (evaluateRelationshipsDecide loads it
// exactly), else UpdatedAt as the conservative approximation the supersedes
// twin uses; acceptCausal in WriteLinks stays the authoritative gate.
func enforceCausalDirection(links []Link, sourceCreated time.Time, candidates []BlockInfo) ([]Link, int) {
	if len(links) == 0 {
		return links, 0
	}
	candCreated := make(map[string]time.Time, len(candidates))
	for _, c := range candidates {
		ts := c.CreatedAt
		if ts.IsZero() {
			ts = c.UpdatedAt
		}
		candCreated[c.ID] = ts
	}
	downgraded := 0
	for i, l := range links {
		if l.Relationship != "causal" {
			continue
		}
		tgtTS, ok := candCreated[l.TargetID]
		if !ok {
			continue // not a candidate — filterValidCandidates drops it
		}
		if ok, _ := acceptCausal(sourceCreated, tgtTS); !ok {
			links[i].Relationship = "topical"
			downgraded++
		}
	}
	return links, downgraded
}

// V9 check: causal requires source predates target by created_at.
// Pre-Reset-Audit 2026-04-20: LLM invents wrong-direction causal links
// (28% causal-reciprocity in Graph-Topology). Live post-V9: 0% reciprocity,
// 7% wrong-direction (down from 34%).
func acceptCausal(srcCreated, tgtCreated time.Time) (bool, string) {
	if !srcCreated.Before(tgtCreated) {
		return false, "source not older"
	}
	return true, ""
}
