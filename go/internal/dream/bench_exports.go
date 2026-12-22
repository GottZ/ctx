// bench_exports.go — Bench-Export-Shims für ctx-goldbench.
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
//
// Diese Datei enthält AUSSCHLIESSLICH exportierte Accessoren auf unexportierte
// Prompts, Builder und Parser dieses Pakets, damit der Benchmark-Harness
// (internal/goldbench, cmd/ctx-goldbench) die echten ctx-Prompts byte-identisch
// abspielen und die echten Parser nutzen kann. Kein Verhaltens-Diff, keine
// Signaturänderung an Bestehendem. Gebaut wird an der Decke der Pipeline: das
// Prompt einer Zeile, deren Fenster sie fasst (Router.promptBudget, #745).
//
// Source: https://github.com/GottZ/ctx
package dream

import (
	"slices"

	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
)

// BenchTemporalValidationPrompt liefert den System-Prompt der
// dream-temporal-Pipeline (validate_temporal.go:40).
func BenchTemporalValidationPrompt() string { return temporalValidationPrompt }

// BenchBuildTemporalReviewPrompt baut den User-Prompt der dream-temporal-
// Pipeline (validate_temporal.go:216).
func BenchBuildTemporalReviewPrompt(block *BlockInfo) string {
	return buildTemporalReviewPrompt(block)
}

// BenchParseTemporalReview parst eine Phase-2-Antwort wie die dream-temporal-
// Pipeline (validate_temporal.go, parseTemporalReview) — inklusive der
// Fence-Toleranz über llm.StripJSONFence. Der Harness darf diese Antwort nicht
// selbst dekodieren: eine eigene Kopie driftet, sobald der Produktions-Parser
// sich ändert (so geschehen mit der Fence-Toleranz, entdeckt 2026-09-18).
func BenchParseTemporalReview(raw string) (*TemporalReview, error) {
	return parseTemporalReview(raw)
}

// BenchKeywordSystemPrompt liefert den System-Prompt der dream-keywords-
// Pipeline (keywords.go:35).
func BenchKeywordSystemPrompt() string { return keywordSystemPrompt }

// BenchBuildKeywordPrompt baut den User-Prompt der dream-keywords-Pipeline
// (keywords.go:150).
func BenchBuildKeywordPrompt(title, content string) string {
	return buildKeywordPrompt(title, content)
}

// BenchParseKeywords parst eine Keyword-Antwort wie die dream-keywords-
// Pipeline (parseKeywords); das Format-Token der Antwort verwirft er.
func BenchParseKeywords(raw string) ([]string, error) {
	kws, _, err := parseKeywords(raw)
	return kws, err
}

// BenchBuildEvalPrompt baut System- und User-Prompt der dream-eval-Pipeline
// (evaluate.go:210) — inklusive promptguard-Nonce, exakt wie in Produktion.
func BenchBuildEvalPrompt(source BlockInfo, candidates []BlockInfo) (system, user string) {
	return buildEvalPrompt(source, candidates)
}

// BenchEvalShown ist die Zahl der Kandidaten, die der dream-eval-Prompt für
// source und candidates zeigt: die ersten so vielen der übergebenen
// (Budget-Pass, #733), so wie der Pass selbst sie zählt (evalPrompt), nicht
// aus dem Prompt-Text gelesen. Die IDs gehen roh in den Prompt, und ein
// Gold-Fall trägt beliebige: eine ID mit `kind="candidate"` zählte als ein
// gezeigter Kandidat mehr (#745). Die Zahl hängt nicht an der Nonce: der Pass
// misst Runen, und jede Nonce ist gleich lang (promptguard.NewNonce). 0: der
// Prompt zeigt keinen Kandidaten, die Produktion ruft das Modell nicht auf
// (ErrEvalNoRoom), und eine Antwort zu einem nicht gezeigten Kandidaten
// verwirft ihr Antwortfilter (buildEvalRequest, candidateIDs).
func BenchEvalShown(source BlockInfo, candidates []BlockInfo) int {
	_, _, shown, _ := evalPrompt(promptguard.NewNonce(), source, candidates, promptguard.BudgetDreamEval)
	return shown
}

// BenchParseLinks parst eine dream-eval-Antwort mit allen produktiven
// Drift-Formen (parse.go:40). Rückgabe wie parseLinks: (links, format, err).
func BenchParseLinks(raw string) ([]Link, string, error) { return parseLinks(raw) }

