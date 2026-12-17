package blocktype

import (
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
