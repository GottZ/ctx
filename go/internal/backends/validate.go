package backends

import (
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/GottZ/ctx/internal/prompts"
	"github.com/GottZ/ctx/internal/ssrfguard"
)

// FieldError is one 422-grade validation failure, addressable by field.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// EmbedEquivalenceThreshold is the minimum per-sample cosine (over the
// DB-relevant 1024-truncated, L2-normalized vectors) at which the
// embed-equivalence probe declares an external backend's vector space
// equivalent to the local reference. Empirically anchored (2026-08-04,
// llama-embed CPU-quant vs DGX qwen3-embedding-8b): same weights across a
// precision/quantization boundary measure 0.9972–0.9986 over a 7-sample
// corpus incl. Umlaute, code and symbol noise; a genuinely different model
// lands far below 0.99. 0.995 separates the two populations with margin on
// both sides.
const EmbedEquivalenceThreshold = 0.995

// headerDenylist blocks credential-carrier headers in extra_headers
// (case-insensitive exact matches; suffix patterns below). The escape hatch
// is api_key_ref — same pattern as F2's secret_ref rule ("create the secret
// first"). Without this, {"extra_headers":{"Authorization":"Bearer sk-…"}}
// would put a plaintext provider key into context_backends, every
// list/create response AND (via the audit hook) forever into the
// append-only context_settings_audit.
var headerDenylist = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"x-api-key":           true,
}

// bodyCredentialKeys blocks credential-semantic fields anywhere in
// extra_body (recursive walk — the field is small by construction).
var bodyCredentialKeys = map[string]bool{
	"api_key": true, "apikey": true, "api-key": true,
	"token": true, "secret": true, "password": true, "authorization": true,
}

// federationHeaderPrefixes are the names of the hop contract between ctx
// instances (internal/fedhop, design/04 §4.3): ctx sets them on the wire
// itself, so a row may set none — on every provider class. X-Ctx- covers the
// older spelling. The psql path, which skips this validation, is covered on
// every model wire call by fedhop.Stamp, which removes both prefixes; the
// backend-test reachability probe (probeBackendURL) and the OpenRouter
// endpoint discovery (EndpointCache.fetch, orwindow.go) are not stamped yet
// and still send a psql-written row's headers as they are.
var federationHeaderPrefixes = []string{"ctx-", "x-ctx-"}

// deniedHeader says why name may not be an extra_headers key ("" = allowed):
// a reserved federation header, or a credential carrier.
func deniedHeader(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, p := range federationHeaderPrefixes {
		if strings.HasPrefix(n, p) {
			return "is a reserved federation header — ctx sets it on the wire itself"
		}
	}
	if CredentialHeader(n) {
		return "is a credential carrier — use api_key_ref (create the secret first)"
	}
	return ""
}

// CredentialHeader reports whether a header of this name carries a
// credential: the denylist of extra_headers (Authorization,
// Proxy-Authorization, Cookie, x-api-key) and every name that ends in
// -token, -key, _token or _key, case-insensitive. extra_headers refuses
// such a name; the call archive (issue #697) uses the same reading for the
// headers whose values archive.headers = no-credentials leaves out.
func CredentialHeader(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	return headerDenylist[n] || strings.HasSuffix(n, "-token") || strings.HasSuffix(n, "-key") ||
		strings.HasSuffix(n, "_token") || strings.HasSuffix(n, "_key")
}

func findCredentialBodyKey(m map[string]any) string {
	for k, v := range m {
		if bodyCredentialKeys[strings.ToLower(k)] {
			return k
		}
		if nested, ok := v.(map[string]any); ok {
			if hit := findCredentialBodyKey(nested); hit != "" {
				return k + "." + hit
			}
		}
	}
	return ""
}

// DeriveLocality classifies a base_url host for the egress audit dimension:
// loopback/localhost → local, private ranges + single-label hostnames
// (docker service names) → lan, everything publicly routable → external.
// No DNS resolution happens here — classification is static so validation
// stays deterministic and network-free.
func DeriveLocality(baseURL string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("unparseable URL")
	}
	// Lower-case and drop the root dot: "LOCALHOST" and "localhost." resolve
	// exactly like "localhost", and "llama-cpu." is still a single label.
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "", fmt.Errorf("URL has no host")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return LocalityLocal, nil
	}
	if ip := net.ParseIP(host); ip != nil {
		switch {
		case ip.IsLoopback(), ip.IsUnspecified():
			// 0.0.0.0 / [::] connect to the local host on Linux.
			return LocalityLocal, nil
		case ip.IsPrivate(), ip.IsLinkLocalUnicast():
			return LocalityLAN, nil
		default:
			return LocalityExternal, nil
		}
	}
	if !strings.Contains(host, ".") {
		// Single-label hostname: docker service / LAN mDNS — not publicly
		// routable by construction.
		return LocalityLAN, nil
	}
	return LocalityExternal, nil
}

