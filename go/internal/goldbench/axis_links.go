package goldbench

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/dream"
)

// blockJSON ist die Block-Repräsentation der Gold-Cases (links, recurrence).
type blockJSON struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Category string `json:"category"`
	Updated  string `json:"updated"`
	Content  string `json:"content"`
}

// toBlockInfo baut die dream.BlockInfo eines Gold-Blocks. UpdatedAt trägt
// das updated-Datum; Sensitivity/Scope bleiben leer (der Bench routet nicht).
func (b blockJSON) toBlockInfo() (dream.BlockInfo, error) {
	updated, err := time.Parse("2006-01-02", b.Updated)
	if err != nil {
		return dream.BlockInfo{}, fmt.Errorf("updated %q: %w", b.Updated, err)
	}
	return dream.BlockInfo{
		ID:        b.ID,
		Title:     b.Title,
		Category:  b.Category,
		Content:   b.Content,
		UpdatedAt: updated,
	}, nil
}

// Achse links — mockt die dream-eval-Pipeline
// (internal/dream/evaluate.go, EvaluateRelationships).

type linksInput struct {
	Source     blockJSON   `json:"source"`
	Candidates []blockJSON `json:"candidates"`
}

// blocks sind Quelle und Kandidaten des Falls, wie der Prompt-Bau sie nimmt.
func (in linksInput) blocks() (dream.BlockInfo, []dream.BlockInfo, error) {
	source, err := in.Source.toBlockInfo()
	if err != nil {
		return dream.BlockInfo{}, nil, fmt.Errorf("source: %w", err)
	}
	candidates := make([]dream.BlockInfo, 0, len(in.Candidates))
	for i, cand := range in.Candidates {
		bi, err := cand.toBlockInfo()
		if err != nil {
			return dream.BlockInfo{}, nil, fmt.Errorf("candidate %d: %w", i, err)
		}
		candidates = append(candidates, bi)
	}
	return source, candidates, nil
}

type linksGold struct {
	Links []struct {
		TargetID string `json:"target_id"`
		Type     string `json:"type"`
	} `json:"links"`
}

// axisLinks bildet die …_gated-Werte bei den Schreib-Gates g (axisRegistryFor).
func axisLinks(g dream.WriteGates) axisDef {
	return axisDef{
		name: "links",
		build: func(c *Case) ([]ChatRequest, error) {
			var in linksInput
			if err := decodeInto(c.Input, &in, "links input", c.ID); err != nil {
				return nil, err
			}
			source, candidates, err := in.blocks()
			if err != nil {
				return nil, fmt.Errorf("goldbench: links %s: %w", c.ID, err)
			}
			system, user := dream.BenchBuildEvalPrompt(source, candidates)
			if dream.BenchEvalShown(source, candidates) == 0 {
				// Die Produktion ruft nichts auf, wenn der Prompt keinen
				// Kandidaten zeigt (Quelle über dem Budget oder kein Kandidat
				// daneben, ErrEvalNoRoom, #733): kein Request, scoreLinks
				// wertet den Fall ohne Link.
				return []ChatRequest{}, nil
			}
			return []ChatRequest{{
				System: system,
				User:   user,
				// Sampling wie dream.DreamOptions (evaluate.go:66-73):
				// 0.7 / top_p 0.8 / NumPredict 400. top_k 20 entfällt
				// (OpenAI-API, siehe SamplingOpts-ABWEICHUNG).
				Opts: SamplingOpts{Temperature: 0.7, TopP: 0.8, MaxTokens: 400},
			}}, nil
		},
		score: func(runs []caseRun) (AxisResult, []CaseScore) { return scoreLinks(runs, g) },
	}
}

