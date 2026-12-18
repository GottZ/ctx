// The embed space of a backend write (review finding M2). Since migration
// 200 a model's prefixes are its register row's, so the same model under
// another model string — an Ollama tag beside a llama.cpp alias — embeds
// under other prefixes, in another space, without an error. The write of an
// enabled embed row is checked against what the vector column holds.
package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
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
// a re-embed migration exists or the register names the serving model) is
// refused — it would write that model's space into the column. The legitimate exception is a row proven equivalent to the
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
	var digests map[string]string
	for _, m := range models {
		if m != serving && digests == nil {
			if digests, err = registerPrefixDigests(ctx, tx, append([]string{serving}, models...)); err != nil {
				return nil, err
			}
		}
	}
	var errs []backends.FieldError
	for i, m := range models {
		if m != serving && !provenEquivalentTo(b, m, serving, digests) {
			errs = append(errs, backends.FieldError{Field: "model_map", Message: fmt.Sprintf(
				"role %s embeds with %q, but the vector column holds %q (the serving model: the register's pointer, else the newest re-embed migration) — this row would write another space into it; "+
					"serve %q under that name, or prove the row equivalent to it (backend-test probe embed-equivalence)", roles[i], m, serving, serving)})
		}
	}
	return errs, nil
}

// embedRowsOffSpace names the enabled _global rows embedSpaceRefusals would
// refuse once a migration records serving as the column's model — each embed
// or dream-embed role that resolves to another model without an equivalence
// proof naming serving, as "name (role → model)". The create of a migration
// calls it under its lock on context_backends with from_model
// (embedmigration.ErrFromModelNotServed, PR #638 review): the rows witness
// what the column is embedded with, beside the labels of the stored vectors.
// Tenant rows stay out, as in embedSpaceRefusals.
func embedRowsOffSpace(ctx context.Context, tx pgx.Tx, serving string) ([]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT name, roles, model_map, metadata FROM context_backends
		 WHERE enabled AND (scope = $1 OR scope = '') AND roles && $2::text[]
		 ORDER BY name`, backends.GlobalScope, equivEmbedRoles)
	if err != nil {
		return nil, fmt.Errorf("embed space: read the embed rows: %w", err)
	}
	var bs []backends.Backend
	var unreadable []string
	for rows.Next() {
		var b backends.Backend
		var mm, meta []byte
		if err := rows.Scan(&b.Name, &b.Roles, &mm, &meta); err != nil {
			rows.Close()
			return nil, fmt.Errorf("embed space: read the embed rows: %w", err)
		}
		if b.ModelMap, err = backends.ReadModelMap(b.Name, mm); err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%s (model_map unreadable: %v)", b.Name, err))
			continue
		}
		if len(meta) > 0 {
			_ = json.Unmarshal(meta, &b.Metadata)
		}
		bs = append(bs, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embed space: read the embed rows: %w", err)
	}
	models := []string{serving}
	for i := range bs {
		_, ms := embedRolesOf(&bs[i])
		models = append(models, ms...)
	}
	digests, err := registerPrefixDigests(ctx, tx, models)
	if err != nil {
		return nil, err
	}
	out := unreadable
	for i := range bs {
		b := &bs[i]
		roles, ms := embedRolesOf(b)
		for j, m := range ms {
			if m != serving && !provenEquivalentTo(b, m, serving, digests) {
				out = append(out, fmt.Sprintf("%s (%s → %q)", b.Name, roles[j], m))
			}
		}
	}
	return out, nil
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
	prefixed := servedPrefixedModel(h.backendPool.Snapshot(), reg, b.Scope)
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
// that its model m embeds like serving — under the prefixes both models have
// now (digests: model → prefixDigest of its register row, read in the write's
// transaction). The proof names the digest of each side's effective prefixes
// at the probe (ref_prefixes, prefixes); a proof without them was made before
// migration 200, when every model embedded under ctx's built-in pair, and
// counts as made under it (PR #638 review: a model registered with other
// prefixes after the probe was never compared under them).
func provenEquivalentTo(b *backends.Backend, m, serving string, digests map[string]string) bool {
	if ok, _ := b.Metadata["embed_equivalence_verified"].(bool); !ok {
		return false
	}
	proof, _ := b.Metadata["embed_equivalence_proof"].(map[string]any)
	ref, _ := proof["ref_model"].(string)
	model, _ := proof["model"].(string)
	if ref != serving || model != m {
		return false
	}
	builtin := prefixDigest(backends.EmbedProfile{})
	refDigest, ok := proof["ref_prefixes"].(string)
	if !ok {
		refDigest = builtin
	}
	modelDigest, ok := proof["prefixes"].(string)
	if !ok {
		modelDigest = builtin
	}
	return refDigest == digests[serving] && modelDigest == digests[m]
}

// prefixDigest identifies the prefixes a register row makes a model embed
// under: sha256 over the effective query and document prefix (NULL = the
// built-in one), which an equivalence proof records for both of its sides.
func prefixDigest(prof backends.EmbedProfile) string {
	sum := sha256.Sum256([]byte(embed.PrefixQuery.For(prof) + "\x00" + embed.PrefixDocument.For(prof)))
	return hex.EncodeToString(sum[:])
}

// registerPrefixDigests reads the register rows of models in the write's
// transaction: model → prefixDigest, the built-in pair's for a model without
// a row.
func registerPrefixDigests(ctx context.Context, tx pgx.Tx, models []string) (map[string]string, error) {
	out := make(map[string]string, len(models))
	for _, m := range models {
		out[m] = prefixDigest(backends.EmbedProfile{})
	}
	rows, err := tx.Query(ctx, `SELECT model_key, query_prefix, document_prefix FROM context_embed_models WHERE model_key = ANY($1)`, models)
	if err != nil {
		return nil, fmt.Errorf("embed space: register prefixes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var prof backends.EmbedProfile
		if err := rows.Scan(&key, &prof.QueryPrefix, &prof.DocumentPrefix); err != nil {
			return nil, fmt.Errorf("embed space: register prefixes: %w", err)
		}
		out[key] = prefixDigest(prof)
	}
	return out, rows.Err()
}

// servedPrefixedModel is a model an enabled row of the snapshot serves under
// an embed role whose register row names prefixes of its own, "" when none —
// among the rows visible to scope (the written row's: the _global rows and
// its own tenant's, backends.VisibleTo). Another tenant's private row and
// its model stay out of the warning (PR #638 review, CWE-200).
func servedPrefixedModel(rows []backends.Backend, reg backends.EmbedProfiles, scope string) string {
	for i := range rows {
		b := &rows[i]
		if !b.Enabled || !backends.VisibleTo(b.Scope, scope) {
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