// ValidateBackend checks one complete row state (create payload, or the
// merge of an existing row with an update patch). Returned FieldErrors are
// 422-grade; warnings ship in the success response. Confirm mechanics
// (trust elevation) live at the handler — they need the previous state and
// the request flag, not the row.
//
// The trust elevation guard and this validation are the same opsec edge in
// two directions: a backend becoming more trusted and content becoming less
// sensitive both open the same flow.
func ValidateBackend(b *Backend) (warnings []string, errs []FieldError) {
	errs = append(errs, validateIdentity(b)...)
	w, e := validateRoles(b)
	warnings = append(warnings, w...)
	errs = append(errs, e...)
	errs = append(errs, validateCarriers(b)...)
	errs = append(errs, validateThinking(b)...)
	errs = append(errs, validatePrompts(b)...)
	warnings = append(warnings, promptsShadowedByARole(b)...)
	warnings = append(warnings, gatesUnread(b)...)
	errs = append(errs, validatePins(b)...)
	errs = append(errs, validateAnthropic(b)...)
	errs = append(errs, validateForeignLoadProbe(b)...)
	errs = append(errs, validatePromptFloor(b)...)
	errs = append(errs, validateModelList(b)...)
	errs = append(errs, validateDispatchExternalLimits(b)...)
	w, e = validateCtx(b)
	warnings = append(warnings, w...)
	errs = append(errs, e...)
	return warnings, errs
}

// dispatchExternalIntLimits / dispatchExternalBoolLimits are the external
// opt-in keys of the admission dispatcher (wave A03-W3, design/03 §3.2) —
// the same names internal/dispatch derives policy from (policy.go
// limitInternalReserved / limitExternalOffer / limitExternalMaxInflight;
// dispatch is a leaf and backends does not import it, the owner side pins
// the pair: events TestDispatchExternalLimitsWritePathAndDerivationAgree).
var (
	dispatchExternalIntLimits  = []string{"internal_reserved_slots", "external_max_inflight"}
	dispatchExternalBoolLimits = []string{"external_offer"}
)

// validateDispatchExternalLimits checks the FORM of the external limits keys
// on the write path (design/03 §3.2): internal_reserved_slots and
// external_max_inflight an integer 1..math.MaxInt32, external_offer a bool —
// a 422 at write time instead of a WARN at the next policy derivation; since
// A03-W10 also abort_settle_ms (abortSettleForm). What needs more than this
// one row (the merge against slots, R <= slots-1, the target kind, the MAX
// of abort_settle_ms) stays in the derivation. Every other limits key stays
// unvalidated as before.
func validateDispatchExternalLimits(b *Backend) (errs []FieldError) {
	for _, key := range dispatchExternalIntLimits {
		v, ok := b.Limits[key]
		if !ok {
			continue
		}
		if !positiveInteger(v) {
			errs = append(errs, FieldError{"limits." + key, "must be an integer from 1 to 2147483647"})
		}
	}
	for _, key := range dispatchExternalBoolLimits {
		v, ok := b.Limits[key]
		if !ok {
			continue
		}
		if _, isBool := v.(bool); !isBool {
			errs = append(errs, FieldError{"limits." + key, "must be true or false"})
		}
	}
	if v, ok := b.Limits[limitAbortSettle]; ok && !abortSettleForm(v) {
		errs = append(errs, FieldError{"limits." + limitAbortSettle,
			fmt.Sprintf(`must be an object {"stream": ms, "nonstream": ms} with integer values from 0 to %d`, abortSettleMaxMs)})
	}
	return errs
}

// limitAbortSettle / abortSettleMaxMs are dispatch's abort_settle_ms key and
// its bound (A03-W10, design/03 §3.2; dispatch.AbortSettleMaxMs — the same
// leaf rule as the external keys above, pinned equal by events'
// TestAbortSettleWritePathAndDerivationAgree).
const (
	limitAbortSettle = "abort_settle_ms"
	abortSettleMaxMs = 30000
)

// abortSettleForm is the write path's form check of abort_settle_ms: an
// object with no fields but stream and nonstream (each optional), every
// value an integer 0..abortSettleMaxMs — the rule of the derivation
// (dispatch parseAbortSettle), as a 422 at write time instead of a WARN and a
// 0 at the next derivation.
func abortSettleForm(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	for k, f := range m {
		if k != "stream" && k != "nonstream" {
			return false
		}
		var n float64
		switch x := f.(type) {
		case float64:
			n = x
		case int:
			n = float64(x)
		case int64:
			n = float64(x)
		default:
			return false
		}
		if n < 0 || n > abortSettleMaxMs || n != math.Trunc(n) {
			return false
		}
	}
	return true
}

