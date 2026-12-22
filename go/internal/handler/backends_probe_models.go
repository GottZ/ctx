package handler

// backend-test probes "models" and "window" (issue #701).
//
// "models" sends, per model the row resolves for its roles, the smallest real
// request of that kind — a one-token chat (the chatProbe seam, the same call
// probe "chat" makes) or the embedding of one word (embed.Embed, the call a
// query makes) — instead of asking only whether the base URL answers. A row on
// a server that does not serve its model answered `reachable: true` before;
// now the failed request is named, and where the server lists its models the
// missing one is named as not served, with the list. For a row with the
// synthesis role the answer adds its window: what it declares, what its server
// reports (backends.DiscoverWindow) and the operator floor
// (pool.external_num_ctx_fallback).
//
// "window" answers only the window, for a pool row (id) or an UNSAVED spec
// (base_url, protocol, provider_class, model_map, api_key_ref, scope): the
// seed and init ask it before they write a chat row, so the row is written
// with the window its server runs instead of without one. On the ollama wire a
// model Ollama has not loaded names no window; the probe then sends the
// one-token chat a first call would send (Ollama loads the model with the
// window it runs without a num_ctx) and reads again. A server that has none of
// the paths a window is read from (404) is sent the same chat before anybody
// is asked for the window: a base_url with a wrong path answers 404 to it as
// well, and the answer then names that (reasonNoAPI, #708).
//
// Both name the model a chat request carries: extra_body.model, where a row on
// the openai wire sets one, is merged over the model_map's
// (backends.SentChatModel).
//
// Cost: one completion token per chat model per probe, on a metered backend
// too — the same as probe "chat". Every request is admitted (dispatch, I-D1).

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
)

// Probe names of backend-test (backendSpec.Probe).
const (
	probeModels = "models"
	probeWindow = "window"
)

// probeEmbedText is the one word the embed probe embeds.
const probeEmbedText = "probe"

// servedModelsCap bounds the model names a probe answer lists.
const servedModelsCap = 20

// modelCheck is the outcome of one model's request.
type modelCheck struct {
	// Model is the name the request carried.
	Model string `json:"model"`
	// Replaces are the row's model_map names that extra_body.model replaced
	// on the wire (backends.SentChatModel); absent where the request carried the
	// model_map's own.
	Replaces []string `json:"replaces,omitempty"`
	// Kind is chat or embed: the request that was sent.
	Kind string `json:"kind"`
	// Roles are the row's roles this model serves.
	Roles []string `json:"roles"`
	// Check is "ok" or "error: <class>" (backends.Classify).
	Check string `json:"check"`
	// Served is set when the request failed and the server's model list could
	// be read: whether it lists the model.
	Served *bool `json:"served,omitempty"`
	// ServedModels is that list when it lacks the model.
	ServedModels []string `json:"served_models,omitempty"`
}

// windowReport is the window of a row's synthesis model.
type windowReport struct {
	// Declared is the row's num_ctx (0 = none).
	Declared int `json:"declared"`
	backends.WindowDiscovery
	// Auto is what a question plans an openrouter-class row of the pool with
	// that declares none; absent for every other row and an unsaved spec.
	Auto *autoWindow `json:"auto,omitempty"`
	// Fallback is pool.external_num_ctx_fallback for the caller (0 = unset):
	// the window a row without one is planned with.
	Fallback int `json:"fallback"`
	// ServedModels is the server's model list when it does not know the model
	// (reason not_listed or not_served).
	ServedModels []string `json:"served_models,omitempty"`
}

// autoWindow is the window an openrouter-class row gets per request
// (llm.AutoWindow): its best provider's, less the completion reserve. Tokens 0
// = none, and Reason says why: off (pool.openrouter_window_ttl is 0) or
// no_provider_window (the discovery failed, or names no window above the
// reserve). Such a row refuses
// every question like any other without a window, unless the fallback plans it.
type autoWindow struct {
	Tokens int    `json:"tokens"`
	Reason string `json:"reason,omitempty"`
}

