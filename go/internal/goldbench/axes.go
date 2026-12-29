package goldbench

import (
	"encoding/json"
	"fmt"

	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
)

// caseRun ist das Ergebnis der LLM-Calls eines Falls, Input für den Scorer.
// Im Dry-Run bleiben die outputs leere Strings (Parse schlägt fehl,
// parse_rate 0 — der Lauf validiert Daten + Prompt-Bau ohne HTTP).
type caseRun struct {
	c       *Case
	reqs    []ChatRequest // die gebauten Requests (Dump-v2: system/user/params je Slot)
	outputs []string      // ein Eintrag pro ChatRequest der Achse
	usages  []CallUsage   // parallel zu outputs: usage/finish/think_stripped je Request
	// tops (Decide-Achsen): parallel zu outputs die Top-Logprobs des ersten
	// Antwort-Tokens je Request; nil, wenn nicht angefordert oder vom Server
	// nicht geliefert (die Achse wertet das als Fallback-Signal, nie als leere
	// Verteilung).
	tops [][]llm.TokenLogprob
	// samples/samplesUsage (KW4): [Request][Sample] inkl. Sample 0 — nur bei
	// Samples>1 belegt; temp-0-Requests tragen genau ein Element.
	samples      [][]string
	samplesUsage [][]CallUsage
	sampleErr    bool  // mind. ein Sample s>0 gescheitert (Fall unvollständig für den Korpus)
	callErr      error // erster Transport-Fehler (nil im Dry-Run)
	contextErr   bool  // mind. ein Call an der Context-Grenze abgelehnt
	truncated    int   // Calls mit finish_reason "length" (Output-Budget gerissen)
	thinkStrip   int   // Calls mit client-seitig entferntem <think>-Block
}

// CallUsage ist die per-Request-Attribution eines Falls (Dump-v2, design/02
// §3.3): Token-Zählung, finish_reason und das Client-Strip-Signal — heute nur
// aggregiert (runner), ab KW2 je Slot persistiert.
type CallUsage struct {
	Prompt        int    `json:"prompt"`
	Completion    int    `json:"completion"`
	Reasoning     int    `json:"reasoning"`
	Finish        string `json:"finish,omitempty"`
	ThinkStripped bool   `json:"think_stripped"`
	Err           string `json:"err,omitempty"` // Transport-/Server-Fehler dieses Slots
}

// CaseScore ist das per-Case-Ergebnis für den Verbose-Report.
type CaseScore struct {
	ID     string  `json:"id"`
	Parsed bool    `json:"parsed"`
	Score  float64 `json:"score"`
	Note   string  `json:"note,omitempty"`
}

// AxisResult ist das aggregierte Ergebnis einer Achse.
type AxisResult struct {
	N                int                       `json:"n"`
	ParseRate        float64                   `json:"parse_rate"`
	PrimaryMetric    string                    `json:"primary_metric"`
	PrimaryScore     float64                   `json:"primary_score"`
	CI95Low          float64                   `json:"ci95_low"`
	CI95High         float64                   `json:"ci95_high"`
	Secondary        map[string]float64        `json:"secondary,omitempty"`
	Confusion        map[string]map[string]int `json:"confusion,omitempty"` // nur links: gold-Typ → prädizierter Typ
	SilverShare      float64                   `json:"silver_share"`
	LabelQuality     string                    `json:"label_quality"` // "gold" | "silver" (>50 % silver-Cases)
	TransportErrors  int                       `json:"transport_errors"`
	ContextErrors    int                       `json:"context_errors"`           // Fälle, vom Server an der Context-Grenze abgelehnt
	TruncatedOutputs int                       `json:"truncated_outputs"`        // Fälle mit finish_reason "length" (max_tokens gerissen)
	ThinkStripped    int                       `json:"think_stripped,omitempty"` // Fälle mit entferntem <think>-Block
	SampleErrors     int                       `json:"sample_errors,omitempty"`  // Fälle mit gescheitertem Sample s>0 (KW4; Report unberührt, Korpus-Fall unvollständig)
	Prospective      bool                      `json:"prospective,omitempty"`    // Achse ohne echte ctx-Pipeline
	PerCase          []CaseScore               `json:"per_case,omitempty"`
}