// validateForeignLoadProbe guards metadata.foreign_load_probe (W06-8,
// design/06 §4.9). The marker makes the status collector GET <origin>/metrics
// every tick and publish the reading in the server-admin status frame — an
// observation of the GPU host the server operator runs, so it is legal on a
// shared row only: a tenant row carrying it is refused, whatever the value.
// Both tiers write backends through the same backend-create/-update path; a
// tenant-admin's rows are pinned to its home scope before this runs, and a
// tenant-admin cannot update a '_global' row at all, so this scope rule alone
// keeps the marker server-admin-only. The value must name a known probe kind;
// a typo would otherwise switch the detector off silently (ForeignLoadProbe
// resolves an unknown value to "not probed").
func validateForeignLoadProbe(b *Backend) []FieldError {
	raw, ok := b.Metadata[foreignLoadProbeKey]
	if !ok {
		return nil
	}
	if b.EgressGuarded() {
		return []FieldError{{"metadata.foreign_load_probe",
			"foreign load probing observes the GPU host and is reserved to _global (server-admin) backends"}}
	}
	if v, isStr := raw.(string); !isStr || !slices.Contains(foreignLoadProbeKinds, v) {
		return []FieldError{{"metadata.foreign_load_probe", "must be one of: " + strings.Join(foreignLoadProbeKinds, ", ")}}
	}
	return nil
}

// validatePromptFloor guards metadata.prompt_floor (#721): the value must
// name a known counter. A typo would otherwise switch the check off
// silently. Any scope may carry it: the check only ever decides about the
// row that declares it, and the most a wrong declaration does is make the
// gateway pass that row over.
func validatePromptFloor(b *Backend) []FieldError {
	raw, ok := b.Metadata[promptFloorKey]
	if !ok {
		return nil
	}
	if v, isStr := raw.(string); !isStr || !slices.Contains(promptFloorKinds, v) {
		return []FieldError{{"metadata.prompt_floor", "must be one of: " + strings.Join(promptFloorKinds, ", ")}}
	}
	return nil
}

// validateModelList guards metadata.model_list (#732): the value must name a
// known rule. A typo would otherwise leave the one-entry rule on silently.
// Any scope may carry it: it only narrows what the row's own server list is
// read to say about the row.
func validateModelList(b *Backend) []FieldError {
	raw, ok := b.Metadata[modelListKey]
	if !ok {
		return nil
	}
	if v, isStr := raw.(string); !isStr || !slices.Contains(modelListKinds, v) {
		return []FieldError{{"metadata.model_list", "must be one of: " + strings.Join(modelListKinds, ", ")}}
	}
	return nil
}

// validateIdentity covers name, URL, enums and the locality cross-check.
func validateIdentity(b *Backend) (errs []FieldError) {
	if strings.TrimSpace(b.Name) == "" {
		errs = append(errs, FieldError{"name", "name is required"})
	}

	u, err := url.Parse(b.Host)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
		errs = append(errs, FieldError{"base_url", "must be an absolute http(s) URL"})
	case u.User != nil:
		// Pool-side pendant of the config check V7. userinfo in base_url
		// bypasses the field-name-based secret masking everywhere the host
		// flows: it is echoed by every backend list/create response (the
		// handler redacts api_key, not the URL), lands in error logs, and
		// via the audit hook permanently in the append-only settings audit.
		// Same opsec edge as headerDenylist above, same escape hatch:
		// api_key_ref. The message never echoes anything derived from the
		// input — url.Redacted() masks only the password and would still
		// carry the username.
		errs = append(errs, FieldError{"base_url",
			"credentials in base_url are not allowed (they would leak into every list response, log line and the append-only audit) — use api_key_ref instead: create the secret first"})
	}

	errs = append(errs, validateVersionedRoot(b)...)
	errs = append(errs, validateEgressTarget(b)...)

	switch b.Protocol {
	case ProtocolOpenAI, ProtocolOllama, ProtocolAnthropic, "rerank":
	default:
		errs = append(errs, FieldError{"protocol", "must be one of: openai, ollama, anthropic, rerank"})
	}

	switch b.ProviderClass {
	case ProviderGeneric, ProviderLlamaCpp, ProviderOpenRouter, ProviderCtx:
	default:
		errs = append(errs, FieldError{"provider_class", "must be one of: generic, llamacpp, openrouter, ctx"})
	}

	// metadata.score_domain is the rerank dialect slot (see ScoreDomain).
	// Reject unknown values at write time so the runtime auto-fallback in
	// ScoreDomain never silently swallows a typo like "probabilty".
	if raw, ok := b.Metadata[scoreDomainKey]; ok {
		v, isStr := raw.(string)
		if !isStr || (v != ScoreDomainAuto && v != ScoreDomainLogit && v != ScoreDomainProbability) {
			errs = append(errs, FieldError{"metadata.score_domain", "must be one of: auto, logit, probability"})
		}
	}

	if !ValidTrust(b.Trust) {
		errs = append(errs, FieldError{"trust", "must be one of: full-trust, no-credentials, non-personal, public"})
	}

	// locality is NOT freely choosable: the egress audit (partial index on
	// backend_locality='external') depends on it. A public host declared
	// 'lan' would silently drop its calls from the egress trail.
	switch b.Locality {
	case LocalityLocal, LocalityLAN, LocalityExternal:
		if derived, derr := DeriveLocality(b.Host); derr == nil &&
			derived == LocalityExternal && b.Locality != LocalityExternal {
			errs = append(errs, FieldError{"locality",
				fmt.Sprintf("host is publicly routable — locality must be 'external', not %q", b.Locality)})
		}
	case "":
		errs = append(errs, FieldError{"locality", "locality is required (derive: local|lan|external)"})
	default:
		errs = append(errs, FieldError{"locality", "must be one of: local, lan, external"})
	}

	if b.NumCtx < 0 {
		errs = append(errs, FieldError{"num_ctx", "must be >= 0"})
	}
	return errs
}

