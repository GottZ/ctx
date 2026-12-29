package handler

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
)

// keyset-provision (Achse 02 C-3): the scopes and keys of one set in one
// call and one transaction — scope-create and api-key-create for a whole set,
// all or nothing. Tier tenant-admin in the caller's own tenant; a server-admin
// may name another tenant with data.tenant_id (like api-key-create). The set's
// labels, scopes and rights come from the call as they are: the action knows
// no community, no bot and no group.
//
//	{"action":"keyset-provision","data":{"tenant_id"?, "scopes":[<name>…],
//	 "keys":[{"label","home_scope","allowed_scopes","write_scopes",
//	          "scope_narrowing","replace_label"|"replace_ids","client_ref"?}…]}}
//
// The names in scopes are bare scope names (scope-create's rule; the server
// puts the tenant's '<slug>:' in front). A key's scopes are bare names or full
// '<slug>:<name>' names, which must be the tenant's own or created by the set.
// The answer lists the scopes ({scope, created}) and the keys ({id, label,
// home_scope, allowed_scopes, write_scopes, scope_narrowing, client_ref?,
// api_key}) in the order of the call; a key's plaintext (api_key) is in this
// answer only.

// keysetMaxScopes and keysetMaxKeys bound one call (design §3.5 C-3): a set is
// the groups of one community, and the tenant's row lock is held while all of
// it is written. Fixed bounds of the request shape, not tenant policy — the
// tenant's ceilings are max_scopes and max_keys.
const (
	keysetMaxScopes = 64
	keysetMaxKeys   = 64
)

// keysetMaxLabel and keysetMaxClientRef are the widths of
// context_api_keys.label and client_ref (migration 209) in characters. Checked
// here because PostgreSQL cuts blanks past the width off without an error: the
// key would carry another label than the one the set was checked for, and the
// caller would not find the reference it sent.
const (
	keysetMaxLabel     = 100
	keysetMaxClientRef = 64
)

// keysetProvisionSpec is req.Data of keyset-provision, decoded strictly (an
// unknown field — a misspelt replace_label among them — is a 400, not a set
// that silently keeps the old key active).
type keysetProvisionSpec struct {
	TenantID string          `json:"tenant_id,omitempty"` // SERVER-ADMIN ONLY
	Scopes   []string        `json:"scopes"`
	Keys     []keysetKeySpec `json:"keys"`
}

// keysetKeySpec is one key of the set as the call names it. scope_narrowing
// left out (absent or empty) means required — the action mints the keys of
// restricted groups (design §7.3 C-3), so a key without per-request narrowing
// is minted only when the call names optional; api-key-create keeps optional
// as its default. The role is always member.
type keysetKeySpec struct {
	Label          string   `json:"label"`
	HomeScope      string   `json:"home_scope"`
	AllowedScopes  []string `json:"allowed_scopes"`
	WriteScopes    []string `json:"write_scopes"`
	ScopeNarrowing string   `json:"scope_narrowing"`
	ReplaceLabel   bool     `json:"replace_label"`
	// ReplaceIDs names the keys of the label the caller verified: the set
	// deactivates these and is refused while the label has another active one
	// (issue #601). Absent and empty are one: no key of the label may be active.
	ReplaceIDs []string `json:"replace_ids"`
	// ClientRef is the caller's own reference, stored on the key and listed by
	// api-key-list; "" is none.
	ClientRef string `json:"client_ref"`
}

func (h *ManageHandler) handleKeysetProvision(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	if ar == nil {
		// Defense in depth — the tier gate already rejected anon callers.
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}
	// The target tenant is data.tenant_id only. scope-create and
	// tenant-limit-set read a top-level id as one; here it would be ignored
	// and the set would land in the caller's own tenant unasked.
	if req.ID != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "keyset-provision takes no id; a server-admin names the tenant in data.tenant_id"})
		return
	}
	var spec keysetProvisionSpec
	if msg := decodeStrict(req.Data, &spec); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": msg})
		return
	}
	if msg := checkKeysetShape(spec); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": msg})
		return
	}
	// The binding tenant (AM2, as api-key-create): tenant_id is server-admin
	// only; a non-server-admin naming any tenant is refused before the field
	// is read as a binding, whatever its value (no existence oracle).
	binding := ar.TenantID
	if spec.TenantID != "" {
		if !ar.IsServerAdmin() {
			writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": "tenant_id is server-admin only"})
			return
		}
		binding = spec.TenantID
	}
	tn, err := store.GetTenant(r.Context(), h.pool, binding)
	if errors.Is(err, store.ErrTenantNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
		return
	}
	if err != nil {
		logRequestError(r.Context(), "manage: keyset-provision tenant lookup failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "get tenant failed"})
		return
	}
	// The slug is the prefix of every scope the set names; re-validated like
	// scope-create does, fail-closed. A tenant's slug never changes after its
	// create (tenant-update writes status and display name), so reading it
	// before the store's lock decides nothing that lock protects.
	if !slugPattern.MatchString(tn.Slug) {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "tenant slug is not prefix-safe"})
		return
	}
	scopes, keys, msg := resolveKeysetNames(tn.Slug, spec)
	if msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": msg})
		return
	}
	set, err := store.ProvisionKeyset(r.Context(), h.pool, binding, scopes, keys, auditStamp(r, ar))
	if err != nil {
		writeKeysetError(w, r, err)
		return
	}
	// A new scope is unknown to the quota accountant until its next refresh
	// (= ungated); refreshed now, as scope-create does, so a key homed there
	// is under the tenant's quota from its first call (GHSA 2026-10-31 §4).
	if h.quota != nil && keysetCreatedAny(set) {
		if err := h.quota.RefreshNow(r.Context()); err != nil {
			slog.Warn("keyset-provision: quota refresh failed; the new scopes are gated after the next TTL refresh", "error", err)
		}
	}
	writeJSON(w, http.StatusOK, keysetAnswer(set))
}

