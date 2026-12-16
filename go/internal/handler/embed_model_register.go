// The embedding model register on the manage surface (harrier wave 1):
// embed-migration-register writes one context_embed_models row — the model's
// identity and the instruction prefixes it is used with (migration 200) —
// and embed-migration-models shows the register next to the models the pool
// rows name for an embed role. Both are server-admin like the rest of the
// embed-migration family: the vector space is global and scope-free.
package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedmigration"
)

// embedModelRegisterData is the req.Data of embed-migration-register. A
// prefix that is absent or null leaves the column NULL (ctx's built-in
// prefix of that side); "" is no prefix.
type embedModelRegisterData struct {
	ModelKey       string  `json:"model_key"`
	Family         string  `json:"family"`
	NativeDims     int     `json:"native_dims"`
	StoredDims     int     `json:"stored_dims"`
	Matryoshka     bool    `json:"matryoshka"`
	Quantization   *string `json:"quantization"`
	Notes          *string `json:"notes"`
	QueryPrefix    *string `json:"query_prefix"`
	DocumentPrefix *string `json:"document_prefix"`
}

// embedModelView is one register row with the prefixes an embed call of the
// model puts in front of its text (the column, or the built-in prefix where
// it is NULL) and the pool rows that name the model ("backend:role").
type embedModelView struct {
	embedmigration.RegisteredModel
	EffectiveQueryPrefix    string   `json:"effective_query_prefix"`
	EffectiveDocumentPrefix string   `json:"effective_document_prefix"`
	UsedBy                  []string `json:"used_by"`
}

// embedModelUnregistered is a model a pool row names for an embed role
// without a register row: it embeds with the built-in prefixes.
type embedModelUnregistered struct {
	Model  string   `json:"model"`
	UsedBy []string `json:"used_by"`
}

// embedModelUses maps each model the snapshot's rows name for an embed role
// to "backend:role" entries, sorted: the embed and dream-embed roles a row
// carries (resolved like an embed call resolves them: the role's row, else
// 'default') and an embed_next arming. Rows of every scope, enabled or not —
// a row that names a model is a row that has embedded or will embed with it.
func embedModelUses(rows []backends.Backend) map[string][]string {
	uses := map[string][]string{}
	for i := range rows {
		b := &rows[i]
		embedder := false
		for _, role := range equivEmbedRoles {
			if !b.HasRole(role) {
				continue
			}
			embedder = true
			if m := embedModelFor(b, role); m != "" {
				uses[m] = append(uses[m], b.Name+":"+role)
			}
		}
		if spec, ok := b.ModelMap[embedmigration.ModelMapKeyEmbedNext]; ok && embedder && spec.Model != "" {
			uses[spec.Model] = append(uses[spec.Model], b.Name+":"+embedmigration.ModelMapKeyEmbedNext)
		}
	}
	for m := range uses {
		sort.Strings(uses[m])
	}
	return uses
}

