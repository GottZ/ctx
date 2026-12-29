package backends

import "fmt"

// EquivalenceProvenAs reads the equivalence proof of b (the probe's
// metadata.embed_equivalence_proof, behind embed_equivalence_verified) for
// model: the model the proof measured model against (ref_model), and ok when
// the proof is verified and names model as the model it measured. A proof
// holds for the pair it names and for no other: a confirm rewrites the row's
// embed roles to to_model and a rollback to from_model (not to an alias the
// row had before), and the proof of the earlier model string stays on the
// row — it says nothing about the model the row embeds with afterwards
// (harrier W1d). A row with the flag and without a proof has nothing to read
// (ok false).
func (b *Backend) EquivalenceProvenAs(model string) (ref string, ok bool) {
	if verified, _ := b.Metadata["embed_equivalence_verified"].(bool); !verified || model == "" {
		return "", false
	}
	proof, _ := b.Metadata["embed_equivalence_proof"].(map[string]any)
	if measured, _ := proof["model"].(string); measured != model {
		return "", false
	}
	ref, _ = proof["ref_model"].(string)
	return ref, ref != ""
}

// unboundEquivalenceProof refuses each embed role of a verified external row
// whose model the row's equivalence proof does not name (EquivalenceProvenAs):
// the proof lifts the external-embed block for the model it measured, not
// for the row. After a confirm (roles on to_model) or a rollback (roles on
// from_model, also where the row had an alias before) the next write of such
// a row brings a proof for the model it has, or names the proven model
// again; a row that served from_model before the confirm holds its proof
// again after the rollback. A row that names the model differently under its
// two embed roles — one the proven name, one the model itself — has one proof
// for two names (issue #653, point 2): it is written with the proven name
// under both. The flag without a proof object is a server-
// admin's statement of its own (handler checkEmbedEquivalenceClaim) and is
// read as before: there is no model to bind it to.
func unboundEquivalenceProof(b *Backend) []FieldError {
	proof, ok := b.Metadata["embed_equivalence_proof"].(map[string]any)
	if !ok {
		return nil
	}
	measured, _ := proof["model"].(string)
	var errs []FieldError
	for _, role := range []string{RoleEmbed, RoleDreamEmbed} {
		if !b.HasRole(role) {
			continue
		}
		m := b.embedRoleModel(role)
		if _, ok := b.EquivalenceProvenAs(m); !ok {
			errs = append(errs, FieldError{"roles", fmt.Sprintf(
				"role %s embeds with %q, but the equivalence proof on this external backend was measured for %q (against %v) — a proof holds for the model it names; "+
					"re-run the equivalence probe (backend-test probe embed-equivalence) for %q, or serve %q under this role (one proof covers both embed roles when both name its model)",
				role, m, measured, proof["ref_model"], m, measured)})
		}
	}
	return errs
}

// embedRoleModel is the model a call under an embed role would use on b
// (role → "default" → F1 Model field), the resolution the equivalence probe
// names its candidate's model by.
func (b *Backend) embedRoleModel(role string) string {
	if spec := b.ModelFor(role); spec.Model != "" {
		return spec.Model
	}
	return b.ModelFor("default").Model
}
