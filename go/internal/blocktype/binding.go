package blocktype

import (
	"bytes"
	"encoding/json"
	"sort"

	"github.com/GottZ/ctx/internal/embedmigration"
)

// The guard thresholds and the embedding model they were measured on
// (migration 202).
//
// A duplicate threshold is a cosine, and a cosine means something only in the
// vector space of one model: the same pair of texts lies at 0.98 under one
// model and at 0.995 under the next. The register names the model whose
// vectors the serving column holds (context_embed_models.serving) and carries
// the values measured for a model (calibration).

// ShippedGuardCalibration is what ctx ships for the duplicate guard: the
// thresholds of every type without its own (DefaultThresholdDuplicate,
// DefaultThresholdReview) and those a compiled builtin type sets for itself
// (issue: 0.97 / 0.90). They were measured on qwen3-embedding-8b. Migration
// 202 writes the same numbers as that model's calibration, and as the
// calibration of a model it names the serving one without one: those were
// the values in effect for it. One definition, so the two cannot drift
// (TestMigration202WritesTheShippedGuardThresholds).
func ShippedGuardCalibration() *embedmigration.GuardCalibration {
	c := &embedmigration.GuardCalibration{
		ThresholdDuplicate: DefaultThresholdDuplicate,
		ThresholdReview:    DefaultThresholdReview,
	}
	policies := builtinPolicies()
	sort.Slice(policies, func(i, j int) bool { return policies[i].Name < policies[j].Name })
	for _, p := range policies {
		if p.Guard.ThresholdDuplicate == nil && p.Guard.ThresholdReview == nil {
			continue
		}
		if c.Types == nil {
			c.Types = map[string]embedmigration.TypeCalibration{}
		}
		c.Types[p.Name] = embedmigration.TypeCalibration{
			ThresholdDuplicate: p.Guard.ThresholdDuplicate,
			ThresholdReview:    p.Guard.ThresholdReview,
		}
	}
	return c
}

// GuardBinding is the serving model and its guard calibration, as one guard
// batch, one verdict pass or one verify report reads them
// (embedmigration.ReadServing).
type GuardBinding struct {
	// Model is the model whose vectors the serving column holds; "" = no
	// model is named (no pointer): the thresholds resolve as before 202.
	Model string
	// Calibration is Model's guard calibration; nil = it has none.
	Calibration *embedmigration.GuardCalibration
	// Labels are the embed_model labels whose vectors lie in Model's space:
	// Model itself and the models an equivalence proof measured against it
	// (a proven alias writes into the serving column under its own name).
	// The guard compares only vectors carrying one of them (issue #651,
	// point 1). Empty with a Model set means Model alone.
	Labels []string
	// StaleTypes names the types whose registry row carries another stamp
	// (metadata.embed_model) than this Set's policy for it: the Set was
	// loaded before a write or a swap restamped the row, and which of its
	// thresholds count is not known until it reloads (issue #651, point 11).
	// A consumer decides nothing while it is not empty (GuardTypesCurrent).
	StaleTypes []string
}

// uncalibratedThreshold is what a Set bound to a model without calibration
// resolves every threshold to: above every cosine, so a check against it
// finds neither a duplicate nor a pair to review. The consumers do not get
// that far — they ask GuardCalibrated first and decide nothing — this is the
// floor under a consumer that forgets.
const uncalibratedThreshold = 2.0

// BindGuard returns the Set bound to the serving model: GuardThresholds then
// resolves through b. A new Set sharing every precomputed list; the receiver,
// a snapshot shared with every other holder, is not changed.
func (s *Set) BindGuard(b GuardBinding) *Set {
	c := *s
	c.guard = b
	return &c
}

// GuardCalibrated reports whether the guard may decide on this Set: no model
// is named, or the named one has a calibration. A model without calibration
// never leads to an automatic archive — the guard batch and the verdict pass
// leave their blocks waiting until an operator writes one.
func (s *Set) GuardCalibrated() bool {
	return s.guard.Model == "" || s.guard.Calibration != nil
}

// GuardServingModel is the model the Set is bound to; "" when none is named.
func (s *Set) GuardServingModel() string { return s.guard.Model }

// GuardTypesCurrent reports whether the Set's type stamps are those of the
// registry rows the binding read (GuardBinding.StaleTypes empty). The guard
// batch and the verdict pass decide nothing on a Set that is not current; the
// next tick, after the registry reloaded, decides.
func (s *Set) GuardTypesCurrent() bool { return len(s.guard.StaleTypes) == 0 }

// GuardStaleTypes names the types GuardTypesCurrent found restamped.
func (s *Set) GuardStaleTypes() []string { return s.guard.StaleTypes }

// GuardServingLabels are the embed_model labels of the vectors the guard may
// compare on this Set (GuardBinding.Labels): nil when no model is named — the
// labels play no part then, as before migration 202 —, else the model and
// its proven aliases.
func (s *Set) GuardServingLabels() []string {
	switch {
	case s.guard.Model == "":
		return nil
	case len(s.guard.Labels) == 0:
		return []string{s.guard.Model}
	}
	return s.guard.Labels
}

// GuardUnboundTypes names the types whose own thresholds do not count on this
// Set: set under another model than the bound one (or before any was named).
// Sorted; nil without a named model. For the guard's log line.
func (s *Set) GuardUnboundTypes() []string {
	if s.guard.Model == "" {
		return nil
	}
	var out []string
	for name, p := range s.policies {
		if (p.Guard.ThresholdDuplicate != nil || p.Guard.ThresholdReview != nil) && p.Guard.ThresholdsModel != s.guard.Model {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// NamesGuardThresholds reports whether a type write's config — the request's
// own part, before it is merged over the stored one — names
// guard.threshold_duplicate or guard.threshold_review, with a value or null.
// Such a write sets the thresholds under the serving model and stamps the
// row with it (store.CreateBlockType, store.UpdateBlockType); a write that
// leaves them out keeps the stamp, so changing a damping factor after a
// cutover does not carry another model's thresholds over. A config that is
// not a JSON object names nothing (DecodePolicy refuses it anyway).
func NamesGuardThresholds(raw []byte) bool {
	dup, rev := GuardThresholdNames(raw)
	return dup || rev
}

// GuardThresholdNames reports which of the two thresholds a type write's
// config — the request's own part — names. An update that names one under
// another model than the row was stamped with drops the other from the row
// (store.UpdateBlockType): it was set for that model.
func GuardThresholdNames(raw []byte) (duplicate, review bool) {
	var env struct {
		Guard map[string]json.RawMessage `json:"guard"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&env); err != nil {
		return false, false
	}
	_, duplicate = env.Guard["threshold_duplicate"]
	_, review = env.Guard["threshold_review"]
	return duplicate, review
}