// autoWindowOf resolves it the way a question does, over the discovery cache
// the questions share. nil for a row it does not apply to, and for an unsaved
// spec: a wrong key in a draft would make that cache back off for the row the
// questions use, which has the same host and model.
func (h *ManageHandler) autoWindowOf(ctx context.Context, b *backends.Backend) *autoWindow {
	if b.ID == "" || b.ProviderClass != backends.ProviderOpenRouter || b.NumCtx > 0 {
		return nil
	}
	ttl := h.openRouterTTL(ctx)
	if ttl <= 0 {
		return &autoWindow{Reason: "off"}
	}
	if n := llm.AutoWindow(ctx, b, backends.RoleSynthesis, ttl); n > 0 {
		return &autoWindow{Tokens: n}
	}
	return &autoWindow{Reason: "no_provider_window"}
}

// embedRolesProbe are the roles answered by an embedding, backends.ChatRoles
// those answered by a chat request. Rerank and pinned roles are not probed.
var embedRolesProbe = []string{backends.RoleEmbed, backends.RoleDreamEmbed}

// handleWindowProbe answers backend-test probe "window".
func (h *ManageHandler) handleWindowProbe(w http.ResponseWriter, r *http.Request, req manageRequest, spec *backendSpec) {
	ctx := r.Context()
	cand, failure := h.probeCandidate(ctx, req, spec)
	if probeRefused(w, failure) {
		return
	}
	if failure != "" {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "probe": probeWindow, "failure": failure})
		return
	}
	model := cand.SentChatModel(cand.ModelFor(backends.RoleSynthesis))
	result := map[string]any{"success": true, "probe": probeWindow, "model": model}
	report, check := h.chatWindow(ctx, cand, model, "")
	result["window"] = report
	if check != "" {
		result["check"] = check
	}
	writeJSON(w, http.StatusOK, result)
}

// reasonNoAPI is the window reason of a base_url that answered 404 to every
// request, the one-token chat included: no window given by hand makes a row
// with this base_url answer a question.
const reasonNoAPI = "no_api"

// chatWindow reads the window of model on b. check is the outcome of a chat
// already sent for model ("" = none): on the ollama wire a model that is not
// loaded is loaded by the one-token chat when none was sent, and its outcome
// is returned. So is the outcome of the chat that tells a server without a
// window endpoint from a base_url with a wrong path — sent only where the
// window would have to be given by hand.
func (h *ManageHandler) chatWindow(ctx context.Context, b *backends.Backend, model, check string) (windowReport, string) {
	report := windowReport{Declared: b.NumCtx, Fallback: h.windowFallback(ctx), Auto: h.autoWindowOf(ctx, b)}
	report.WindowDiscovery = backends.DiscoverWindow(ctx, b, model)
	if report.Tokens == 0 && report.Reason == "not_loaded" && b.Protocol == backends.ProtocolOllama && check == "" {
		check = admittedChatCheck(ctx, h.admitter, b, model, ollamaLoadTimeout, loadChat)
		if check == "ok" {
			report.WindowDiscovery = backends.DiscoverWindow(ctx, b, model)
		}
	}
	if report.Reason == backends.ReasonNoEndpoint && report.Declared == 0 && report.Fallback == 0 && check == "" {
		var sendErr error
		check = admittedChatCheck(ctx, h.admitter, b, model, probeChatTimeout, func(ctx context.Context, b backends.Backend) (any, error) {
			out, err := chatProbe(ctx, b)
			sendErr = err
			return out, err
		})
		var status *httpx.StatusError
		if errors.As(sendErr, &status) && status.Code == http.StatusNotFound {
			report.Reason = reasonNoAPI
		}
	}
	if report.Reason == "not_listed" || report.Reason == "not_served" {
		if list, reason := backends.ServedModels(ctx, b); reason == "" {
			report.ServedModels = capModelNames(list)
		}
	}
	return report, check
}

// windowFallback is pool.external_num_ctx_fallback as the caller's request
// sees it; 0 without a config store (unit rigs).
func (h *ManageHandler) windowFallback(ctx context.Context) int {
	if h.cfg == nil {
		return 0
	}
	if c := h.cfg.SnapshotForRequest(ctx); c != nil {
		return c.Pool.ExternalNumCtxFallback
	}
	return 0
}