// validateVersionedRoot rejects a base_url that already carries the version
// segment. The openai and rerank wire paths append it themselves
// (/v1/chat/completions, /v1/embeddings, /v1/rerank; openrouter additionally
// /v1/key, /v1/endpoints/zdr and /v1/models/…/endpoints). A base_url ending
// in /v1 — the form most cloud SDK examples teach — therefore double-segments
// EVERY call to /v1/v1/… and fails in three disconnected-looking ways
// (issue #21): probe unreachable, window discovery 404 → fail-closed
// synthesis, chat 404. Silent acceptance here is what made that hard to
// diagnose, so it is a 422. ollama protocol stays out: its wire appends
// /api/…, so a /v1 root there is odd but does not double.
// validateEgressTarget closes the two base_url shapes behind GHSA 2026-10-31
// §3 (tenant-admin SSRF):
//
//   - '?' or '#' anywhere in base_url. Every wire builds its URL as
//     base_url + "/v1/..." by string concatenation, so a query or fragment
//     marker turns the appended API path into query/fragment text that is
//     never routed: "http://internal:9200/_search#" POSTs the request body to
//     /_search instead of /v1/chat/completions. No legitimate API root
//     carries either, so the rule holds for every scope.
//   - a tenant-owned row (EgressGuarded) whose host is not publicly routable
//     (DeriveLocality local/lan: loopback, RFC 1918, link-local, unspecified,
//     single-label docker names). LAN backends stay a server-admin choice on
//     '_global' rows. This is the static, network-free half; the wire clients
//     re-check every resolved address at dial time (ssrfguard), which also
//     covers public names that resolve privately and redirects.
//
// Unparseable URLs are left to the absolute-URL rule above (one error each).
func validateEgressTarget(b *Backend) []FieldError {
	var errs []FieldError
	if strings.ContainsAny(b.Host, "?#") {
		errs = append(errs, FieldError{"base_url",
			"base_url must not contain '?' or '#' — wire paths are appended to it, and a query or fragment would cut them off"})
	}
	if b.EgressGuarded() {
		if loc, err := DeriveLocality(b.Host); err == nil && (loc != LocalityExternal || literalIPDenied(b.Host)) {
			errs = append(errs, FieldError{"base_url",
				"a tenant backend needs a publicly routable host — loopback, private, link-local, special-purpose and single-label hosts are reserved to _global (server-admin) backends"})
		}
	}
	return errs
}

// literalIPDenied reports whether base_url names a literal IP in the dial-time
// deny-list (ssrfguard.IsDeniedIP: CGNAT 100.64/10, 198.18/15, 240/4, NAT64
// local-use and any 64:ff9b::/96 address embedding a refused IPv4,
// multicast, documentation ranges …). DeriveLocality only knows the net.IP
// predicates and calls those ranges "external"; without this the write path
// would admit a row the guarded client then refuses on every call. Hostnames
// stay to the dial-time check (no DNS here).
func literalIPDenied(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	ip := net.ParseIP(strings.TrimSuffix(u.Hostname(), "."))
	return ip != nil && ssrfguard.IsDeniedIP(ip)
}

func validateVersionedRoot(b *Backend) []FieldError {
	// TrimSpace: copy-paste with trailing whitespace is the realistic entry
	// path for exactly the audience this guard protects; ToLower: /V1 404s
	// case-sensitively anyway, but with the same three disconnected symptoms
	// this guard exists to prevent.
	root := strings.ToLower(strings.TrimRight(strings.TrimSpace(b.Host), "/"))
	if !strings.HasSuffix(root, "/v1") {
		return nil
	}
	switch {
	case b.ProviderClass == ProviderOpenRouter:
		return []FieldError{{"base_url",
			"openrouter-class base_url is the API root WITHOUT the version segment (wire paths append /v1/... themselves) — a /v1 root doubles to /v1/v1/... and breaks probe, window discovery and every synthesis"}}
	case b.Protocol == ProtocolOpenAI || b.Protocol == "rerank":
		return []FieldError{{"base_url",
			"base_url is the API root WITHOUT the version segment (the openai/rerank wire paths append /v1/... themselves) — a /v1 root doubles to /v1/v1/... and 404s chat, embeddings and rerank"}}
	case b.Protocol == ProtocolAnthropic:
		// Same doubling on the Messages API: the wire path is
		// {base_url}/v1/messages, the probe {base_url}/v1/models.
		return []FieldError{{"base_url",
			"base_url is the API root WITHOUT the version segment (the anthropic wire appends /v1/messages itself) — use https://api.anthropic.com, not .../v1"}}
	}
	return nil
}