// axisDef bindet eine Achse an ihren Prompt-Bau und ihren Scorer.
//
// build liefert die ChatRequests eines Falls (meist 1, sensitivity 2) —
// System-Prompt, User-Prompt und Sampling exakt wie die gemockte Pipeline.
// score konsumiert alle caseRuns der Achse und aggregiert die Metriken;
// parse_rate, silver_share und transport_errors ergänzt der Runner generisch.
type axisDef struct {
	name        string
	prospective bool
	// data ist die Achse, deren Gold-Datei diese Achse liest (leer = name).
	// Varianten-Achsen mit eigener Datei (tagging-v2) lassen es leer; die
	// Decide-Achsen lesen die Gold-Fälle ihrer generierenden Basisachse
	// (links, recurrence) — dieselben Fälle, ein anderer Wire-Pfad.
	data string
	build       func(c *Case) ([]ChatRequest, error)
	score       func(runs []caseRun) (AxisResult, []CaseScore)
}

// axisRegistry mappt Achsen-Namen auf ihre Definition, die Dream-Achsen bei
// den eingebauten Schreib-Gates (Registry-Defaults).
func axisRegistry() map[string]axisDef {
	return axisRegistryFor(dream.DefaultWriteGates(), nil)
}

// axisRegistryFor ist axisRegistry mit den Schreib-Gates g, bei denen die
// Decide-Achsen links-decide und recurrence-decide werten und die
// generierenden Achsen links und recurrence ihre …_gated-Werte bilden
// (Config.WriteGates; ihre Primärmetrik liest kein Gate). pv sind die Prompt-Fassungen eines -prompts-
// Laufs (Body-ID → Fassung, ParsePromptVariants): links-decide, translate und
// synthesis senden die Fassung ihres Bodys, die anderen Achsen sind davon
// unberührt; nil ⇒ jede Achse sendet den Body.
func axisRegistryFor(g dream.WriteGates, pv map[string]string) map[string]axisDef {
	defs := []axisDef{
		axisTemporalBlock(),
		axisTemporalQuery(),
		axisKeywords(),
		axisTagging(),
		axisTitle(),
		axisLinks(g),
		axisRecurrence(g),
		axisSensitivity(),
		axisClusterLabel(),
		axisRerank(),
		axisSynthesis(pv[promptIDSynthesis]),
		axisTranslate(pv[promptIDTranslate]),
		// Prompt-Varianten für den A/B-Test (axis_variants.go) — additiv.
		// rerank-v2 und cluster-label-v2 sind promotet: die Härtungen leben
		// seit dem Härtungs-A/B 2026-08-15 (nemotron35: rerank-parse
		// 0.694→0.778, cluster-parse 0.304→0.391) in den Produktions-Prompts
		// (rrf.rerankHarden, topiclabel.clusterHarden) und damit in den
		// Basis-Achsen rerank und cluster-label.
		axisTaggingV2(),
		axisTitleV2(),
		// Decide-Modus der beiden Dream-Klassifikatoren (axis_decide.go):
		// prospektiv, bis dream.decide_mode promotet ist.
		axisLinksDecide(g, pv[promptIDDecideEval]),
		axisRecurrenceDecide(g),
	}
	m := make(map[string]axisDef, len(defs))
	for _, d := range defs {
		m[d.name] = d
	}
	return m
}

// DataAxis liefert den Namen der Gold-Datei (ohne .jsonl) einer Achse: ihr
// data-Feld, sonst der eigene Name. Unbekannte Achsen bilden auf sich selbst
// ab, damit der Aufrufer seinen „Achse unbekannt"-Fehler unverändert liefert.
func DataAxis(axis string) string {
	if d, ok := axisRegistry()[axis]; ok && d.data != "" {
		return d.data
	}
	return axis
}

// decodeInto dekodiert ein Roh-JSON-Feld in das Achsen-Schema.
func decodeInto(raw []byte, v any, what, id string) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("goldbench: %s %s: %w", what, id, err)
	}
	return nil
}
