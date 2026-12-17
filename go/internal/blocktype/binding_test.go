package blocktype

import (
	"testing"

	"github.com/GottZ/ctx/internal/embedmigration"
)

// The guard thresholds a Set resolves once it is bound to the serving model
// (migration 202). A type's own thresholds count only for the model they
// were set under (GuardPolicy.ThresholdsModel, the registry row's stamp);
// otherwise the serving model's calibration answers — its value for the type,
// else its default. Without a pointer nothing changes: the row's value, else
// the shipped default. A model without calibration resolves to thresholds no
// cosine reaches, and the Set says so (GuardCalibrated).
func TestGuardThresholdsBoundToTheServingModel(t *testing.T) {
	stamped := func(name, model, cfg string) Policy {
		t.Helper()
		p, err := DecodePolicy(name, globalScope, false, false, []byte(cfg))
		if err != nil {
			t.Fatal(err)
		}
		p.Guard.ThresholdsModel = model
		return p
	}
	// "eight" is the model the stamped rows were set under, "next" the one a
	// cutover moves to.
	policies := append(builtinPolicies(),
		stamped("tuned", "eight", `{"v":1,"guard":{"threshold_duplicate":0.95,"threshold_review":0.90}}`),
		stamped("half", "eight", `{"v":1,"guard":{"threshold_duplicate":0.96}}`),
		stamped("unstamped", "", `{"v":1,"guard":{"threshold_duplicate":0.94}}`),
		stamped("archive-import", "", `{"v":1}`),
	)
	set, err := NewSet(policies)
	if err != nil {
		t.Fatal(err)
	}
	f := func(v float64) *float64 { return &v }
	next := &embedmigration.GuardCalibration{
		ThresholdDuplicate: 0.995, ThresholdReview: 0.935,
		Types: map[string]embedmigration.TypeCalibration{
			"issue":          {ThresholdDuplicate: f(0.99), ThresholdReview: f(0.925)},
			"archive-import": {ThresholdReview: f(0.99)},
		},
	}
	eight := ShippedGuardCalibration()

	for _, c := range []struct {
		name      string
		binding   GuardBinding
		typ       string
		dup, rev  float64
		calibrate bool
	}{
		// No pointer: as before 202, stamps or not.
		{"no pointer, default", GuardBinding{}, "knowledge", 0.98, 0.92, true},
		{"no pointer, issue", GuardBinding{}, "issue", 0.97, 0.90, true},
		{"no pointer, stamped row", GuardBinding{}, "tuned", 0.95, 0.90, true},
		{"no pointer, unstamped row", GuardBinding{}, "unstamped", 0.94, 0.92, true},
		{"no pointer, unknown type", GuardBinding{}, "nonexistent", 0.98, 0.92, true},
		// The model the rows were set under: their values, the rest from its
		// calibration.
		{"own model, stamped row", GuardBinding{Model: "eight", Calibration: eight}, "tuned", 0.95, 0.90, true},
		{"own model, half a row", GuardBinding{Model: "eight", Calibration: eight}, "half", 0.96, 0.92, true},
		{"own model, unstamped row", GuardBinding{Model: "eight", Calibration: eight}, "unstamped", 0.98, 0.92, true},
		{"own model, issue", GuardBinding{Model: "eight", Calibration: eight}, "issue", 0.97, 0.90, true},
		// Another model: the rows of the first do not count.
		{"next model, default", GuardBinding{Model: "next", Calibration: next}, "knowledge", 0.995, 0.935, true},
		{"next model, stamped for eight", GuardBinding{Model: "next", Calibration: next}, "tuned", 0.995, 0.935, true},
		{"next model, issue", GuardBinding{Model: "next", Calibration: next}, "issue", 0.99, 0.925, true},
		{"next model, a type's half", GuardBinding{Model: "next", Calibration: next}, "archive-import", 0.995, 0.99, true},
		{"next model, unknown type", GuardBinding{Model: "next", Calibration: next}, "nonexistent", 0.995, 0.935, true},
		// A model without calibration: nothing a cosine reaches.
		{"uncalibrated model", GuardBinding{Model: "next"}, "knowledge", 2, 2, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := set.BindGuard(c.binding)
			dup, rev := b.GuardThresholds(c.typ)
			if dup != c.dup || rev != c.rev {
				t.Errorf("GuardThresholds(%q) = (%v, %v), want (%v, %v)", c.typ, dup, rev, c.dup, c.rev)
			}
			if got := b.GuardCalibrated(); got != c.calibrate {
				t.Errorf("GuardCalibrated = %v, want %v", got, c.calibrate)
			}
			if b.GuardServingModel() != c.binding.Model {
				t.Errorf("GuardServingModel = %q, want %q", b.GuardServingModel(), c.binding.Model)
			}
		})
	}
	// Binding returns a new Set: the shared snapshot keeps answering as
	// before.
	if dup, _ := set.GuardThresholds("tuned"); dup != 0.95 {
		t.Errorf("the unbound snapshot after BindGuard: tuned dup = %v, want 0.95", dup)
	}
}

// NamesGuardThresholds tells a write that sets, changes or clears a type's
// thresholds — the write that binds them to the serving model.
func TestNamesGuardThresholds(t *testing.T) {
	for cfg, want := range map[string]bool{
		`{"v":1}`:                         false,
		`{"v":1,"guard":{"check":false}}`: false,
		`{"v":1,"guard":{"threshold_duplicate":0.99}}`:              true,
		`{"v":1,"guard":{"threshold_review":0.9}}`:                  true,
		`{"v":1,"guard":{"threshold_duplicate":null}}`:              true,
		`{"v":1,"retrieval":{"policy":"excluded"},"guard":null}`:    false,
		`{"v":1,"dream":{"linkable":false},"guard":{"check":true}}`: false,
		``:         false,
		`not json`: false,
	} {
		if got := NamesGuardThresholds([]byte(cfg)); got != want {
			t.Errorf("NamesGuardThresholds(%s) = %v, want %v", cfg, got, want)
		}
	}
}