// BenchGeneratedLinks bildet die geparsten Links einer dream-eval-Antwort auf
// die Links ab, die eine Zeile mit den Schreib-Gates gates schriebe, jeder mit
// dem geschriebenen Typ: die Post-Parse-Schritte der Evaluation
// (finishGeneratedLinks, Registry-Boden LinkFloorDefault für Typ-only-
// Antworten), danach die Prüfungen aus WriteLinks, die ein Blockpaar allein
// entscheidet (V10 factual einer Kategorie → topical, V8 supersedes, V9
// causal). titleSim rechnet die Titel-Ähnlichkeit, die V8 in PG liest. Scope,
// Archiv, Typ-Policy, Zyklen und Text-Bindung hängen an der Datenbank und
// fehlen. shown sind die Kandidaten, die der Prompt zeigt (BenchEvalShown).
// links bleibt, wie es ist.
func BenchGeneratedLinks(source BlockInfo, shown []BlockInfo, links []Link, gates WriteGates, titleSim func(a, b string) float64) []Link {
	kept, _ := finishGeneratedLinks(source, shown, slices.Clone(links), LinkFloorDefault, gates)
	target := make(map[string]BlockInfo, len(shown))
	for _, c := range shown {
		target[c.ID] = c
	}
	for i := range kept {
		kept[i].Relationship = coerceCategoryFactual(kept[i].Relationship, source.Category, target[kept[i].TargetID].Category)
	}
	return slices.DeleteFunc(kept, func(l Link) bool {
		t := target[l.TargetID]
		ok := true
		switch l.Relationship {
		case "supersedes":
			// UpdatedAt, das enforceSupersedesDirection liest: Gold-Blöcke
			// nennen einen Tag, und zwei desselben Tages haben keine Ordnung
			// (goldbench dateForDirection).
			ok, _ = acceptSupersedes(source.Category, t.Category, source.CreatedAt, t.UpdatedAt, titleSim(source.Title, t.Title))
		case "causal":
			ok, _ = acceptCausal(source.CreatedAt, t.CreatedAt)
		}
		return !ok
	})
}

// BenchBuildRecurrencePrompt baut System- und User-Prompt der
// dream-recurrence-Pipeline (recurrence.go:235). Der interne Typ
// recurrenceCandidate ist aus einem Gold-Case nicht direkt konstruierbar,
// deshalb nimmt der Shim seine Felder einzeln entgegen und reicht sie
// unverändert durch — der Prompt-Bau selbst bleibt das Original.
func BenchBuildRecurrencePrompt(source BlockInfo, targetID, targetTitle, targetText string, titleSim float64) (system, user string) {
	return buildRecurrencePrompt(source, recurrenceCandidate{
		TargetID:    targetID,
		TargetTitle: targetTitle,
		TargetText:  targetText,
		TitleSim:    titleSim,
	})
}

// BenchParseRecurrenceResponse parst eine dream-recurrence-Antwort
// (recurrence.go:254). Der interne Typ recurrenceVerdict bleibt unexportiert;
// der Shim gibt seine Felder einzeln zurück.
func BenchParseRecurrenceResponse(raw string) (verdict, pattern string, confidence float64, err error) {
	v, err := parseRecurrenceResponse(raw)
	return v.Verdict, v.Pattern, v.Confidence, err
}

// BenchRecurrenceGated meldet, ob der DetectRecurrence-Loop einen generierten
// Verdict (recurrent, supersedes) bei den Schreib-Gates gates schreibt.
func BenchRecurrenceGated(verdict string, confidence float64, gates WriteGates) bool {
	return meetsGate(confidence, gates.recurrence(false, verdict))
}

// Decide-Modus (2026-09-20): Shims für die goldbench-Achsen links-decide und
// recurrence-decide, damit die Achse exakt die Produktions-Abbildung misst.

// BenchBuildDecideEvalPromptVariant baut das paarweise Decide-Prompt der
// dream-eval-Pipeline (decide_eval.go, buildDecideEvalPrompt) — inklusive
// Nonce, exakt wie in Produktion — mit der Fassung variant des Bodys
// (prompts.RegisterVariant, "" = der Body selbst): das Prompt, das die
// Produktion einer Zeile sendet, die diese Fassung in model_map prompts
// wählt. ok=false, wenn der Body die Fassung nicht hat. nonce ist die Nonce
// der Decide-Serie: alle Kandidaten eines Quellblocks teilen sie, wie in
// evaluateRelationshipsDecide.
func BenchBuildDecideEvalPromptVariant(source, cand BlockInfo, variant, nonce string) (system, user string, ok bool) {
	system, user, v, _ := buildDecideEvalPrompt(source, cand, nonce, promptguard.BudgetDreamEval)
	if variant == "" {
		return system, user, true
	}
	system, ok = v.Systems[variant]
	return system, user, ok
}

