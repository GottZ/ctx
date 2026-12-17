package backends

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
