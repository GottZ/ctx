package config

import (
	"slices"
	"testing"
)

// The cosine-scale keys are the two migration 202 names literally (its stamp
// of the settings rows of before): a third key needs its own data step.
func TestCosineScaleKeys(t *testing.T) {
	want := []string{"query.semantic_floor", "recall_check.epsilon"}
	if got := CosineScaleKeys(); !slices.Equal(got, want) {
		t.Fatalf("CosineScaleKeys() = %v, want %v (migration 202 stamps exactly these)", got, want)
	}
	if !IsCosineScale("query.semantic_floor") || IsCosineScale("rerank.blend_weight") || IsCosineScale("no.such.key") {
		t.Error("IsCosineScale answers another set than CosineScaleKeys")
	}
}

// An environment value of a cosine-scale key is reported unless it is unset,
// empty or the default; a value the parser refuses counts as set.
func TestCosineEnvOverrides(t *testing.T) {
	for _, c := range []struct {
		floor, epsilon string
		want           []string
	}{
		{"", "", nil},
		{"0", "0.0", nil},
		{"0.42", "", []string{"CTX_SEMANTIC_FLOOR"}},
		{"", "0.01", []string{"CTX_RECALL_CHECK_EPSILON"}},
		{"not-a-number", "0.01", []string{"CTX_SEMANTIC_FLOOR", "CTX_RECALL_CHECK_EPSILON"}},
	} {
		t.Setenv("CTX_SEMANTIC_FLOOR", c.floor)
		t.Setenv("CTX_RECALL_CHECK_EPSILON", c.epsilon)
		if got := CosineEnvOverrides(); !slices.Equal(got, c.want) {
			t.Errorf("floor %q, epsilon %q: CosineEnvOverrides() = %v, want %v", c.floor, c.epsilon, got, c.want)
		}
	}
}

// TestEnvSets: a key that has no variable, or an empty one, is not set by the environment.
func TestEnvSets(t *testing.T) {
	for value, want := range map[string]bool{"": false, " ": false, "/archive": true} {
		t.Setenv("CTX_ARCHIVE_COLD_DIR", value)
		if got := EnvSets("archive.cold_dir"); got != want {
			t.Errorf("CTX_ARCHIVE_COLD_DIR=%q: %v", value, got)
		}
	}
	for _, key := range []string{"archive.max_bytes", "archive.nothing"} {
		if EnvSets(key) {
			t.Errorf("%s is set by the environment", key)
		}
	}
}