// BenchDecideLinkLabels liefert das Antwort-Vokabular des Decide-Eval-Prompts
// in Prompt-Reihenfolge (A..E), für llm.DecideChoice.
func BenchDecideLinkLabels() []string { return append([]string(nil), decideLinkLabels...) }

// BenchDecideLinks bildet je Kandidat die Entscheidung auf höchstens einen
// Link ab (decisionToLink) und fährt danach dieselben Post-Parse-Constraints
// wie die Produktion (finishDecideLinks: supersedes-Richtung, Kandidatenfilter
// mit Typ-Gate, Tie-Distanz, Hard-Cap). decisions ist parallel zu candidates;
// ein Nil-Eintrag (Fallback-Signal) ergibt keinen Link. tieOdds ist
// dream.decide_tie_odds (≤ 0 = Regel aus). gates sind die Schreib-Gates des
// Laufs — DefaultWriteGates() sind die Registry-Defaults, eine Messung mit
// anderen Werten reicht sie herein (ctx-goldbench -write-gates); gelesen
// werden, wie in der Produktion, die Decide-Gates (gates.decided).
func BenchDecideLinks(source BlockInfo, candidates []BlockInfo, decisions []*llm.Decision, tieOdds float64, gates WriteGates) []Link {
	links := make([]Link, 0, len(candidates))
	for i, c := range candidates {
		if i >= len(decisions) || decisions[i] == nil {
			continue
		}
		if l, ok := decisionToLink(c.ID, *decisions[i]); ok {
			l.gate = gates.decided
			links = append(links, l)
		}
	}
	return finishDecideLinks(source, candidates, links, tieOdds)
}

// BenchDecideLinkArgmax liefert den Relationship-Typ der Entscheidung ohne
// Gate ("none" für die No-Link-Antwort) — die Rohsicht neben der gegateten.
func BenchDecideLinkArgmax(d llm.Decision) string {
	if l, ok := decisionToLink("", d); ok {
		return l.Relationship
	}
	return "none"
}

// BenchBuildDecideRecurrencePrompt baut das Decide-Prompt des Recurrence-
// Confirms (decide_recurrence.go), Felder wie BenchBuildRecurrencePrompt.
//
// nonce ist die Nonce der Decide-Serie des Quellblocks (confirmRecurrences).
func BenchBuildDecideRecurrencePrompt(source BlockInfo, targetID, targetTitle, targetText string, titleSim float64, nonce string) (system, user string) {
	system, user, _ = buildDecideRecurrencePrompt(source, recurrenceCandidate{
		TargetID: targetID, TargetTitle: targetTitle, TargetText: targetText, TitleSim: titleSim,
	}, nonce, promptguard.BudgetDreamEval)
	return system, user
}

// BenchDecideRecurrenceLabels liefert das Antwort-Vokabular (A..C).
func BenchDecideRecurrenceLabels() []string {
	return append([]string(nil), decideRecurrenceLabels...)
}

// BenchDecideRecurrenceVerdict bildet die Entscheidung auf (verdict,
// confidence) ab wie decisionToRecurrenceVerdict; gated meldet, ob der
// DetectRecurrence-Loop bei den Schreib-Gates gates den Verdict schreiben
// würde (Decide-Gates: dream.decide_min_confidence_recurrent auf 1−P(none),
// dream.decide_min_confidence_supersedes auf P(supersedes); "none" ist nie
// ein Link).
func BenchDecideRecurrenceVerdict(d llm.Decision, gates WriteGates) (verdict string, confidence float64, gated bool) {
	v := decisionToRecurrenceVerdict(d)
	switch v.Verdict {
	case "recurrent", "supersedes":
		return v.Verdict, v.Confidence, meetsGate(v.Confidence, gates.recurrence(true, v.Verdict))
	default:
		return v.Verdict, v.Confidence, false
	}
}

// BenchBuildGuardVerdictPrompt baut System- und User-Prompt eines
// guard-verdict-Aufrufs (askVerdict, guardVerdictPrompt samt Budget-Pass,
// #733) aus dem Paar in der Reihenfolge nFirst (N vor C) mit der Nonce des
// Aufrufs — die Form, in der das Aufrufarchiv (#677) die Eingaben des
// Urteils festhält, in der gemessenen Form (jeder Inhalt bis
// guardVerdictContentCap, #674). Der User-Prompt ist "", wenn das Paar nicht ins Budget
// passt (askVerdict fragt dann nicht).
func BenchBuildGuardVerdictPrompt(n, c *guard.VerdictBlock, nFirst bool, nonce string) (system, user string) {
	system, user, _, _ = guardVerdictPrompt(n, c, nFirst, nonce, false, promptguard.BudgetGuardVerdict)
	return system, user
}
