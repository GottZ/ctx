package promptguard

import "testing"

// TestWindowBudget: the largest window of the rows bounds the ceiling, so a
// small row beside a large one takes nothing from its prompt; a row without a
// window counts with the fallback, and without that the ceiling stands — it
// does not refuse the prompt (ChainRuneBudget, the synthesis' rule) (#745).
func TestWindowBudget(t *testing.T) {
	const ceiling = 30000
	for _, tc := range []struct {
		name     string
		windows  []int
		fallback int
		want     int
	}{
		{"no row", nil, 0, ceiling},
		{"large window", []int{393216}, 0, ceiling},
		{"small window", []int{8192}, 0, 14745},
		{"the largest decides", []int{4096, 8192, 2048}, 0, 14745},
		{"a small row beside one that holds the ceiling", []int{393216, 4096}, 0, ceiling},
		{"none declared", []int{0, -1}, 0, ceiling},
		{"none declared, fallback", []int{0}, 8192, 14745},
		{"a declared one below the fallback", []int{0, 4096}, 8192, 14745},
		{"none declared beside a small one", []int{8192, 0}, 0, ceiling},
	} {
		if got := WindowBudget(tc.windows, tc.fallback, ceiling); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}
