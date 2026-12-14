package goldbench

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/GottZ/ctx/internal/prompts"
)

// Prompt-Fassungen (2026-12-14): -prompts nimmt dasselbe Objekt wie das
// prompts-Feld eines model_map-Eintrags (Body-ID → Fassung,
// prompts.RegisterVariant). Die Achsen, die einen dieser Bodies senden,
// bauen dann exakt das Prompt, das die Produktion einer Zeile mit diesem
// Objekt sendet — dieselben Funktionen, kein Nachbau. So reproduziert ein
// Bench-Lauf eine gemessene Fassung mit dem Produktionscode statt mit einem
// gepatchten Binary.

// Die Bodies, die eine Achse sendet. synthesis rendert v5.2 (die Achse setzt
// PromptVersionV52 fest), daher deren ID.
const (
	promptIDDecideEval = "dream.decideEvalSystemPrompt" // links-decide
	promptIDTranslate  = "llm.translationSystemPrompt"  // translate
	promptIDSynthesis  = "llm.systemPromptV52"          // synthesis
)

// benchPromptIDs sind die Bodies, für die -prompts eine Wirkung hat.
var benchPromptIDs = []string{promptIDDecideEval, promptIDSynthesis, promptIDTranslate}

// promptAxis ist die Achse, die einen Body sendet.
var promptAxis = map[string]string{
	promptIDDecideEval: "links-decide",
	promptIDSynthesis:  "synthesis",
	promptIDTranslate:  "translate",
}

// checkPromptVariantAxes verlangt für jede gewählte Fassung, dass der Lauf die
// Achse fährt, die ihren Body sendet: sonst stempelte der Report eine Fassung,
// die nichts gemessen hat.
func checkPromptVariantAxes(pv map[string]string, axes []string) error {
	ids := make([]string, 0, len(pv))
	for id := range pv {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !slices.Contains(axes, promptAxis[id]) {
			return fmt.Errorf("goldbench: -prompts: %s sendet nur die Achse %s, die dieser Lauf nicht fährt", id, promptAxis[id])
		}
	}
	return nil
}

// PromptVariantStamp ist der Report-Stempel einer gewählten Fassung.
type PromptVariantStamp struct {
	Variant string `json:"variant"`
	Version string `json:"version"`
}

// ParsePromptVariants liest das -prompts-Flag: ein JSON-Objekt Body-ID →
// Fassung. Jede Fassung muss registriert sein, und jeder Body muss einer sein,
// den eine Achse sendet — eine Wahl ohne Wirkung wäre ein Lauf, der etwas
// anderes misst, als sein Aufruf sagt. Leer ⇒ nil (jede Achse sendet den
// Body).
func ParsePromptVariants(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var in map[string]string
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return nil, fmt.Errorf("goldbench: -prompts: kein JSON-Objekt aus Body-ID → Fassung: %w", err)
	}
	if len(in) == 0 {
		return nil, fmt.Errorf("goldbench: -prompts: leeres Objekt — Flag weglassen für die Bodies")
	}
	ids := make([]string, 0, len(in))
	for id := range in {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !slices.Contains(benchPromptIDs, id) {
			return nil, fmt.Errorf("goldbench: -prompts: %q sendet keine Achse (gültig: %s)", id, strings.Join(benchPromptIDs, ", "))
		}
		if _, ok := prompts.LookupVariant(id, in[id]); !ok {
			names := []string{}
			for _, v := range prompts.Variants(id) {
				names = append(names, v.Variant)
			}
			return nil, fmt.Errorf("goldbench: -prompts: %q ist keine Fassung von %s (Fassungen: %s)", in[id], id, strings.Join(names, ", "))
		}
	}
	return in, nil
}

// stampPromptVariants ist der Report-Stempel der Fassungen eines Laufs mit
// -prompts (Name und Version je Body); nil ohne Flag.
func stampPromptVariants(pv map[string]string) map[string]PromptVariantStamp {
	if len(pv) == 0 {
		return nil
	}
	out := make(map[string]PromptVariantStamp, len(pv))
	for id, name := range pv {
		ident, _ := prompts.LookupVariant(id, name)
		out[id] = PromptVariantStamp{Variant: name, Version: ident.Version}
	}
	return out
}
