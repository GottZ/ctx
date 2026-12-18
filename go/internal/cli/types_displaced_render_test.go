package cli

import (
	"bytes"
	"strings"
	"testing"
)

// TestTypesSetPromisesNothingForValuesThatDidNotMove (issue #660, point 6):
// displaced thresholds that did not move into a calibration
// (moved_to_calibration false) are in none. The view said "after a rollback
// to that model its calibration applies to the type" — also for values
// without a model ("no model"), which have no model to roll back to. It says
// where the values are: named here only, in no calibration.
func TestTypesSetPromisesNothingForValuesThatDidNotMove(t *testing.T) {
	render := func(t *testing.T, displaced string) string {
		t.Helper()
		var out bytes.Buffer
		if err := renderTypesSet(&out, []byte(`{"success":true,"type":{"name":"tuned","source":"global","displaced_thresholds":`+displaced+`}}`)); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	t.Run("without a model", func(t *testing.T) {
		got := render(t, `{"model":"","threshold_duplicate":0.95,"threshold_review":0.9,"moved_to_calibration":false}`)
		if !strings.Contains(got, "displaced thresholds of no model: duplicate 0.95, review 0.9 — named here only, not saved into a calibration") {
			t.Errorf("output: %q", got)
		}
		if strings.Contains(got, "rollback") {
			t.Errorf("output speaks of a rollback for values without a model: %q", got)
		}
	})
	t.Run("of a model, not moved", func(t *testing.T) {
		got := render(t, `{"model":"m-left","threshold_duplicate":0.95,"threshold_review":0.9,"moved_to_calibration":false}`)
		if !strings.Contains(got, "named here only, not saved into its calibration") || strings.Contains(got, "calibration applies") {
			t.Errorf("output: %q; want the values named as kept in no calibration", got)
		}
	})
	t.Run("moved", func(t *testing.T) {
		got := render(t, `{"model":"m-left","threshold_duplicate":0.95,"threshold_review":0.9,"moved_to_calibration":true}`)
		if !strings.Contains(got, "displaced thresholds of m-left: duplicate 0.95, review 0.9 — moved into that model's calibration") {
			t.Errorf("output: %q", got)
		}
	})
}
