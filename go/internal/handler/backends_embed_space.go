// The embed space of a backend write (review finding M2). Since migration
// 200 a model's prefixes are its register row's, so the same model under
// another model string — an Ollama tag beside a llama.cpp alias — embeds
// under other prefixes, in another space, without an error. The write of an
// enabled embed row is checked against what the vector column holds.
package handler

import (
	"fmt"
	"net/http"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
)

// checkEmbedSpace judges an enabled row with an embed role (embed,
// dream-embed) before it is written:
//
//   - a _global row whose embed role resolves to another model than the
//     vector column holds (embedmigration.ServingModel: known once a re-embed
//     migration exists) is refused with 422 — it would write that model's
//     space into the column. The legitimate exception is a row proven
//     equivalent to the column's model by the equivalence probe (its proof
//     names that model as reference and the row's model as candidate): an
//     alias of the same model, embedded under the same prefixes. Tenant rows
//     embed their own tenant's blocks and are left to the confirm (M3).
//   - a row whose embed model has no register row, while an enabled row
//     serves a registered model with prefixes of its own, gets a warning: it
//     embeds under the built-in prefixes, which is another space than that
//     model's.
//
// Returns the warning, or false after writing the answer.
func (h *ManageHandler) checkEmbedSpace(w http.ResponseWriter, r *http.Request, b *backends.Backend) (string, bool) {
	if !b.Enabled {
		return "", true
	}
	var models []string // the row's embed models, per role it carries
	var roles []string
	for _, role := range equivEmbedRoles {
		if b.HasRole(role) {
			roles = append(roles, role)
			models = append(models, embedModelFor(b, role))
		}
	}
	if len(roles) == 0 {
		return "", true
	}
	if b.Scope == "" || b.Scope == backends.GlobalScope {
		serving, known, err := embedmigration.ServingModel(r.Context(), h.pool)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
			return "", false
		}
		if known {
			var errs []backends.FieldError
			for i, m := range models {
				if m != serving && !provenEquivalentTo(b, m, serving) {
					errs = append(errs, backends.FieldError{Field: "model_map", Message: fmt.Sprintf(
						"role %s embeds with %q, but the vector column holds %q (the latest re-embed migration) — this row would write another space into it; "+
							"serve %q under that name, or prove the row equivalent to it (backend-test probe embed-equivalence)", roles[i], m, serving, serving)})
				}
			}
			if len(errs) > 0 {
				writeBackendValidation(w, errs)
				return "", false
			}
		}
	}
	reg := h.backendPool.EmbedProfiles()
	prefixed := servedPrefixedModel(h.backendPool.Snapshot(), reg)
	if prefixed == "" {
		return "", true
	}
	for _, m := range models {
		if _, ok := reg[m]; !ok && m != "" {
			return fmt.Sprintf("embed model %q has no register row and embeds under ctx's built-in prefixes, while %q is served with prefixes of its own — "+
				"if this row serves the same model under another name it embeds into another space; register %q with the same prefixes, or serve %q under that name",
				m, prefixed, m, prefixed), true
		}
	}
	return "", true
}

// provenEquivalentTo reports whether b carries the equivalence probe's proof
// that its model m embeds like serving.
func provenEquivalentTo(b *backends.Backend, m, serving string) bool {
	if ok, _ := b.Metadata["embed_equivalence_verified"].(bool); !ok {
		return false
	}
	proof, _ := b.Metadata["embed_equivalence_proof"].(map[string]any)
	ref, _ := proof["ref_model"].(string)
	model, _ := proof["model"].(string)
	return ref == serving && model == m
}

// servedPrefixedModel is a model an enabled row of the snapshot serves under
// an embed role whose register row names prefixes of its own, "" when none.
func servedPrefixedModel(rows []backends.Backend, reg backends.EmbedProfiles) string {
	for i := range rows {
		b := &rows[i]
		if !b.Enabled {
			continue
		}
		for _, role := range equivEmbedRoles {
			if !b.HasRole(role) {
				continue
			}
			m := embedModelFor(b, role)
			if p, ok := reg[m]; ok && (p.QueryPrefix != nil || p.DocumentPrefix != nil) {
				return m
			}
		}
	}
	return ""
}
