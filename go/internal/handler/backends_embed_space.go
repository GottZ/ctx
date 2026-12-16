// The embed space of a backend write (review finding M2). Since migration
// 200 a model's prefixes are its register row's, so the same model under
// another model string — an Ollama tag beside a llama.cpp alias — embeds
// under other prefixes, in another space, without an error. The write of an
// enabled embed row is checked against what the vector column holds.
package handler

import (
	"context"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
)

// embedRolesOf is the row's embed roles (embed, dream-embed) and the model
// each resolves to.
func embedRolesOf(b *backends.Backend) (roles, models []string) {
	for _, role := range equivEmbedRoles {
		if b.HasRole(role) {
			roles = append(roles, role)
			models = append(models, embedModelFor(b, role))
		}
	}
	return roles, models
}

// embedSpaceRefusals judges an enabled _global row with an embed role inside
// the transaction that writes it: one whose embed role resolves to another
// model than the vector column holds (embedmigration.ServingModel: known once
// a re-embed migration exists) is refused — it would write that model's space
// into the column. The legitimate exception is a row proven equivalent to the
// column's model by the equivalence probe (its proof names that model as
// reference and the row's model as candidate): an alias of the same model,
// embedded under the same prefixes. Tenant rows embed their own tenant's
// blocks and are left to the confirm (M3).
//
// The column's model is read after LOCK TABLE context_backends IN ROW
// EXCLUSIVE MODE, which conflicts with the SHARE ROW EXCLUSIVE lock of the
// confirm's and the rollback's swap: a swap that holds it is waited for and
// its commit is seen, a swap that comes later waits for this write and reads
// its row again (PR #638 review — decided before the transaction, a confirm
// in between let an old-model row in after the swap). ROW EXCLUSIVE is the
// lock the INSERT or UPDATE takes anyway; taking it first only moves it ahead
// of the read.
func embedSpaceRefusals(ctx context.Context, tx pgx.Tx, b *backends.Backend) ([]backends.FieldError, error) {
	if !b.Enabled || (b.Scope != "" && b.Scope != backends.GlobalScope) {
		return nil, nil
	}
	roles, models := embedRolesOf(b)
	if len(roles) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE context_backends IN ROW EXCLUSIVE MODE`); err != nil {
		return nil, fmt.Errorf("embed space: lock context_backends: %w", err)
	}
	serving, known, err := embedmigration.ServingModel(ctx, tx)
	if err != nil || !known {
		return nil, err
	}
	var errs []backends.FieldError
	for i, m := range models {
		if m != serving && !provenEquivalentTo(b, m, serving) {
			errs = append(errs, backends.FieldError{Field: "model_map", Message: fmt.Sprintf(
				"role %s embeds with %q, but the vector column holds %q (the latest re-embed migration) — this row would write another space into it; "+
					"serve %q under that name, or prove the row equivalent to it (backend-test probe embed-equivalence)", roles[i], m, serving, serving)})
		}
	}
	return errs, nil
}

// writeEmbedSpace answers embedSpaceRefusals inside a write's transaction:
// false after writing the refusal (422) or the read's failure (500), and the
// transaction rolls back.
func writeEmbedSpace(w http.ResponseWriter, errs []backends.FieldError, err error) bool {
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
		return false
	}
	if len(errs) > 0 {
		writeBackendValidation(w, errs)
		return false
	}
	return true
}

// checkEmbedSpace is the warning half of the embed space check, before the
// write: a row whose embed model has no register row, while an enabled row
// serves a registered model with prefixes of its own, embeds under the
// built-in prefixes, which is another space than that model's. The refusal
// half runs in the write's transaction (embedSpaceRefusals).
//
// Returns the warning; it never refuses.
func (h *ManageHandler) checkEmbedSpace(_ http.ResponseWriter, _ *http.Request, b *backends.Backend) (string, bool) {
	if !b.Enabled {
		return "", true
	}
	_, models := embedRolesOf(b)
	if len(models) == 0 {
		return "", true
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