// openRouterTTL is pool.openrouter_window_ttl as the caller's request sees
// it: 0 turns the AUTO window of openrouter-class rows off. Without a config
// store (unit rigs) it is the registry default.
func (h *ManageHandler) openRouterTTL(ctx context.Context) time.Duration {
	c := (*config.Config)(nil)
	if h.cfg != nil {
		c = h.cfg.SnapshotForRequest(ctx)
	}
	if c == nil {
		c = config.Defaults()
	}
	return time.Duration(c.Pool.OpenRouterWindowTTL) * time.Second
}

// sentModelOf is the model the calls of a chat role ask b for: the web chat's
// stream for role chat, a pipeline's chat for the others.
func sentModelOf(b *backends.Backend, role string, spec backends.ModelSpec) string {
	if role == backends.RoleChat {
		return b.SentStreamModel(spec)
	}
	return b.SentChatModel(spec)
}

// probeModelsOf runs probe "models" over the row: one request per model and
// kind, in role order. checks gets "model_<m>" for every chat model, the key
// probe "chat" writes, so the older answer shape stays complete.
func (h *ManageHandler) probeModelsOf(ctx context.Context, b *backends.Backend, checks map[string]string) ([]modelCheck, *windowReport) {
	// One bound over every request of the probe, so the answer leaves before
	// ctxd's 120 s WriteTimeout and the CLI's 120 s call budget even when
	// several models load in turn: a request that meets it reads timeout.
	ctx, cancel := context.WithTimeout(ctx, probeModelsBudget)
	defer cancel()
	var out []modelCheck
	index := map[string]int{}
	for _, role := range b.Roles {
		kind := ""
		switch {
		case slices.Contains(backends.ChatRoles, role):
			kind = "chat"
		case slices.Contains(embedRolesProbe, role):
			kind = "embed"
		default:
			continue
		}
		spec := b.ModelFor(role)
		mapped := spec.Model
		model := mapped
		if kind == "chat" {
			model = sentModelOf(b, role, spec)
		}
		key := kind + "\x00" + model
		i, seen := index[key]
		if !seen {
			i = len(out)
			index[key] = i
			out = append(out, modelCheck{Model: model, Kind: kind})
		}
		out[i].Roles = append(out[i].Roles, role)
		if mapped != model && !slices.Contains(out[i].Replaces, mapped) {
			out[i].Replaces = append(out[i].Replaces, mapped)
		}
	}
	var served []string
	listRead := false
	for i := range out {
		c := &out[i]
		switch {
		case c.Model == "":
			c.Check = "error: no model in model_map"
			continue
		case c.Kind == "chat" && b.Protocol == backends.ProtocolOllama:
			// Ollama loads a model on its first request: give it the load's bound.
			c.Check = admittedChatCheck(ctx, h.admitter, b, c.Model, ollamaLoadTimeout, loadChat)
			checks["model_"+c.Model] = c.Check
		case c.Kind == "chat":
			c.Check = chatCheck(ctx, h.admitter, b, c.Model)
			checks["model_"+c.Model] = c.Check
		default:
			e := *b
			e.Model = c.Model
			_, err := h.admittedEmbed(ctx, e, probeEmbedText, embed.PrefixDocument)
			c.Check = embedCheck(err, b)
		}
		if c.Check == "ok" {
			continue
		}
		if !listRead {
			// nil when the list cannot be read: nothing is said about serving.
			listRead = true
			served, _ = backends.ServedModels(ctx, b)
		}
		if served == nil {
			continue
		}
		has := slices.ContainsFunc(served, func(s string) bool {
			return s == c.Model || (b.Protocol == backends.ProtocolOllama && backends.OllamaSameModel(s, c.Model))
		})
		c.Served = &has
		if !has {
			c.ServedModels = capModelNames(served)
		}
	}
	if !b.HasRole(backends.RoleSynthesis) {
		return out, nil
	}
	model := b.SentChatModel(b.ModelFor(backends.RoleSynthesis))
	sent := ""
	for _, c := range out {
		if c.Kind == "chat" && c.Model == model {
			sent = c.Check
		}
	}
	report, _ := h.chatWindow(ctx, b, model, sent)
	return out, &report
}

