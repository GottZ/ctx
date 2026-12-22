package promptguard

import "testing"

// TestWindowBudget: the smallest declared window lowers the ceiling; a row
// without one counts with the fallback, and without that says nothing — it
// neither refuses the prompt (ChainRuneBudget, the synthesis' rule) nor
// lifts the bound another row sets (#745).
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
		{"the smallest decides", []int{393216, 4096, 8192}, 0, 7372},
		{"none declared", []int{0, -1}, 0, ceiling},
		{"none declared, fallback", []int{0}, 8192, 14745},
		{"a declared one below the fallback", []int{0, 4096}, 8192, 7372},
		{"none declared beside a small one", []int{0, 8192}, 0, 14745},
	} {
		if got := WindowBudget(tc.windows, tc.fallback, ceiling); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}
