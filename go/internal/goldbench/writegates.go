package goldbench

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/GottZ/ctx/internal/dream"
)

// Schreib-Gates der Decide-Achsen (-write-gates): links-decide und
// recurrence-decide werten, was die Produktion schreiben würde, und das hängt
// an den Schreib-Gates dream.decide_min_confidence_*. Die Registry-Defaults
// sind am Modell gemessen, auf dem sie entstanden sind; eine Messung für ein
// anderes Modell braucht dieselbe Achse bei anderen Werten — ohne
// Quelltext-Änderung. Die Namen sind die Einstellungs-Schlüssel selbst, damit
// ein gemessener Wert unverändert in die Einstellungen geht.
//
// Die generierenden Gates (dream.min_confidence_<typ>) nimmt das Flag nicht:
// die Achsen links und recurrence werten die geparste Antwort ohne Gate, ein
// Wert dort hätte keine Wirkung und würde im Report trotzdem stehen. Ihre
// Messung läuft über die Konfidenzen im -dump-outputs-Dump.

// decideGateKeys sind die drei Einstellungen, die -write-gates nimmt, mit dem
// Feld von dream.WriteGates, das sie setzen.
var decideGateKeys = map[string]func(*dream.WriteGates) *float64{
	"dream.decide_min_confidence_link":       func(g *dream.WriteGates) *float64 { return &g.DecideLink },
	"dream.decide_min_confidence_supersedes": func(g *dream.WriteGates) *float64 { return &g.DecideSupersedes },
	"dream.decide_min_confidence_recurrent":  func(g *dream.WriteGates) *float64 { return &g.DecideRecurrent },
}

// generatingGateKeys sind die Einstellungen, die das Flag mit Begründung
// ablehnt statt als unbekannt.
var generatingGateKeys = map[string]bool{
	"dream.min_confidence_topical":    true,
	"dream.min_confidence_factual":    true,
	"dream.min_confidence_causal":     true,
	"dream.min_confidence_supersedes": true,
	"dream.min_confidence_recurrent":  true,
}

// ParseWriteGates liest das -write-gates-Flag: ein JSON-Objekt aus
// Einstellungs-Schlüssel → Wert in [0,1], z. B.
// {"dream.decide_min_confidence_link":0.6}. Nicht genannte Gates bleiben auf
// den Registry-Defaults (dream.DefaultWriteGates). Leer ⇒ nil (Lauf bei den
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
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	g := dream.DefaultWriteGates()
	for _, k := range keys {
		v := in[k]
		field, ok := decideGateKeys[k]
		switch {
		case !ok && generatingGateKeys[k]:
			return nil, fmt.Errorf("goldbench: -write-gates: %s gated den generierenden Pfad — die Achsen links und recurrence werten ohne Gate, der Wert hätte keine Wirkung (messen über -dump-outputs)", k)
		case !ok:
			return nil, fmt.Errorf("goldbench: -write-gates: unbekannter Schlüssel %q (gültig: dream.decide_min_confidence_link, _supersedes, _recurrent)", k)
		case v == nil:
			return nil, fmt.Errorf("goldbench: -write-gates: %s = null ist keine Zahl — Schlüssel weglassen für den Registry-Default", k)
		case !(*v >= 0 && *v <= 1):
			return nil, fmt.Errorf("goldbench: -write-gates: %s = %v liegt nicht in [0,1]", k, *v)
		}
		*field(&g) = *v
	}
	return &g, nil
}

// stampWriteGates ist der Report-Stempel der Decide-Gates eines Laufs mit
// -write-gates (alle drei, auch die auf dem Default); nil ohne Flag.
func stampWriteGates(g *dream.WriteGates) map[string]float64 {
	if g == nil {
		return nil
	}
	out := make(map[string]float64, len(decideGateKeys))
	for k, field := range decideGateKeys {
		gc := *g
		out[k] = *field(&gc)
	}
	return out
}