// embedModelServedBy names the rows that embed with model under an embed or
// dream-embed role today — the vectors they stored were made with the
// prefixes the model has now (embedmigration.RegisterModel refuses to change
// them).
func embedModelServedBy(rows []backends.Backend, model string) []string {
	var out []string
	seen := map[string]bool{}
	for i := range rows {
		b := &rows[i]
		for _, role := range equivEmbedRoles {
			if b.HasRole(role) && embedModelFor(b, role) == model && !seen[b.Name] {
				seen[b.Name] = true
				out = append(out, b.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// handleEmbedMigrationRegister registers one model (insert only) and reloads
// this instance's backend pool, so its next embed call of the model takes
// the prefixes; the row's NOTIFY reloads every other ctxd.
func (h *ManageHandler) handleEmbedMigrationRegister(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ctx := r.Context()
	var d embedModelRegisterData
	if len(req.Data) > 0 {
		if err := json.Unmarshal(req.Data, &d); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "embed-migration-register: data: " + err.Error()})
			return
		}
	}
	m, err := embedmigration.RegisterModel(ctx, h.pool, embedmigration.ModelParams{
		ModelKey: d.ModelKey, Family: d.Family, NativeDims: d.NativeDims, StoredDims: d.StoredDims,
		Matryoshka: d.Matryoshka, Quantization: d.Quantization, Notes: d.Notes,
		QueryPrefix: d.QueryPrefix, DocumentPrefix: d.DocumentPrefix,
	}, embedModelServedBy(h.backendPool.Snapshot(), d.ModelKey))
	if err != nil {
		switch {
		case errors.Is(err, embedmigration.ErrModelAlreadyRegistered):
			writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": err.Error()})
		case errors.Is(err, embedmigration.ErrModelKeyInvalid),
			errors.Is(err, embedmigration.ErrModelFamilyInvalid),
			errors.Is(err, embedmigration.ErrModelDimsInvalid),
			errors.Is(err, embedmigration.ErrModelPrefixTooLong),
			errors.Is(err, embedmigration.ErrModelServedWithBuiltinPrefixes):
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		default:
			// A value the database cannot store (a NUL character) is the
			// caller's 400 without a line; the write is the one INSERT.
			writeAdminFailure(w, r, "manage: "+req.Action+" failed", err, statementOutcome(err), err.Error())
		}
		return
	}
	h.reloadAfterMutation(ctx, req.Action)
	resp := map[string]any{"success": true, "model": m}
	if warns := embedmigration.PrefixWarnings(m.QueryPrefix, m.DocumentPrefix); len(warns) > 0 {
		resp["warnings"] = warns
	}
	writeJSON(w, http.StatusOK, resp)
}

// embedModelQueryPrefixData is the req.Data of embed-migration-query-prefix:
// query_prefix must be present; null sets the column back to NULL (the
// built-in prefix), "" is no prefix.
type embedModelQueryPrefixData struct {
	ModelKey    string          `json:"model_key"`
	QueryPrefix json.RawMessage `json:"query_prefix"`
}

// handleEmbedMigrationQueryPrefix changes the query prefix of a registered
// model no row serves yet (embedmigration.SetQueryPrefix): a typo in the
// query prefix found before the cutover costs no new model name and no
// re-embedding — the stored documents do not depend on it.
func (h *ManageHandler) handleEmbedMigrationQueryPrefix(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ctx := r.Context()
	var d embedModelQueryPrefixData
	if len(req.Data) > 0 {
		if err := json.Unmarshal(req.Data, &d); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "embed-migration-query-prefix: data: " + err.Error()})
			return
		}
	}
	if d.ModelKey == "" || len(d.QueryPrefix) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false,
			"error": "embed-migration-query-prefix: model_key and query_prefix are required (query_prefix null: the built-in prefix)"})
		return
	}
	var prefix *string
	if err := json.Unmarshal(d.QueryPrefix, &prefix); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "embed-migration-query-prefix: query_prefix: " + err.Error()})
		return
	}
	m, err := embedmigration.SetQueryPrefix(ctx, h.pool, d.ModelKey, prefix, embedModelServedBy(h.backendPool.Snapshot(), d.ModelKey))
	if err != nil {
		switch {
		case errors.Is(err, embedmigration.ErrModelNotRegistered):
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": err.Error()})
		case errors.Is(err, embedmigration.ErrModelPrefixTooLong),
			errors.Is(err, embedmigration.ErrModelQueryPrefixServed):
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		default:
			writeAdminFailure(w, r, "manage: "+req.Action+" failed", err, statementOutcome(err), err.Error())
		}
		return
	}
	h.reloadAfterMutation(ctx, req.Action)
	resp := map[string]any{"success": true, "model": m}
	if warns := embedmigration.PrefixWarnings(m.QueryPrefix, nil); len(warns) > 0 {
		resp["warnings"] = warns
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleEmbedMigrationModels lists the register with the effective prefixes
// and the rows that name each model, and the models rows name for an embed
// role without a register row (they embed with the built-in prefixes — a
// fallback row that serves a registered model under another model string is
// one of them).
func (h *ManageHandler) handleEmbedMigrationModels(w http.ResponseWriter, r *http.Request) {
	models, err := embedmigration.ListModels(r.Context(), h.pool)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
		return
	}
	uses := embedModelUses(h.backendPool.Snapshot())
	views := make([]embedModelView, 0, len(models))
	registered := make(map[string]bool, len(models))
	for _, m := range models {
		registered[m.ModelKey] = true
		prof := backends.EmbedProfile{QueryPrefix: m.QueryPrefix, DocumentPrefix: m.DocumentPrefix}
		used := uses[m.ModelKey]
		if used == nil {
			used = []string{}
		}
		views = append(views, embedModelView{
			RegisteredModel:         m,
			EffectiveQueryPrefix:    embed.PrefixQuery.For(prof),
			EffectiveDocumentPrefix: embed.PrefixDocument.For(prof),
			UsedBy:                  used,
		})
	}
	unregistered := []embedModelUnregistered{}
	for model, used := range uses {
		if !registered[model] {
			unregistered = append(unregistered, embedModelUnregistered{Model: model, UsedBy: used})
		}
	}
	sort.Slice(unregistered, func(i, j int) bool { return unregistered[i].Model < unregistered[j].Model })
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "models": views, "unregistered_in_use": unregistered})
}