// validateAnthropic covers the row shape the native Messages API wire needs
// (llm/anthropic.go). Every rule here is a runtime failure turned into a 422:
// a keyless row 401s on the first call, a non-external locality would drop
// api.anthropic.com from the egress audit, a missing num_ctx fails synthesis
// closed (promptguard.ErrUndeclaredWindow — there is no window discovery for
// this wire), a non-generic provider class would run the OpenRouter ZDR force
// or the llama.cpp /health probe against a provider that has neither, and an
// embed/rerank role would fall onto the Ollama /api/embed path (embed.go
// dispatches "anything but openai" there) with a vector-space corruption
// risk — the Messages API has no embeddings endpoint at all.
func validateAnthropic(b *Backend) (errs []FieldError) {
	if b.Protocol != ProtocolAnthropic {
		return nil
	}
	if strings.TrimSpace(b.APIKeyRef) == "" {
		errs = append(errs, FieldError{"api_key_ref", "anthropic protocol requires api_key_ref (create the secret first; the key travels as x-api-key)"})
	}
	if b.Locality != "" && b.Locality != LocalityExternal {
		errs = append(errs, FieldError{"locality", "anthropic protocol requires locality 'external' (the Messages API is a hosted provider)"})
	}
	if b.NumCtx <= 0 {
		errs = append(errs, FieldError{"num_ctx", "anthropic protocol requires num_ctx > 0 (no window discovery on this wire; synthesis fails closed without a declared window)"})
	}
	if b.ProviderClass != "" && b.ProviderClass != ProviderGeneric {
		errs = append(errs, FieldError{"provider_class", "anthropic protocol requires provider_class 'generic'"})
	}
	for _, r := range b.Roles {
		if embedRoles[r] || r == RoleRerank {
			errs = append(errs, FieldError{"roles",
				fmt.Sprintf("role %q is not served by the anthropic protocol (the Messages API has no embeddings or rerank endpoint)", r)})
		}
	}
	if raw, ok := b.ExtraBody["effort"]; ok {
		if v, isStr := raw.(string); !isStr || !AnthropicEfforts[v] {
			errs = append(errs, FieldError{"extra_body", "effort must be one of: low, medium, high, xhigh, max"})
		}
	}
	for role, spec := range b.ModelMap {
		if raw, ok := spec.Params["effort"]; ok {
			if v, isStr := raw.(string); !isStr || !AnthropicEfforts[v] {
				errs = append(errs, FieldError{"model_map",
					fmt.Sprintf("role %q: params.effort must be one of: low, medium, high, xhigh, max", role)})
			}
		}
	}
	return append(errs, validateAnthropicCarrierKeys(b)...)
}

// anthropicSamplingKeys are rejected by the Claude 5 models with a 400 and
// removed on every model by Messages API version 2026-10-21
// (platform.claude.com/docs/en/api/versioning). The wire never marshals
// Options' sampling fields; these entries close the extra_body hatch.
var anthropicSamplingKeys = map[string]bool{"temperature": true, "top_p": true, "top_k": true}

// anthropicForeignKeys are request fields of the OpenAI-compatible,
// llama.cpp/vLLM, OpenRouter and Ollama dialects that the Messages API does
// not define — merged top-level they are a 400 on every call. Not a closed
// list of what the API rejects: the extra_body hatch stays open for Messages
// API fields the wire does not model (thinking.display, stop_sequences,
// metadata.user_id, …), so this names the keys a row migrated from an
// openai/ollama row is likely to carry.
var anthropicForeignKeys = map[string]bool{
	"chat_template_kwargs": true, "response_format": true, "reasoning": true, "reasoning_effort": true,
	"seed": true, "frequency_penalty": true, "presence_penalty": true, "logit_bias": true,
	"logprobs": true, "top_logprobs": true, "n": true, "stop": true, "stream_options": true,
	"parallel_tool_calls": true, "max_completion_tokens": true, "min_p": true, "repeat_penalty": true,
	"user": true, "provider": true, "transforms": true, "models": true,
	"format": true, "options": true, "keep_alive": true, "num_ctx": true,
}

// anthropicWireOwnedKeys are fields the anthropic wire builds itself; an
// override from a carrier would replace the request it parses the answer of
// (stream on the non-stream path, the cached system blocks, the closing
// call's tool_choice none — and forced tool_choice is a 400 on Claude Opus
// 5.5). max_tokens is deliberately NOT here: a numeric extra_body.max_tokens
// is the documented per-row cap override on the wires that send extra_body
// (the web chat bounds it: llm.Options.OutputCeiling).
var anthropicWireOwnedKeys = map[string]bool{
	"model": true, "messages": true, "system": true, "stream": true, "tools": true, "tool_choice": true,
}