// scoreLinks setzt den Achsen-Vertrag um:
//   - gold leer  → Output leer = 1, sonst 0;
//   - gold gesetzt → 1.0 bei exaktem (target_id, type)-Treffer irgendeines
//     Gold-Links, 0.5 bei richtigem target mit falschem type, sonst 0.
//
// Zusätzlich die Typ-Konfusionsmatrix gold-Typ → prädizierter Typ; „none"
// steht für „kein Link", „other-target" für einen Link auf ein falsches Ziel.
//
// Bewertet wird, was die Produktion täte (#733): der Prompt zeigt die ersten
// shown Kandidaten (Budget-Pass), und ein Link zu einem nicht gezeigten
// verwirft der Antwortfilter (filterValidCandidates gegen candidateIDs), er
// zählt also nicht. Ohne gezeigten Kandidaten ruft die Produktion nichts auf
// (ErrEvalNoRoom) und schreibt keinen Link; der Fall zählt so, ohne geparste
// Antwort.
//
// Die Primärmetrik liest kein Schreib-Gate. Daneben steht, was die Produktion
// bei den Gates g aus derselben Antwort schriebe (gatedLinks):
// link_score_gated, und auf Paar-Ebene link_precision_gated und
// link_recall_gated neben den Werten ohne Gate, weil link_score überzählige
// Links neben einem Gold-Link nicht bestraft (scoreLinksDecide). Eine nicht
// parsebare Antwort zählt wie in der Primärmetrik 0, auch bei leerem Gold,
// und auf Paar-Ebene als leer.
func scoreLinks(runs []caseRun, g dream.WriteGates) (AxisResult, []CaseScore) {
	var scores, gatedScores []float64
	var hits, gatedHits linkHits
	noBump := func(string, string) {}
	parsed := 0
	confusion := map[string]map[string]int{}
	bump := func(gold, pred string) {
		if confusion[gold] == nil {
			confusion[gold] = map[string]int{}
		}
		confusion[gold][pred]++
	}
	perCase := make([]CaseScore, 0, len(runs))

	for _, r := range runs {
		var gold linksGold
		_ = json.Unmarshal(r.c.Gold, &gold)

		cs := CaseScore{ID: r.c.ID}
		if len(r.reqs) == 0 && len(r.outputs) == 0 {
			// Kein Request gebaut: der Prompt zeigt keinen Kandidaten, die
			// Produktion schreibt keinen Link.
			cs.Score = scoreLinksCase(gold, nil, bump)
			scores = append(scores, cs.Score)
			gatedScores = append(gatedScores, cs.Score)
			hits.add(gold, nil)
			gatedHits.add(gold, nil)
			perCase = append(perCase, cs)
			continue
		}
		out := strings.TrimSpace(firstOutput(r))
		// ABWEICHUNG (links): parseLinks wertet "" als validen Leer-Verdict
		// (parse.go:44) — für den Bench ist ein leerer Output aber „kein
		// Response" (Dry-Run, Transport-Fehler), kein Verdict.
		links, _, err := dream.BenchParseLinks(out)
		if err != nil || out == "" {
			scores = append(scores, 0)
			gatedScores = append(gatedScores, 0)
			hits.add(gold, nil)
			gatedHits.add(gold, nil)
			perCase = append(perCase, cs)
			continue
		}
		parsed++
		cs.Parsed = true
		gated := gatedLinks(r, links, g)
		gatedScores = append(gatedScores, scoreLinksCase(gold, gated, noBump))
		gatedHits.add(gold, gated)
		links = shownLinks(r, links)
		cs.Score = scoreLinksCase(gold, links, bump)
		hits.add(gold, links)
		scores = append(scores, cs.Score)
		perCase = append(perCase, cs)
	}
	return AxisResult{
		N:             len(runs),
		ParseRate:     ratioOrZero(parsed, len(runs)),
		PrimaryMetric: "link_score",
		PrimaryScore:  meanOrZero(scores),
		Secondary: map[string]float64{
			"link_score_gated":     meanOrZero(gatedScores),
			"link_precision":       hits.precision(),
			"link_precision_gated": gatedHits.precision(),
			"link_recall":          hits.recall(),
			"link_recall_gated":    gatedHits.recall(),
		},
		Confusion: confusion,
	}, perCase
}

// gatedLinks sind die Links, die die Produktion bei den Gates g aus der
// Antwort schriebe, mit dem geschriebenen Typ (dream.BenchGeneratedLinks:
// Boden der Typ-only-Antwort, supersedes-Richtung, Antwortfilter, Gate des
// geschriebenen Typs, Hard-Cap, die Paar-Prüfungen des Schreibens).
// Die Richtung liest die Tage der Gold-Blöcke wie die Decide-Achse
// (dateForDirection). Ein Fall ohne lesbare Eingabe (Antwort eines Tests von
// Hand) hat keine Kandidaten und schriebe nichts.
func gatedLinks(r caseRun, links []dream.Link, g dream.WriteGates) []dream.Link {
	var in linksInput
	_ = json.Unmarshal(r.c.Input, &in)
	source, candidates, err := in.blocks()
	if err != nil {
		return nil
	}
	shown := candidates[:dream.BenchEvalShown(source, candidates)]
	dateForDirection(&source, shown)
	return dream.BenchGeneratedLinks(source, shown, links, g, trgmSimilarity)
}

// shownLinks sind die Links einer Antwort, deren Ziel der Prompt des Falls
// zeigte: die ersten dream.BenchEvalShown Kandidaten der Eingabe, wie der
// Antwortfilter der Produktion sie zulässt. Links zu gezeigten Kandidaten
// bleiben, wie sie sind. Ein Lauf ohne gebauten Request (eine Antwort, die
// ein Test von Hand einsetzt) wird ungefiltert gewertet: ohne Request gab es
// keinen Prompt, dessen Antwortfilter gälte.
func shownLinks(r caseRun, links []dream.Link) []dream.Link {
	if len(r.reqs) == 0 {
		return links
	}
	var in linksInput
	_ = json.Unmarshal(r.c.Input, &in)
	source, candidates, err := in.blocks()
	if err != nil {
		return links // unerreichbar: der Bau las dieselbe Eingabe ohne Fehler
	}
	shown := dream.BenchEvalShown(source, candidates)
	ids := make(map[string]bool, shown)
	for _, c := range in.Candidates[:shown] {
		ids[c.ID] = true
	}
	out := make([]dream.Link, 0, len(links))
	for _, l := range links {
		if ids[l.TargetID] {
			out = append(out, l)
		}
	}
	return out
}