// ollamaLoadTimeout bounds the one-token chat that loads a model Ollama has
// not loaded, to read its window: a first load of a large model from disk
// takes tens of seconds (Ollama's own load timeout is five minutes), more than
// probe "chat"'s 15 s. It stays under ctxd's 120 s WriteTimeout and the CLI's
// 120 s call budget, so the answer still reaches the seed.
const ollamaLoadTimeout = 90 * time.Second

// probeModelsBudget bounds the whole of probe "models" (see probeModelsOf).
const probeModelsBudget = 100 * time.Second

// loadChat is chatProbe's call with ollamaLoadTimeout, carrying the row's
// declared num_ctx as a chain call would (llm/chain.go): Ollama reloads a
// model whose window changes, so a probe without it would reload the model at
// Ollama's default and the next question at the declared window again. On a
// row that declares a window, /api/ps then shows that window: what ctx sends
// is what Ollama runs.
func loadChat(ctx context.Context, b backends.Backend) (any, error) {
	opts := llm.ProbeOptions()
	if b.NumCtx > 0 {
		opts.NumCtx = b.NumCtx
	}
	return llm.Chat(ctx, b, "You are a connectivity probe.", "Reply with: ok", opts, ollamaLoadTimeout)
}

// chatCheck sends the one-token probe of model on b under a dispatch lease
// (MW3: interactive, the admin waits) and renders the outcome as a check
// value. The lease, the timeout and the value are probe "chat"'s.
func chatCheck(ctx context.Context, adm dispatch.Admitter, b *backends.Backend, model string) string {
	return admittedChatCheck(ctx, adm, b, model, probeChatTimeout, chatProbe)
}

// admittedChatCheck is chatCheck with the wire call and its bound given.
func admittedChatCheck(ctx context.Context, adm dispatch.Admitter, b *backends.Backend, model string,
	timeout time.Duration, send func(context.Context, backends.Backend) (any, error),
) string {
	if adm == nil {
		// No unadmitted wire call (I-D1) — fail loudly instead.
		return "error: dispatch admitter not wired"
	}
	lease, runCtx, err := adm.Acquire(ctx, dispatch.Request{
		Target:     dispatch.Target{Origin: b.Host}, // Acquire normalizes defensively
		Class:      dispatch.ClassInteractive,
		Role:       backends.RoleChat,
		DeadlineIn: timeout, // admission-anchored hint (rule V1)
	})
	if err != nil {
		// Acquire-error doctrine (§4.3): no attempt, no Classify, no health
		// report — the probe result stays generic.
		return "error: admission rejected"
	}
	defer lease.Release()
	probe := *b
	probe.Model = model
	probe.ExtraBody = probeExtraBody(b.ExtraBody)
	if _, err := send(runCtx, probe); err != nil {
		return "error: " + b.Classify(err).String()
	}
	return "ok"
}

// probeAnswerCapKeys are the extra_body keys that set the length of an
// answer. The row's extra_body is merged over the wire's own fields
// (llm.applyOpenAIBodyExtras, llm.buildAnthropicBody), and a numeric
// max_tokens there is the documented per-row cap: kept on the probe, it would
// lift the probe's one token to the row's cap (#704 review).
var probeAnswerCapKeys = []string{"max_tokens", "max_completion_tokens"}

// probeExtraBody is the extra_body a probe's chat carries: the row's, without
// the answer-length keys, so the wire's one token (llm.ProbeOptions) is the
// cap. Every other key — provider routing, privacy, thinking switches — stays.
// The row's map is never written (it is the pool snapshot's).
func probeExtraBody(extra map[string]any) map[string]any {
	if !slices.ContainsFunc(probeAnswerCapKeys, func(k string) bool { _, ok := extra[k]; return ok }) {
		return extra
	}
	out := maps.Clone(extra)
	for _, k := range probeAnswerCapKeys {
		delete(out, k)
	}
	return out
}