// anthropicDedicatedParams are the model_map params applyModelParams routes
// into dedicated Options fields; the anthropic wire marshals none of them
// (sampling) or derives max_tokens / ignores think itself, so they never
// reach the body and stay allowed in params.
var anthropicDedicatedParams = map[string]bool{
	"temperature": true, "top_p": true, "top_k": true, "min_p": true, "repeat_penalty": true,
	"presence_penalty": true, "num_predict": true, "max_tokens": true, "think": true,
}

// anthropicOutputConfigKey is merged INTO the wire's output_config
// (llm.buildAnthropicBody), so it must be an object and must not carry the
// effort, which has its own key and precedence.
const anthropicOutputConfigKey = "output_config"

// validateAnthropicCarrierKeys rejects carrier keys the Messages API body
// cannot take (review finding 3): extra_body merges top-level verbatim, and
// model_map params reach the body through applyModelParams' default branch.
func validateAnthropicCarrierKeys(b *Backend) (errs []FieldError) {
	for _, k := range slices.Sorted(maps.Keys(b.ExtraBody)) {
		if msg := anthropicKeyProblem(k, b.ExtraBody[k], false); msg != "" {
			errs = append(errs, FieldError{"extra_body", msg})
		}
	}
	for _, role := range slices.Sorted(maps.Keys(b.ModelMap)) {
		params := b.ModelMap[role].Params
		for _, k := range slices.Sorted(maps.Keys(params)) {
			if msg := anthropicKeyProblem(k, params[k], true); msg != "" {
				errs = append(errs, FieldError{"model_map", fmt.Sprintf("role %q: params.%s", role, msg)})
			}
		}
	}
	return errs
}

// anthropicKeyProblem names why one carrier key cannot reach the Messages
// API body, "" when it can. inParams: the key comes from model_map params,
// where the dedicated-field keys never reach the body.
func anthropicKeyProblem(k string, v any, inParams bool) string {
	if inParams && anthropicDedicatedParams[k] {
		return ""
	}
	switch {
	case anthropicSamplingKeys[k]:
		return fmt.Sprintf("%s is a sampling parameter the Claude 5 models reject with a 400 (removed on every model by API version 2026-10-21) — steer with effort", k)
	case anthropicForeignKeys[k]:
		return fmt.Sprintf("%s is not a Messages API field (OpenAI-compatible/Ollama dialect) — the anthropic wire would send it top-level and get a 400 on every call", k)
	case anthropicWireOwnedKeys[k]:
		return fmt.Sprintf("%s is built by the anthropic wire itself — an override would replace the request it parses", k)
	case k == anthropicOutputConfigKey:
		m, ok := v.(map[string]any)
		if !ok {
			return "output_config must be an object (it is merged into the wire's output_config)"
		}
		if _, has := m["effort"]; has {
			return "output_config.effort is not read — the effort comes from the effort key (model_map params.effort > extra_body.effort > medium)"
		}
	}
	return ""
}

// validateRoles covers role/model coverage, the embed+external hard block
// and the dream-on-local warning.
func validateRoles(b *Backend) (warnings []string, errs []FieldError) {
	core := make(map[string]bool, len(CoreRoles))
	for _, r := range CoreRoles {
		core[r] = true
	}
	hasEmbedRole := false
	for _, r := range b.Roles {
		if embedRoles[r] {
			hasEmbedRole = true
		}
		if !core[r] {
			warnings = append(warnings, fmt.Sprintf("role %q is not a core role (allowed, routed via proxy vision)", r))
			continue
		}
		// Every core role must resolve to a model (directly or via default) —
		// otherwise the first call of that role fails at runtime instead of
		// at configuration time (risk 6.7, model_map typo class).
		if _, ok := b.ModelMap[r]; !ok {
			if _, ok := b.ModelMap["default"]; !ok {
				errs = append(errs, FieldError{"model_map",
					fmt.Sprintf("role %q has no model_map entry and no default", r)})
			}
		}
	}

	// Embed roles write into the shared vector(1024) space. A foreign
	// quantization corrupts retrieval silently; repair at 1M+ blocks is a
	// full re-embed — more irreversible than any cooldown damage. Hard 422,
	// liftable only via the cosine equivalence probe (backend-test
	// probe:"embed-equivalence" → metadata.embed_equivalence_verified), and
	// only for the model its proof measured (unboundEquivalenceProof: a
	// confirm or a rollback rewrites the embed roles and keeps the proof).
	if hasEmbedRole && b.Locality == LocalityExternal {
		if verified, _ := b.Metadata["embed_equivalence_verified"].(bool); !verified {
			errs = append(errs, FieldError{"roles",
				"embed roles on an external backend require metadata.embed_equivalence_verified=true (vector-space equivalence proof)"})
		} else {
			errs = append(errs, unboundEquivalenceProof(b)...)
		}
	}

	// The classify role reads block content BEFORE the block is classified —
	// its prompt is potential credentials by definition. Unlike embed there
	// is NO metadata escape hatch: audit content never crosses the locality
	// border, full-trust ZDR included (G41; the trust gate alone would let a
	// full-trust external backend through).
	if b.HasRole(RoleClassify) && b.Locality == LocalityExternal {
		errs = append(errs, FieldError{"roles",
			"classify role is hard-local — an external backend can never audit unclassified block content"})
	}

	// Dream evaluation on a local (CPU-class) backend: the DreamTimeout code
	// default (180s, GPU-calibrated p99+margin) tears at CPU token rates →
	// cooldown churn + corrupted back-off statistics (risk 6.5). Warning, not
	// error — policy is data. A per-role dream timeout override on the row is
	// the designed CPU path (TimeoutFor beats the code default at every chain
	// call), so a configured override silences the warning. Locality=local is
	// the CPU-class heuristic; lan stays out deliberately — it carries no
	// CPU/GPU signal (herbert-chat is lan+GPU) and would false-positive on
	// every healthy dream backend.
	if b.HasRole(RoleDream) && b.Locality == LocalityLocal {
		if secs, ok := b.Timeouts[RoleDream]; !ok || secs <= 0 {
			warnings = append(warnings, "dream role on a local backend without a dream timeout override: CPU-class inference tears the DreamTimeout code default and corrupts back-off statistics")
		}
	}
	return warnings, errs
}