// checkKeysetShape checks what needs neither the tenant nor the database: the
// size bounds, one label per key of the set, the form of replace_ids and the
// lengths of label and client_ref. Empty = ok, else the 400 message. Text no
// column can hold (a NUL) is the database's 400 (writeCallerDataError); a
// scope_narrowing other than optional and required is insertApiKeyTx's — both
// refuse the whole set.
func checkKeysetShape(spec keysetProvisionSpec) string {
	if len(spec.Scopes) > keysetMaxScopes {
		return fmt.Sprintf("at most %d scopes per call", keysetMaxScopes)
	}
	if len(spec.Keys) > keysetMaxKeys {
		return fmt.Sprintf("at most %d keys per call", keysetMaxKeys)
	}
	if len(spec.Scopes) == 0 && len(spec.Keys) == 0 {
		return "data needs scopes or keys"
	}
	labels := make(map[string]bool, len(spec.Keys))
	for i, k := range spec.Keys {
		switch {
		case k.Label == "":
			return fmt.Sprintf("keys[%d]: label is required", i)
		case utf8.RuneCountInString(k.Label) > keysetMaxLabel:
			return fmt.Sprintf("keys[%d]: label is longer than %d characters", i, keysetMaxLabel)
		case labels[k.Label]:
			// One key per label and set: two would both stay active, and
			// replace_label could not tell them apart afterwards.
			return fmt.Sprintf("keys[%d]: label %q named twice", i, k.Label)
		}
		labels[k.Label] = true
		if k.ReplaceLabel && len(k.ReplaceIDs) > 0 {
			return fmt.Sprintf("keys[%d]: name replace_label (every active key of the label) or replace_ids (these keys alone), not both", i)
		}
		for j, id := range k.ReplaceIDs {
			// The form api-key-list answers; Validate also takes "urn:uuid:…",
			// which PostgreSQL does not.
			if len(id) != 36 || uuid.Validate(id) != nil {
				return fmt.Sprintf("keys[%d]: replace_ids[%d] is not a key id", i, j)
			}
		}
		if utf8.RuneCountInString(k.ClientRef) > keysetMaxClientRef {
			return fmt.Sprintf("keys[%d]: client_ref is longer than %d characters", i, keysetMaxClientRef)
		}
	}
	return ""
}

// resolveKeysetNames turns the call's scope names into full scope names of
// the tenant with slug: a bare name ('<name>', scopeNamePattern) gets
// '<slug>:' in front; a key's name with a ':' is taken as a full name, whose
// ownership the store decides (a foreign, an unknown and a '_'-reserved name
// are all "not a scope of this tenant"). Empty msg = ok, else the 400 message.
func resolveKeysetNames(slug string, spec keysetProvisionSpec) (scopes []string, keys []store.KeysetKey, msg string) {
	scopes = make([]string, 0, len(spec.Scopes))
	seen := make(map[string]bool, len(spec.Scopes))
	for i, name := range spec.Scopes {
		if !scopeNamePattern.MatchString(name) {
			return nil, nil, fmt.Sprintf("scopes[%d]: name must be 1-24 chars of a-z, 0-9, '-' (no leading/trailing '-', no ':')", i)
		}
		full := slug + ":" + name
		if seen[full] {
			return nil, nil, fmt.Sprintf("scopes[%d]: scope %q named twice", i, name)
		}
		seen[full] = true
		scopes = append(scopes, full)
	}
	keys = make([]store.KeysetKey, 0, len(spec.Keys))
	for i, k := range spec.Keys {
		names := append(append([]string{k.HomeScope}, k.AllowedScopes...), k.WriteScopes...)
		full := make([]string, len(names))
		for j, n := range names {
			switch {
			case strings.Contains(n, ":"):
				full[j] = n
			case scopeNamePattern.MatchString(n):
				full[j] = slug + ":" + n
			default:
				return nil, nil, fmt.Sprintf("keys[%d]: scope %q is neither a scope name (1-24 chars of a-z, 0-9, '-') nor a full '<tenant>:<name>' scope", i, n)
			}
		}
		narrowing := k.ScopeNarrowing
		if narrowing == "" {
			narrowing = auth.ScopeNarrowingRequired
		}
		nAllowed := len(k.AllowedScopes)
		keys = append(keys, store.KeysetKey{
			Label:          k.Label,
			HomeScope:      full[0],
			AllowedScopes:  full[1 : 1+nAllowed],
			WriteScopes:    full[1+nAllowed:],
			ScopeNarrowing: narrowing,
			ReplaceLabel:   k.ReplaceLabel,
			ReplaceIDs:     k.ReplaceIDs,
			ClientRef:      k.ClientRef,
		})
	}
	return scopes, keys, ""
}

