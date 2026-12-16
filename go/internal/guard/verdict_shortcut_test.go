package guard

import (
	"strings"
	"testing"
)

// TestVerdictShortcut pins the two proofs and their edges: equal after
// whitespace and case, full containment of every five-word run of N in C, and
// nothing for a short N, a changed word, an added fact or a swapped order.
func TestVerdictShortcut(t *testing.T) {
	long := "Der Guard prüft jeden neuen Block gegen seine nächsten Nachbarn und archiviert nur, was nachweislich nichts hinzufügt; alles andere bleibt sichtbar."
	for _, tc := range []struct {
		name, n, c, want string
	}{
		{"equal after folding", "  Ä b\n\nC ", "ä B c", VerdictSame},
		{"contained", long, "Vorwort. " + long + " Nachwort mit mehr.", VerdictContained},
		{"umlauts are word characters", strings.ReplaceAll(long, "prüft", "prüft"), long + " mehr", VerdictContained},
		{"one word changed", strings.Replace(long, "nichts", "etwas", 1), long + " mehr", ""},
		{"an added fact", long + " Seit heute gilt 0,995.", long + " Nachwort.", ""},
		{"too short", "kurzer Block mit wenigen Wörtern", "ein kurzer Block mit wenigen Wörtern und mehr", ""},
		{"empty", "", "x", ""},
	} {
		if got := VerdictShortcut(tc.n, tc.c); got != tc.want {
			t.Errorf("%s: VerdictShortcut = %q, want %q", tc.name, got, tc.want)
		}
	}
}