// validateCarriers covers the header denylist (credential carriers and the
// reserved federation prefixes), credential body keys and timeouts.
func validateCarriers(b *Backend) (errs []FieldError) {
	for name := range b.ExtraHeaders {
		if why := deniedHeader(name); why != "" {
			errs = append(errs, FieldError{"extra_headers", fmt.Sprintf("header %q %s", name, why)})
		}
	}

	if hit := findCredentialBodyKey(b.ExtraBody); hit != "" {
		errs = append(errs, FieldError{"extra_body",
			fmt.Sprintf("field %q has credential semantics — use api_key_ref (create the secret first)", hit)})
	}

	for role, secs := range b.Timeouts {
		if secs <= 0 {
			errs = append(errs, FieldError{"timeouts",
				fmt.Sprintf("timeout for role %q must be > 0 seconds", role)})
		}
	}
	return errs
}

// thinkingOverlayKeys are the body keys a thinking level may set — the keys
// that switch thinking on the wires ctx serves, and nothing else of the call:
// chat_template_kwargs (SGLang, vLLM and llama.cpp hand it to the chat
// template: Qwen's enable_thinking and reasoning_effort), reasoning_effort on
// the top level (the OpenAI API; Qwen3.8 on SGLang) and reasoning
// (OpenRouter's effort/enabled/max_tokens/exclude object). An allowlist, not
// a denylist: an engine reads many more keys that change a call past its
// thinking — SGLang's separate_reasoning (false puts the trace into the
// content), its structured-output and stop keys, output caps under other
// names, sampling — and a new one would pass a list of the known bad ones.
// A wire that switches thinking under another key needs it added here, with
// a test.
var thinkingOverlayKeys = map[string]bool{"chat_template_kwargs": true, "reasoning_effort": true, "reasoning": true}

// validateThinking checks every model_map entry's thinking object
// (thinking.go): only on an openai-wire row (the overlays are OpenAI body
// keys; the ollama and anthropic wires have their own think/effort fields),
// levels named by stage, each an object of thinkingOverlayKeys without a
// credential key, an off level next to any level that thinks (the way back:
// the web chat's rerun without thinking writes it — the reasoning-off object
// alone is ignored by SGLang), callers from ThinkingCallers with a stage the
// levels serve.
func validateThinking(b *Backend) (errs []FieldError) {
	for _, role := range slices.Sorted(maps.Keys(b.ModelMap)) {
		t := b.ModelMap[role].Thinking
		if t == nil {
			continue
		}
		bad := func(format string, args ...any) {
			errs = append(errs, FieldError{"model_map", fmt.Sprintf("role %q: thinking.", role) + fmt.Sprintf(format, args...)})
		}
		if b.Protocol != ProtocolOpenAI {
			bad("levels need an openai-wire row (protocol %q)", b.Protocol)
			continue
		}
		for _, stage := range slices.Sorted(maps.Keys(t.Levels)) {
			overlay := t.Levels[stage]
			switch {
			case !ThinkingStage(stage):
				bad("levels: %q is no stage (off, on, %s)", stage, strings.Join(ThinkingEfforts, ", "))
			case overlay == nil:
				bad("levels.%s must be an object", stage)
			default:
				for _, k := range slices.Sorted(maps.Keys(overlay)) {
					if !thinkingOverlayKeys[k] {
						bad("levels.%s.%s: a thinking level sets only chat_template_kwargs, reasoning_effort and reasoning", stage, k)
					}
				}
				if hit := findCredentialKeyDeep(overlay); hit != "" {
					bad("levels.%s: field %q has credential semantics", stage, hit)
				}
			}
		}
		if _, off := t.Levels[ThinkingOff]; !off && t.CanThink() {
			bad("levels.off is required next to a level that thinks (an empty object: the row's default does not think)")
		}
		for _, caller := range slices.Sorted(maps.Keys(t.Callers)) {
			stage := t.Callers[caller]
			switch {
			case !ThinkingCaller(caller):
				bad("callers: %q takes no stage from a row (callers: %s)", caller, strings.Join(ThinkingCallers, ", "))
			case !ThinkingStage(stage):
				bad("callers.%s: %q is no stage", caller, stage)
			default:
				if _, ok := t.Select(stage); !ok {
					bad("callers.%s: no level serves %q", caller, stage)
				}
			}
		}
	}
	return errs
}

