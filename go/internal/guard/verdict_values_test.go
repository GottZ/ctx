package guard

import "testing"

// TestVerdictValuesMissing: which words of N count as values, and when C
// carries one (issue #674).
func TestVerdictValuesMissing(t *testing.T) {
	for _, tc := range []struct {
		name, n, c string
		want       int
	}{
		{"no values", "Die Schwelle bleibt.", "Der Wert bleibt.", 0},
		{"the same values, reordered and marked up", "Port **8080**, (v1.2.3) am `2026-12-01`; \"7\"!", "am 2026-12-01: v1.2.3 auf Port 8080 7", 0},
		{"C holds more", "0,98", "0,98 und 0,995", 0},
		{"a changed value", "Port 9090", "Port 8080", 1},
		{"counted once each", "9090 9090 9091", "8080", 2},
		{"a changed value that C holds elsewhere", "Lauf 7051, Lauf 7051", "Lauf 7050, Lauf 7051", 1},
		{"C repeats a value more often", "Lauf 7051", "Lauf 7051, Lauf 7051", 0},
		{"two values that changed places", "Port A 9090, Port B 8080", "Port A 8080, Port B 9090", 0},
		{"a value inside another one", "Grenzwert 10", "Grenzwert 100", 1},
		{"a sign", "-5 °C", "5 °C", 1},
		{"a unit", "5% Verlust", "5 Verlust", 1},
		{"a unit beside it", "30 min", "30 s", 0},
		{"a comparison", ">5 s", "<5 s", 1},
		{"another notation", "1.000 Zeilen", "1000 Zeilen", 1},
		{"a point in front", "Faktor .5123", "Faktor 5123", 1},
		{"a comma in front, in brackets", "(,5123)", "(5123)", 1},
		{"a mark behind", "Faktor 5123.", "Faktor (5123),", 0},
		{"an id", "Block 01a28e5b-558c", "Block 01a28e5b-558d", 1},
		{"a version against its prefix", "v5.103.6", "v5.103.66", 1},
		{"other digits", "Regel ②", "Regel 2", 1},
	} {
		if got := VerdictValuesMissing(&VerdictBlock{Content: tc.n}, &VerdictBlock{Content: tc.c}); got != tc.want {
			t.Errorf("%s: %d missing, want %d", tc.name, got, tc.want)
		}
	}
	// The titles are statements too: N's must be carried, C's carries.
	if got := VerdictValuesMissing(&VerdictBlock{Title: "Lauf 7"}, &VerdictBlock{Content: "Lauf 6"}); got != 1 {
		t.Errorf("a value of N's title: %d missing, want 1", got)
	}
	if got := VerdictValuesMissing(&VerdictBlock{Content: "Lauf 7"}, &VerdictBlock{Title: "Lauf 7"}); got != 0 {
		t.Errorf("a value in C's title: %d missing, want 0", got)
	}
	// A title that names a value of its own text needs it in C once.
	if got := VerdictValuesMissing(&VerdictBlock{Title: "Lauf 7", Content: "Lauf 7"}, &VerdictBlock{Title: "Lauf", Content: "Lauf 7"}); got != 0 {
		t.Errorf("a value in N's title and text, once in C: %d missing, want 0", got)
	}
	// A value both titles name says nothing about the texts (a rollback to
	// v5.103.5 is not one to v5.103.6).
	if got := VerdictValuesMissing(&VerdictBlock{Title: "Release v5.103.6", Content: "Rollback auf v5.103.6"},
		&VerdictBlock{Title: "Release v5.103.6", Content: "Rollback auf v5.103.5"}); got != 1 {
		t.Errorf("a changed value that both titles name: %d missing, want 1", got)
	}
}
