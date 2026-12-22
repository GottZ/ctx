package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"sort"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
)

// Embed-equivalence probe (backend-test probe:"embed-equivalence"): embeds a
// fixed canonical sample set on the LOCAL reference embed backend and on the
// candidate, compares the DB-relevant vectors (1024-truncated + L2-normalized
// — embed.Embed's own output) per sample and verdicts against
// backends.EmbedEquivalenceThreshold. This is the ONE sanctioned way to earn
// metadata.embed_equivalence_verified for an external embed backend (the
// validate.go hard 422). The candidate may be UNSAVED: the dialog sends its
// full spec and the probe builds an ephemeral Backend from it — validation
// would reject persisting it first, so test-before-create is the only order
// that works.

// embedEquivProbeTimeout bounds ONE embed wire call; it doubles as the
// admission-anchored deadline hint of that call's lease (same doctrine as
// probeChatTimeout).
const embedEquivProbeTimeout = 60 * time.Second

// embedEquivSamples is the canonical probe corpus: both asymmetric sides,
// Umlaute/ß, code, symbol noise and a long input — the axes along which
// tokenizer or quantization differences separate vector spaces first. Each
// side is embedded under the prefix the embedding model has for it
// (embed.PrefixFor, the register of the pool snapshot) — reference and
// candidate each under their own model's, as serving would embed them.
var embedEquivSamples = []struct {
	label  string
	prefix embed.Prefix
	text   string
}{
	{"doc-de", embed.PrefixDocument, "Die Kalibrierung der Vektorräume erfordert höchste Präzision — Äquivalenz heißt gleiche Richtung, keine stille Drift über Quantisierungsgrenzen hinweg. Schlüsselwörter: Übergabe, Größenordnung, weiß."},
	{"doc-en", embed.PrefixDocument, "PostgreSQL with pgvector stores 1024-dimensional embeddings, Matryoshka-truncated from the native dimensionality and L2-normalized before insertion into the shared corpus."},
	{"doc-code", embed.PrefixDocument, "func l2Normalize(raw []float64) []float32 { var sum float64; for _, x := range raw { sum += x * x }; norm := math.Sqrt(sum); /* divide each component */ }"},
	{"doc-symbols", embed.PrefixDocument, "π ≈ 3.14159 · λ→∞ · SELECT count(*) FROM context_blocks WHERE scope = '_global'; -- 「日本語」 √2 ≠ ¾"},
	{"query-de", embed.PrefixQuery, "Wie funktioniert das Embed-Failover auf ein externes Backend?"},
	{"query-en", embed.PrefixQuery, "vector space equivalence proof for external embedding backends"},
}

// embedEquivProbe is the wire seam (chatProbe doctrine): tests replace it to
// return deterministic vectors without a live backend.
var embedEquivProbe = func(ctx context.Context, b backends.Backend, text string, prefix embed.Prefix) ([]float32, error) {
	vec, _, err := embed.Embed(ctx, b, text, prefix)
	return vec, err
}

