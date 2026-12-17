package backends

import (
	"strings"
	"testing"
)

// TestExternalEmbedProofBindsTheModel (harrier W1d): the equivalence proof
// lifts the external-embed block for the model it measured, not for the row.
// A confirm rewrites a row's embed roles to to_model and a rollback to
// from_model — not back to an alias the row had — and leaves the proof of
// the earlier model string on the row: from then on the proof speaks for a
// model the row no longer embeds with, and the next write of the row has to
// bring a proof for the model it has.
func TestExternalEmbedProofBindsTheModel(t *testing.T) {
	const alias, from, to = "DGX_embedding_qwen3-8b", "qwen3-embedding-8b", "harrier-oss-v1-0.6b"
	row := func(mm map[string]ModelSpec, proofModel string) Backend {
		b := validBackend()
		b.Host = "https://embed.example.com"
		b.Roles = []string{RoleEmbed, RoleDreamEmbed}
		b.ModelMap = mm
		b.Metadata = map[string]any{"embed_equivalence_verified": true}
		if proofModel != "" {
			b.Metadata["embed_equivalence_proof"] = map[string]any{"model": proofModel, "ref_model": from, "reference": "spark-embed", "min_cosine": 0.997}
		}
		return b
	}
	same := func(m string) map[string]ModelSpec { return map[string]ModelSpec{"default": {Model: m}} }
	for _, tc := range []struct {
		name    string
		b       Backend
		refused bool
	}{
		{"alias with its proof (lonius-embed today)", row(map[string]ModelSpec{"default": {Model: alias}, RoleDreamEmbed: {Model: alias}}, alias), false},
		{"from_model with its proof (hthspark-embed today)", row(same(from), from), false},
		{"the alias row after the rollback: from_model, proof of the alias", row(map[string]ModelSpec{"default": {Model: alias}, RoleEmbed: {Model: from}, RoleDreamEmbed: {Model: from}}, alias), true},
		{"the alias row after the confirm: to_model, proof of the alias", row(map[string]ModelSpec{"default": {Model: alias}, RoleEmbed: {Model: to}, RoleDreamEmbed: {Model: to}}, alias), true},
		{"the from_model row after the confirm: proof of from_model", row(map[string]ModelSpec{"default": {Model: from}, RoleEmbed: {Model: to}}, from), true},
		{"the from_model row after the rollback again", row(map[string]ModelSpec{"default": {Model: from}, RoleEmbed: {Model: from}}, from), false},
		{"dream-embed on another model than the proof", row(map[string]ModelSpec{"default": {Model: alias}, RoleDreamEmbed: {Model: to}}, alias), true},
		{"the flag without a proof stays a statement of its own", row(same(to), ""), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := ValidateBackend(&tc.b)
			var msgs []string
			for _, e := range errs {
				if e.Field == "roles" {
					msgs = append(msgs, e.Message)
				}
			}
			if got := len(msgs) > 0; got != tc.refused {
				t.Fatalf("refused = %v (%v), want %v", got, msgs, tc.refused)
			}
			if tc.refused && !strings.Contains(strings.Join(msgs, " "), "proof") {
				t.Errorf("the refusal does not name the proof: %v", msgs)
			}
		})
	}
}