// embedCheck renders the outcome of an embed probe on b. A refusal of ctx itself — the
// answer is no vector ctx can store (shorter than the column, another length
// than the model's register row) — carries its own words after the class:
// "server_fault" alone would point at the server for a model that answered.
func embedCheck(err error, b *backends.Backend) string {
	if err == nil {
		return "ok"
	}
	if errors.Is(err, errAdmitterNotWired) {
		return "error: dispatch admitter not wired"
	}
	class := b.Classify(err)
	var se *httpx.StatusError
	if class == backends.ClassServerFault && !errors.As(err, &se) && !httpx.IsBackendUnavailable(err) &&
		strings.HasPrefix(err.Error(), "embed: ") {
		return "error: " + class.String() + ": " + err.Error()
	}
	return "error: " + class.String()
}

// capModelNames bounds a served-model list for an answer.
func capModelNames(list []string) []string {
	if len(list) > servedModelsCap {
		return append(list[:servedModelsCap:servedModelsCap], "…")
	}
	return list
}

// windowlessSynthesisWarning names a row that serves synthesis without a
// window, where nothing resolves one at runtime: every question through it
// ends in `synthesis failed` (promptguard.ErrUndeclaredWindow, E10). An
// openrouter-class row resolves its window per request (AUTO) while
// pool.openrouter_window_ttl is on, and pool.external_num_ctx_fallback plans
// every row without one; neither case is named. "" = nothing to say.
func (h *ManageHandler) windowlessSynthesisWarning(ctx context.Context, b *backends.Backend) string {
	if !b.HasRole(backends.RoleSynthesis) || windowResolved(b, h.openRouterTTL(ctx) > 0, h.windowFallback(ctx)) {
		return ""
	}
	return b.Name + " serves synthesis and declares no context window (num_ctx), and pool.external_num_ctx_fallback " +
		"is unset: every question it is asked ends in `synthesis failed`. `ctx backends test <id>` reads the window " +
		"its server reports; declare it with num_ctx"
}

// probeRefused answers a probe that its row's backend-create would refuse —
// a ctx model key on a plain http:// base_url without
// confirm_plaintext_credential (unsavedCandidate, B24) — the way the create
// answers it: a 400 with the same text. It is a refusal of the request, not a
// probe outcome, and nothing was sent. false = not refused.
func probeRefused(w http.ResponseWriter, failure string) bool {
	if failure != plaintextModelKeyRefusal {
		return false
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": failure})
	return true
}

// probeCandidate is the backend a probe runs against: the pool row of
// req.ID, or an UNSAVED one built from spec when it carries a base_url (the
// dialog's and the seed's case). A secret that does not resolve leaves the
// candidate keyless — the 401 then surfaces as the probe's verdict (pool
// Reload doctrine). failure names why there is none.
func (h *ManageHandler) probeCandidate(ctx context.Context, req manageRequest, spec *backendSpec) (*backends.Backend, string) {
	if spec.BaseURL == nil || *spec.BaseURL == "" {
		if req.ID == "" {
			return nil, "id or a spec with base_url required"
		}
		b := h.poolBackendByID(req.ID)
		if b == nil {
			return nil, "backend not found"
		}
		cand := *b
		return &cand, ""
	}
	// The backend dialog's edit sends its draft WITH the row's id: the write
	// it precedes is backend-update. Its key resolves in the row's scope,
	// which update keeps (immutable), never in one the draft names or leaves
	// out — a tenant row's draft would otherwise resolve an operator secret
	// of the same name in _global and send it to the tenant's host (#704
	// review). In that scope, an unchanged host and ref resolve the key the
	// row's own calls send, and the plaintext check stays unarmed as the
	// update's does (gateBackendUpdate); a moved host or another ref arms it.
	// A spec without an id precedes a create and always arms.
	armed := true
	if req.ID != "" {
		if prev := h.poolBackendByID(req.ID); prev != nil {
			draft := *spec
			draft.Scope = &prev.Scope
			var keys map[string]json.RawMessage
			_ = json.Unmarshal(req.Data, &keys)
			if _, sent := keys["metadata"]; !sent {
				// A draft without the key leaves the row's metadata in place,
				// as the update does (applySpec): the row's model-list rule
				// holds. With null it clears it there and here (#732).
				draft.Metadata = prev.Metadata
			}
			spec = &draft
			armed = prev.Host != *spec.BaseURL || spec.APIKeyRef == nil || prev.APIKeyRef != *spec.APIKeyRef
		}
	}
	return h.unsavedCandidate(ctx, spec, armed)
}