// handleEmbedEquivalence runs the probe. Wire/config failures answer HTTP 200
// with verified:false + failure:"…" — the verdict lives in the body (the
// backend-test contract), so the dialog renders every outcome in one path.
func (h *ManageHandler) handleEmbedEquivalence(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest, spec *backendSpec) {
	ctx := r.Context()

	cand, failure := h.equivCandidate(ctx, req, spec)
	if probeRefused(w, failure) {
		return
	}
	if failure == "" && cand.ProviderClass == backends.ProviderCtx {
		// The write refuses every embed role on a ctx row (validateCtx); a
		// proof for one would arm nothing the write accepts (F-W5).
		failure = "provider_class ctx carries no embed role (vector-space pin not available for ctx rows yet) — no equivalence probe"
	}
	if failure == "" && cand.Model == "" {
		failure = "candidate has no embed model (model_map needs an embed or default entry)"
	}

	var ref *backends.Backend
	if failure == "" {
		ref = h.equivReference(ar, cand)
		if ref == nil {
			failure = "no local reference embed backend (enabled, role embed, locality local/lan) in the pool"
		}
	}
	if failure != "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true, "probe": "embed-equivalence", "verified": false, "failure": failure,
		})
		return
	}

	samples := make([]map[string]any, 0, len(embedEquivSamples))
	minCos := 1.0
	for _, s := range embedEquivSamples {
		refVec, err := h.admittedEmbed(ctx, *ref, s.text, s.prefix)
		if err != nil {
			failure = "reference " + ref.Name + ": " + ref.Classify(err).String()
			break
		}
		candVec, err := h.admittedEmbed(ctx, *cand, s.text, s.prefix)
		if err != nil {
			failure = "candidate: " + cand.Classify(err).String()
			break
		}
		cos := cosine32(refVec, candVec)
		if cos < minCos {
			minCos = cos
		}
		samples = append(samples, map[string]any{"label": s.label, "cosine": cos})
	}

	result := map[string]any{
		"success": true, "probe": "embed-equivalence",
		"reference": map[string]any{"id": ref.ID, "name": ref.Name, "model": ref.Model},
		"candidate": map[string]any{"name": cand.Name, "model": cand.Model},
		"samples":   samples,
		"threshold": backends.EmbedEquivalenceThreshold,
		"verified":  false,
	}
	if failure != "" {
		result["failure"] = failure
		writeJSON(w, http.StatusOK, result)
		return
	}
	result["min_cosine"] = minCos
	verified := minCos >= backends.EmbedEquivalenceThreshold
	result["verified"] = verified
	if verified {
		// Ready-to-merge metadata patch: the dialog folds it into the save
		// payload verbatim — ONE definition of the proof shape, server-side.
		result["metadata_patch"] = map[string]any{
			"embed_equivalence_verified": true,
			"embed_equivalence_proof": map[string]any{
				"reference": ref.Name,
				"ref_model": ref.Model,
				"model":     cand.Model,
				// The prefixes both sides were probed under (embedmigration.ProvenEquivalentTo).
				"ref_prefixes": prefixDigestOf(ref, ref.Model),
				"prefixes":     prefixDigestOf(cand, cand.Model),
				"min_cosine":   minCos,
				"samples":      len(samples),
				"checked_at":   time.Now().UTC().Format(time.RFC3339),
			},
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// equivCandidate builds the candidate Backend: from the submitted spec when it
// carries a base_url (dialog case, possibly unsaved), else from the pool row
// (table case) — probeCandidate — with the model an embed call on it uses.
func (h *ManageHandler) equivCandidate(ctx context.Context, req manageRequest, spec *backendSpec) (*backends.Backend, string) {
	cand, failure := h.probeCandidate(ctx, req, spec)
	if failure != "" {
		return nil, failure
	}
	cand.Model = embedModelOf(cand)
	return cand, ""
}

// unsavedCandidate builds the Backend an unsaved spec describes, the way its
// row WOULD be loaded: the register of the pool rows of this moment (an embed
// probe compares the vectors the row would produce once saved; a pool row's
// copy carries the register by itself) and its key resolved like the pool
// resolves it. A secret resolution failure keeps the candidate keyless — the
// 401 then surfaces as the probe's wire verdict (pool Reload doctrine).
//
// The key passes B24 before it may be sent: a ctx model key for a plain
// http:// base_url needs the spec's confirm_plaintext_credential, exactly as
// the write of the row would; without it the failure is the write's refusal
// text (probeRefused answers it with the write's 400). armed is the write's
// arming (probeCandidate): always for a create, for an edit only when the
// draft moves the key. Before the review of #704 the probe sent such a key
// unconfirmed — the dialog's equivalence probe since B24 existed, the seed's
// window probe since #704.
func (h *ManageHandler) unsavedCandidate(ctx context.Context, spec *backendSpec, armed bool) (*backends.Backend, string) {
	cand := backends.Backend{
		Name:          "(unsaved)",
		Host:          *spec.BaseURL,
		Protocol:      backends.ProtocolOpenAI,
		EmbedProfiles: h.backendPool.EmbedProfiles(),
	}
	if spec.Name != nil && *spec.Name != "" {
		cand.Name = *spec.Name
	}
	if spec.Protocol != nil {
		cand.Protocol = backends.Protocol(*spec.Protocol)
	}
	if spec.ProviderClass != nil {
		cand.ProviderClass = *spec.ProviderClass
	}
	if spec.NumCtx != nil {
		cand.NumCtx = *spec.NumCtx
	}
	if len(spec.ModelMap) > 0 {
		mm, err := backends.ParseModelMap(spec.ModelMap)
		if err != nil {
			return nil, "model_map: " + err.Error()
		}
		cand.ModelMap = mm
	}
	if spec.Scope != nil {
		cand.Scope = *spec.Scope
	}
	// The row's model-list rule reaches the probe (#732): a server that
	// lists only its loaded model is read by id alone before the row exists
	// too. Nothing else of the spec's metadata goes along.
	cand.Metadata = backends.ModelListMetadata(spec.Metadata)
	if len(spec.ExtraHeaders) > 0 {
		// The row's routing headers go along as its saved probe sends them
		// (#704 review): a proxy that routes on one answers the unsaved probe
		// too. The create's header rule applies first — a credential carrier
		// or a federation header is refused, not sent.
		_, errs := backends.ValidateBackend(&backends.Backend{ExtraHeaders: spec.ExtraHeaders})
		for _, e := range errs {
			if e.Field == "extra_headers" {
				return nil, "extra_headers: " + e.Message
			}
		}
		cand.ExtraHeaders = maps.Clone(spec.ExtraHeaders)
	}
	if spec.APIKeyRef != nil && *spec.APIKeyRef != "" {
		// Same scope rule as the pool resolver (store.BackendSecretScopes): an
		// unsaved candidate resolves in the scope and for the host the row
		// WOULD get — _global unless the (server-admin, backend-test tier)
		// caller named a tenant scope — never unconditionally _global (GHSA
		// 2026-10-31 §1), and a tenant scope reaches _global only for the
		// origin of an operator row that already carries the ref (§B).
		cand.APIKeyRef = *spec.APIKeyRef // without its key the candidate's 401 is key_unresolved, as the row's
		if box := h.sealboxOrNil(); box != nil {
			if scopes, err := store.BackendSecretScopes(ctx, h.pool, cand.Scope, *spec.APIKeyRef, cand.Host); err == nil {
				if plaintext, s, err := store.ResolveBackendSecret(ctx, h.pool, box, *spec.APIKeyRef, scopes); err == nil {
					if armed && plaintextModelKeyValue(cand.Host, plaintext) {
						if !spec.ConfirmPlaintextCredential {
							clear(plaintext)
							return nil, plaintextModelKeyRefusal
						}
						slog.Warn("backends: confirmed plaintext model-key transport", "backend", cand.Name, "scope", s, "probe", true)
					}
					cand.APIKey = string(plaintext)
				}
			}
		}
	}
	return &cand, ""
}

// equivReference picks the local vector-space authority: the
// highest-priority enabled embed backend that is NOT external and NOT the
// candidate itself, restricted to what the caller may see (T37 visibility).
func (h *ManageHandler) equivReference(ar *auth.AuthResult, cand *backends.Backend) *backends.Backend {
	var refs []backends.Backend
	for _, b := range h.backendPool.Snapshot() {
		if !b.Enabled || !b.HasRole(backends.RoleEmbed) || b.Locality == backends.LocalityExternal {
			continue
		}
		if b.ID != "" && b.ID == cand.ID || b.Name == cand.Name {
			continue
		}
		if !backendVisibleToCaller(ar, b.Scope) {
			continue
		}
		refs = append(refs, b)
	}
	if len(refs) == 0 {
		return nil
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Priority != refs[j].Priority {
			return refs[i].Priority > refs[j].Priority
		}
		return refs[i].Name < refs[j].Name
	})
	ref := refs[0]
	ref.Model = embedModelOf(&ref)
	return &ref
}

// embedModelOf resolves the model an embed call on b would use (RoleEmbed →
// "default" → F1 Model field, the ModelFor chain).
func embedModelOf(b *backends.Backend) string {
	return embedModelFor(b, backends.RoleEmbed)
}

// prefixDigestOf is embedmigration.PrefixDigest of model's register row in b's snapshot.
func prefixDigestOf(b *backends.Backend, model string) string {
	prof, _ := b.EmbedProfile(model)
	return embedmigration.PrefixDigest(prof)
}

// embedModelFor resolves the model a call under one embed role would use on b
// (role → "default" → F1 Model field, the ModelFor chain).
func embedModelFor(b *backends.Backend, role string) string {
	if spec := b.ModelFor(role); spec.Model != "" {
		return spec.Model
	}
	return b.ModelFor("default").Model
}

// equivEmbedRoles are the roles that write into the shared vector space —
// the part of a row the equivalence proof speaks for.
var equivEmbedRoles = []string{backends.RoleEmbed, backends.RoleDreamEmbed}

// sameEmbedIdentity reports whether next embeds exactly like prev in every
// way the equivalence proof depends on beyond host and protocol: the same
// subset of embed roles, and for each of them the same resolved model. A
// tenant-admin may change everything else on a flagged row (chat roles,
// priority, limits …) — not the embed roles it serves under nor the model
// either of them resolves to (§F-§8).
func sameEmbedIdentity(prev, next *backends.Backend) bool {
	for _, role := range equivEmbedRoles {
		if prev.HasRole(role) != next.HasRole(role) {
			return false
		}
		if next.HasRole(role) && embedModelFor(prev, role) != embedModelFor(next, role) {
			return false
		}
	}
	return true
}

// admittedEmbed runs ONE embed wire call through the dispatch admission layer
// (I-D1 knows no exception — probeChat doctrine, same lease shape).
func (h *ManageHandler) admittedEmbed(ctx context.Context, b backends.Backend, text string, prefix embed.Prefix) ([]float32, error) {
	if h.admitter == nil {
		return nil, errAdmitterNotWired
	}
	lease, runCtx, err := h.admitter.Acquire(ctx, dispatch.Request{
		Target:     dispatch.Target{Origin: b.Host},
		Class:      dispatch.ClassInteractive,
		Role:       backends.RoleEmbed,
		DeadlineIn: embedEquivProbeTimeout,
	})
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	return embedEquivProbe(runCtx, b, text, prefix)
}

// cosine32 is the sample verdict metric. Inputs are embed.Embed outputs
// (already L2-normalized); the explicit norms keep the value exact against
// float32 rounding of the normalization.
func cosine32(a, b []float32) float64 {
	n := min(len(a), len(b))
	var dot, na, nb float64
	for i := range n {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

var errAdmitterNotWired = errNoAdmitter{}

type errNoAdmitter struct{}

func (errNoAdmitter) Error() string { return "dispatch admitter not wired" }

// equivSpecFromRequest parses the request data for the probe dispatch — the
// probe rides backend-test whose spec parse tolerates absence.
func equivSpecFromRequest(data json.RawMessage) *backendSpec {
	var spec backendSpec
	if len(data) > 0 {
		_ = json.Unmarshal(data, &spec)
	}
	return &spec
}