// findCredentialKeyDeep is findCredentialBodyKey that also walks arrays: a
// thinking level is a new carrier and is checked in full; extra_body keeps
// its own walk.
func findCredentialKeyDeep(v any) string {
	switch t := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(t)) {
			if bodyCredentialKeys[strings.ToLower(k)] {
				return k
			}
			if hit := findCredentialKeyDeep(t[k]); hit != "" {
				return k + "." + hit
			}
		}
	case []any:
		for i, e := range t {
			if hit := findCredentialKeyDeep(e); hit != "" {
				return fmt.Sprintf("[%d].%s", i, hit)
			}
		}
	}
	return ""
}

// validatePrompts checks every model_map entry's prompts object
// (ModelSpec.Prompts): each key a prompt body this binary registers, each
// value one of that body's variants (prompts.RegisterVariant). The register
// is filled by the init of the packages that own the bodies; every binary
// that serves the backend API links all of them (the handler imports the
// pipelines), and one that did not would refuse a pick rather than store a
// name it cannot resolve. Any protocol: a variant is text, not a wire field.
func validatePrompts(b *Backend) (errs []FieldError) {
	for _, role := range slices.Sorted(maps.Keys(b.ModelMap)) {
		picks := b.ModelMap[role].Prompts
		for _, id := range slices.Sorted(maps.Keys(picks)) {
			variant := picks[id]
			bad := func(format string, args ...any) {
				errs = append(errs, FieldError{"model_map", fmt.Sprintf("role %q: prompts.", role) + fmt.Sprintf(format, args...)})
			}
			if _, ok := prompts.Lookup(id); !ok {
				bad("%s: no prompt body has this id", id)
				continue
			}
			if _, ok := prompts.LookupVariant(id, variant); !ok {
				names := []string{}
				for _, v := range prompts.Variants(id) {
					names = append(names, v.Variant)
				}
				if len(names) == 0 {
					bad("%s: the body has no variants", id)
					continue
				}
				bad("%s: %q is no variant of it (variants: %s)", id, variant, strings.Join(names, ", "))
			}
		}
	}
	return errs
}

// promptsShadowedByARole warns about each pick of default's prompts that a
// role the row serves with a model_map entry of its own does not carry:
// ModelFor takes that entry whole, so default's pick does not reach the role,
// and a call of that body on it is sent the body. A warning, not a 422: the
// row may mean it (another model on that role, without the variant), and the
// register does not say which role sends which body.
func promptsShadowedByARole(b *Backend) (warnings []string) {
	def := b.ModelMap["default"].Prompts
	if len(def) == 0 {
		return nil
	}
	for _, role := range slices.Sorted(maps.Keys(b.ModelMap)) {
		if role == "default" || !slices.Contains(b.Roles, role) {
			continue
		}
		own := b.ModelMap[role].Prompts
		for _, id := range slices.Sorted(maps.Keys(def)) {
			if _, ok := own[id]; ok {
				continue
			}
			warnings = append(warnings, fmt.Sprintf("model_map: role %q has an entry of its own, which replaces default whole — "+
				"default's prompts pick %s: %q does not reach it, so a call of that body on role %q is sent the body; "+
				"repeat the pick in the role's entry if it should hold there", role, id, def[id], role))
		}
	}
	return warnings
}

// positiveInteger reports whether a decoded limits value is an integer
// 1..math.MaxInt32 (JSON numbers decode as float64; int forms come from
// in-process callers) — the rule of the derivation's limitCount
// (dispatch/external.go, maxLimitCount = math.MaxInt32): a value the
// derivation refuses is a 422 here, never a stored row that silently offers
// nothing. The upper bound also excludes +Inf; NaN fails n >= 1.
func positiveInteger(v any) bool {
	switch n := v.(type) {
	case float64:
		return n >= 1 && n <= math.MaxInt32 && n == math.Trunc(n)
	case int:
		return n >= 1 && n <= math.MaxInt32
	case int64:
		return n >= 1 && n <= math.MaxInt32
	}
	return false
}
