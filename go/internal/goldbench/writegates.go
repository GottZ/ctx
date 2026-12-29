package goldbench

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dream"
)

// Schreib-Gates eines Laufs (-write-gates): was die Produktion schreiben
// würde, hängt an den Schreib-Gates dream.min_confidence_* (generierende
// Prompts) und dream.decide_min_confidence_* (Decide-Modus). Die
// Registry-Defaults sind am Modell gemessen, auf dem sie entstanden sind; eine
// Messung für ein anderes Modell braucht dieselbe Achse bei anderen Werten —
// ohne Quelltext-Änderung. Die Namen sind die Einstellungs-Schlüssel selbst,
// damit ein gemessener Wert unverändert in die Einstellungen geht oder in die
// gates des model_map-Eintrags der Zeile, die das Modell bedient.
//
// links-decide und recurrence-decide werten bei den Decide-Gates. Die
// generierenden Achsen links und recurrence behalten ihre Primärmetrik auf der
// geparsten Antwort ohne Gate (vergleichbar mit jedem früheren Lauf) und
// nennen daneben, was bei den generierenden Gates geschrieben würde
// (link_score_gated, link_precision_gated, link_recall_gated,
// accuracy_gated).

// ParseWriteGates liest das -write-gates-Flag: ein JSON-Objekt aus
// Einstellungs-Schlüssel → Wert in [0,1], z. B.
// {"dream.min_confidence_topical":0.6}. Nicht genannte Gates bleiben auf den
// Registry-Defaults (dream.DefaultWriteGates). Leer ⇒ nil (Lauf bei den
// Defaults, kein Stempel).
func ParseWriteGates(raw string) (*dream.WriteGates, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	// Zeiger, damit null von 0 zu unterscheiden ist: in float64 dekodiert wäre
	// null das Gate 0, also ein Lauf, der alles durchlässt.
	var in map[string]*float64
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return nil, fmt.Errorf("goldbench: -write-gates: kein JSON-Objekt aus Schlüssel → Zahl: %w", err)
	}
	if len(in) == 0 {
		return nil, fmt.Errorf("goldbench: -write-gates: leeres Objekt — Flag weglassen für die Registry-Defaults")
	}
	g := dream.DefaultWriteGates()
	for _, k := range slices.Sorted(maps.Keys(in)) {
		v := in[k]
		switch {
		case !slices.Contains(backends.WriteGateKeys, k):
			return nil, fmt.Errorf("goldbench: -write-gates: unbekannter Schlüssel %q (gültig: %s)", k, strings.Join(backends.WriteGateKeys, ", "))
		case v == nil:
			return nil, fmt.Errorf("goldbench: -write-gates: %s = null ist keine Zahl — Schlüssel weglassen für den Registry-Default", k)
		case !(*v >= 0 && *v <= 1):
			return nil, fmt.Errorf("goldbench: -write-gates: %s = %v liegt nicht in [0,1]", k, *v)
		}
		g.Set(k, *v)
	}
	return &g, nil
}

// stampWriteGates ist der Report-Stempel der Schreib-Gates eines Laufs mit
// -write-gates (alle, auch die auf dem Default); nil ohne Flag.
func stampWriteGates(g *dream.WriteGates) map[string]float64 {
	if g == nil {
		return nil
	}
	return g.ByKey()
}