func keysetCreatedAny(set store.Keyset) bool {
	for _, s := range set.Scopes {
		if s.Created {
			return true
		}
	}
	return false
}

// keysetAnswer is the 200 answer: scopes and keys in the order of the call,
// each key's plaintext under api_key (shown once, like api-key-create).
func keysetAnswer(set store.Keyset) map[string]any {
	scopes := make([]map[string]any, 0, len(set.Scopes))
	for _, s := range set.Scopes {
		scopes = append(scopes, map[string]any{"scope": s.Scope, "created": s.Created})
	}
	keys := make([]map[string]any, 0, len(set.Keys))
	for _, m := range set.Keys {
		key := map[string]any{
			"id":              m.Key.ID,
			"label":           m.Key.Label,
			"home_scope":      m.Key.HomeScope,
			"allowed_scopes":  m.Key.AllowedScopes,
			"write_scopes":    m.Key.WriteScopes,
			"scope_narrowing": m.Key.ScopeNarrowing,
			"api_key":         m.Plaintext, // Shown once.
		}
		if m.Key.ClientRef != "" { // only where the call named one, as api-key-list
			key["client_ref"] = m.Key.ClientRef
		}
		keys = append(keys, key)
	}
	return map[string]any{"success": true, "scopes": scopes, "keys": keys}
}

// writeKeysetError answers a refused or failed set; in every case nothing of
// the set was written. The texts name the caller's own scope or label, never
// a key's plaintext or hash.
func writeKeysetError(w http.ResponseWriter, r *http.Request, err error) {
	var (
		quota   *store.KeysetQuotaError
		refusal *store.KeysetRefusal
		taken   *store.KeysetLabelRefusal
		badID   *store.KeysetReplaceIDRefusal
	)
	switch {
	case errors.As(err, &quota):
		text := "tenant scope quota exceeded"
		if quota.Keys {
			text = "tenant key quota exceeded"
		}
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"success": false, "error": text,
			"limit": quota.Limit, "count": quota.Count, "requested": quota.Requested})
	case errors.As(err, &refusal) && errors.Is(refusal.Err, store.ErrKeysetScopeOutsideTenant):
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false,
			"error": "not a scope of this tenant: " + refusal.Subject})
	case errors.As(err, &refusal) && errors.Is(refusal.Err, store.ErrKeysetLabelProtected):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false,
			"error":  "replace_label and replace_ids replace member keys only: an active key labelled " + fmt.Sprintf("%q", refusal.Subject) + " is not a member key; revoke it with api-key-delete",
			"labels": []string{refusal.Subject}})
	case errors.As(err, &taken):
		// The same form as the refusal above: 409, the text, the labels.
		writeJSON(w, http.StatusConflict, map[string]any{"success": false,
			"error":  "an active key of the tenant already carries the label " + quotedLabels(taken.Labels) + "; name replace_label to replace it, or its id in replace_ids",
			"labels": taken.Labels})
	case errors.As(err, &badID):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false,
			"error":  fmt.Sprintf("replace_ids: %s is not a key of this tenant with the label %q", badID.ID, badID.Label),
			"labels": []string{badID.Label}})
	case errors.Is(err, store.ErrWriteScopeNotAllowed):
		// write_scopes ⊄ allowed_scopes ∪ {home_scope} (078, E4b): a blind writer.
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
	case errors.Is(err, store.ErrScopeNarrowingInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "scope_narrowing must be optional or required"})
	case errors.Is(err, store.ErrTenantNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
	case errors.Is(err, store.ErrTenantOffboarding):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": "the tenant is being deleted; it takes no further scope and no further key"})
	case errors.Is(err, store.ErrScopeExists):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": "scope already exists"})
	default:
		writeAdminFailure(w, r, "manage: keyset-provision failed", err, writeOutcome(err), "keyset provision failed")
	}
}

// quotedLabels lists labels for a refusal's text: quoted, comma-separated.
func quotedLabels(labels []string) string {
	q := make([]string, len(labels))
	for i, l := range labels {
		q[i] = fmt.Sprintf("%q", l)
	}
	return strings.Join(q, ", ")
}