// scoreLinksCase bewertet einen geparsten Fall und pflegt die Konfusionsmatrix.
func scoreLinksCase(gold linksGold, links []dream.Link, bump func(gold, pred string)) float64 {
	if len(gold.Links) == 0 {
		if len(links) == 0 {
			bump("none", "none")
			return 1
		}
		bump("none", links[0].Relationship)
		return 0
	}

	best := 0.0
	for _, g := range gold.Links {
		predType := "none"
		if len(links) > 0 {
			predType = "other-target"
		}
		caseScore := 0.0
		for _, l := range links {
			if l.TargetID != g.TargetID {
				continue
			}
			predType = l.Relationship
			if l.Relationship == g.Type {
				caseScore = 1.0
			} else if caseScore < 0.5 {
				caseScore = 0.5
			}
		}
		bump(g.Type, predType)
		if caseScore > best {
			best = caseScore
		}
	}
	return best
}

// Achse recurrence — mockt die dream-recurrence-Pipeline
// (internal/dream/recurrence.go, confirmRecurrence).

type recurrenceInput struct {
	BlockA blockJSON `json:"block_a"`
	BlockB blockJSON `json:"block_b"`
}

type recurrenceGold struct {
	Verdict string `json:"verdict"`
}

// axisRecurrence bildet accuracy_gated bei den Schreib-Gates g
// (axisRegistryFor).
func axisRecurrence(g dream.WriteGates) axisDef {
	return axisDef{
		name: "recurrence",
		build: func(c *Case) ([]ChatRequest, error) {
			var in recurrenceInput
			if err := decodeInto(c.Input, &in, "recurrence input", c.ID); err != nil {
				return nil, err
			}
			source, err := in.BlockA.toBlockInfo()
			if err != nil {
				return nil, fmt.Errorf("goldbench: recurrence %s: block_a: %w", c.ID, err)
			}
			// title_sim kommt in ctx aus PG (pg_trgm, recurrence.go:144) und
			// wird hier strukturgleich nachgerechnet — siehe trgmSimilarity.
			sim := trgmSimilarity(in.BlockA.Title, in.BlockB.Title)
			system, user := dream.BenchBuildRecurrencePrompt(source,
				in.BlockB.ID, in.BlockB.Title, in.BlockB.Content, sim)
			return []ChatRequest{{
				System: system,
				User:   user,
				// Sampling wie der Dream-Loop, der DetectRecurrence dieselben
				// DreamOptions reicht wie EvaluateRelationships
				// (evaluate.go:66-73): 0.7 / top_p 0.8 / NumPredict 400.
				Opts: SamplingOpts{Temperature: 0.7, TopP: 0.8, MaxTokens: 400},
			}}, nil
		},
		score: func(runs []caseRun) (AxisResult, []CaseScore) { return scoreRecurrence(runs, g) },
	}
}

// scoreRecurrence: 3-Klassen-Accuracy (recurrent/supersedes/none) plus
// FP-Rate auf none-Fällen (gold none, Prädiktion recurrent/supersedes).
// Ein Verdict außerhalb der drei Klassen zählt als parsebar, aber falsch —
// exakt wie DetectRecurrence unbekannte Verdicts verwirft (recurrence.go:118).
// accuracy_gated wertet den Verdict, den der Loop bei den Schreib-Gates g
// schriebe: ein recurrent oder supersedes unter seinem Gate zählt als none,
// wie in scoreRecurrenceDecide.
func scoreRecurrence(runs []caseRun, g dream.WriteGates) (AxisResult, []CaseScore) {
	parsed, correct, correctGated := 0, 0, 0
	noneTotal, noneFP := 0, 0
	perCase := make([]CaseScore, 0, len(runs))
	for _, r := range runs {
		var gold recurrenceGold
		_ = json.Unmarshal(r.c.Gold, &gold)
		if gold.Verdict == "none" {
			noneTotal++
		}

		cs := CaseScore{ID: r.c.ID}
		verdict, _, confidence, err := dream.BenchParseRecurrenceResponse(firstOutput(r))
		if err != nil {
			perCase = append(perCase, cs)
			continue
		}
		parsed++
		cs.Parsed = true
		if verdict == gold.Verdict {
			correct++
			cs.Score = 1
		}
		written := verdict
		if (verdict == "recurrent" || verdict == "supersedes") && !dream.BenchRecurrenceGated(verdict, confidence, g) {
			written = "none"
		}
		if written == gold.Verdict {
			correctGated++
		}
		if gold.Verdict == "none" && (verdict == "recurrent" || verdict == "supersedes") {
			noneFP++
		}
		perCase = append(perCase, cs)
	}
	return AxisResult{
		N:             len(runs),
		ParseRate:     ratioOrZero(parsed, len(runs)),
		PrimaryMetric: "accuracy_3class",
		PrimaryScore:  ratioOrZero(correct, len(runs)),
		Secondary: map[string]float64{
			"none_fp_rate":   ratioOrZero(noneFP, noneTotal),
			"accuracy_gated": ratioOrZero(correctGated, len(runs)),
		},
	}, perCase
}
