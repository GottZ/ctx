// Package backends holds the Backend tuple type and (since F3-P1) the
// declarative backend pool: context_backends rows loaded into an immutable
// atomic snapshot, role-filtered priority chains, the trust×sensitivity
// permission matrix, the failover error catalog and per-backend health.
// Host and Protocol select the wire path together (/api/chat vs
// /v1/chat/completions) — they only ever travel as one value, never as loose
// parameters (F1 inventory §2.3). The F1 tuple fields stay untouched; F3
// extends the SAME type additively (masterplan K4 — no second type).
//
// Log hygiene is by construction: every serialization path masks APIKey.
// LogValue covers slog, String covers %v/%+v/%s, GoString covers %#v (fmt uses
// GoStringer there, NOT Stringer), and the `json:"-"` tag covers
// encoding/json (which ignores both Stringer interfaces).
package backends

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// Core roles of the routing table (design 03 §2.2). roles entries outside
// this set are allowed (proxy vision) but produce API warnings; model_map
// must cover every core role a backend carries.
const (
	RoleSynthesis  = "synthesis"
	RoleTranslate  = "translate"
	RoleEmbed      = "embed"
	RoleRerank     = "rerank"
	RoleDream      = "dream"
	RoleDigest     = "digest"
	RoleChat       = "chat"
	RoleDreamEmbed = "dream-embed" // dream embeds on its own backend, apart from query embed
	RoleClassify   = "classify"    // G41 sensitivity audit — hard-local, no external escape hatch
)

// CoreRoles lists the roles the validation treats as known. dream-embed is
// included: it carries the query-embed vs dream-embed split the env era
// expressed through a separate CTX_DREAM_EMBED_* tuple, so a pool can still
// send the two workloads to different backends.
var CoreRoles = []string{
	RoleSynthesis, RoleTranslate, RoleEmbed, RoleRerank,
	RoleDream, RoleDigest, RoleChat, RoleDreamEmbed, RoleClassify,
}

// embedRoles write into the shared vector(1024) space — external backends
// carrying them are hard-blocked without an explicit equivalence proof
// (index corruption by foreign quantization is irreversible at scale).
var embedRoles = map[string]bool{RoleEmbed: true, RoleDreamEmbed: true}

// Provider classes refine wire behavior beyond the protocol (OpenRouter:
// forced zdr/deny, usage.cost, no-providers classification; ctx: a peer ctx
// instance, whose gateway error codes Classify reads, W02-11).
//
// ProviderCtx is a writable class since F-W5 (migration 166, the named CHECK
// context_backends_provider_class_check): validateCtx demands protocol
// openai, an api_key_ref, no embed role and limits.slots with a background
// role; the hop tier stays Loop until F-W6 (HopTarget).
const (
	ProviderGeneric    = "generic"
	ProviderLlamaCpp   = "llamacpp"
	ProviderOpenRouter = "openrouter"
	ProviderCtx        = "ctx"
)

// Localities for the egress audit dimension; validated against base_url.
const (
	LocalityLocal    = "local"
	LocalityLAN      = "lan"
	LocalityExternal = "external"
)

// ModelSpec is one model_map value: which model a role resolves to on this
// backend, plus per-(backend, role) parameter overrides (top_p, top_k, min_p,
// think, …). The JSONB short form "model-id" normalizes to ModelSpec{Model:…}
// on load; the object form exists from day one so no row format migration is
// ever needed (F3 review).
type ModelSpec struct {
	Model  string         `json:"model"`
	Params map[string]any `json:"params,omitempty"`
	// Thinking is the entry's thinking stages (thinking.go): read by the
	// calls that name a caller (llm.Options.ApplyThinking) and by the /v1
	// gateway for a consumer's request (llm.BuildUpstreamBody), never merged
	// into the wire as a param. nil: none — every call keeps the row's
	// default, and a /v1 request to think finds no level.
	Thinking *ThinkingSpec `json:"thinking,omitempty"`
	// Prompts picks, per prompt body (its registry id, e.g.
	// "dream.decideEvalSystemPrompt"), a named variant of it
	// (prompts.RegisterVariant) that the calls on this row send instead of
	// the body: data, so which model gets which wording lives on the row and
	// no model name in the code (validatePrompts; resolution per attempt in
	// llm.ChatChainVia). nil, or a body it does not name: the body itself,
	// byte for byte.
	Prompts map[string]string `json:"prompts,omitempty"`
	// Gates are the dream write gates of this entry's model (gates.go): what
	// it reports as a confidence, or shows as a probability, is on its own
	// scale. Read for the answer of role dream's row that gave it
	// (dream.WriteGates.forRow); a gate the entry does not name is the
	// setting's (dream.min_confidence_*, dream.decide_min_confidence_*).
	Gates WriteGateOverrides `json:"gates,omitempty"`
}

// Protocol selects the wire dialect of a backend.
type Protocol string

// Supported wire protocols. Empty is only valid where a field documents
// inheritance (dream-embed); config validation V4 rejects everything else.
//
// ProtocolAnthropic is the native Anthropic Messages API (POST /v1/messages,
// x-api-key + anthropic-version headers). It is a chat-only wire: the
// Messages API serves no embeddings and no rerank, so validation keeps the
// embed/dream-embed/rerank roles off such a row. Unlike the openai wire it
// carries NO sampling parameters (the Claude 5 models answer 400 to
// temperature/top_p/top_k), caches the system prompt (cache_control
// ephemeral) and takes an effort level (output_config.effort) instead of a
// think toggle — see llm/anthropic.go.
const (
	ProtocolOllama    Protocol = "ollama"
	ProtocolOpenAI    Protocol = "openai"
	ProtocolAnthropic Protocol = "anthropic"
)

// AnthropicEfforts are the accepted output_config.effort values of the
// anthropic wire (claude-api reference, 2026-10). Validation rejects any
// other extra_body.effort / model_map params.effort at write time so a typo
// never reaches the provider as a 400 on every call.
var AnthropicEfforts = map[string]bool{
	"low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// AnthropicDefaultEffort is sent when neither the role's model_map params nor
// the row's extra_body name an effort. It matches the model-side default of
// Claude Opus 5.5 (medium) and is sent EXPLICITLY so the effective level is
// visible in every request body rather than implied by the model.
const AnthropicDefaultEffort = "medium"

// ThinkMode is the reasoning toggle as configured: "true" | "false" | ""
// (= omit from the request).
type ThinkMode string

// Ptr converts the mode to the wire form. The *bool is freshly allocated on
// every call so no pointer is ever shared between config generations.
func (t ThinkMode) Ptr() *bool {
	switch t {
	case "true":
		v := true
		return &v
	case "false":
		v := false
		return &v
	default:
		return nil
	}
}

// GlobalScope is the shared-backend sentinel on context_backends.scope (062
// DEFAULT): a '_global' backend is visible to every tenant. A '<tenant>' scope
// is tenant-private. Mirrors store.GlobalScope (the F2 settings/secrets identity)
// without the import — the value is a DDL constant anchored in migration 062.
const GlobalScope = "_global"

// Backend is the indivisible connection tuple of one inference role (F1
// fields) extended by the pool row dimensions (F3, additive — K4). F1
// consumers keep reading Host/Model/NumCtx/Think/Timeout from config-derived
// tuples; pool consumers (P2+) resolve per role via ModelFor/TimeoutFor.
type Backend struct {
	// Host is the connection base URL (DDL column: base_url).
	Host string
	// APIKey carries `json:"-"` because encoding/json ignores Stringer and
	// would serialize the raw key — config.Redacted is the only legitimate
	// marshal path for backend tuples. Pool rows resolve it in-memory from
	// the F2 secret named by APIKeyRef; it never exists in context_backends.
	APIKey   string `json:"-"`
	Protocol Protocol
	// Model empty on a fallback backend = inherit the primary model (today's
	// semantics). Pool consumers use ModelFor(role) instead.
	Model  string
	NumCtx int
	// Think is ignored by embed/rerank roles. Pool rows carry the toggle as
	// model_map params.think per role.
	Think ThinkMode
	// Timeout is a per-backend override; 0 = call-site default. Pool
	// consumers use TimeoutFor(role, def) instead.
	Timeout time.Duration

	// --- F3 pool row fields (zero values on F1 config-derived tuples) ---

	ID   string
	Name string
	// Scope is the tenant dimension (062, Modell C): '_global' = shared server
	// backend, '<tenant>' = tenant-private. Loaded by scanBackend; Chain()
	// filters on it via visibleTo (04-W2/T34) so a tenant-private backend is
	// never reachable from a foreign caller's chain (egress isolation, R-LEAK7).
	Scope         string
	ProviderClass string
	// APIKeyRef names the F2 secret this backend authenticates with; "" =
	// keyless. The NAME is harmless and shows up in list responses — the
	// resolved value only ever lives in APIKey (in-memory, masked).
	APIKeyRef string
	// KeyAbsent is set by the reload whose lookup of APIKeyRef answered that
	// there is no key (ErrNoKey), and not where the lookup got no answer:
	// then a later reload may bring the key without anybody writing one.
	KeyAbsent    bool `json:"-"`
	Trust        Trust
	Locality     string
	Roles        []string
	ModelMap     map[string]ModelSpec
	Timeouts     map[string]int // role → seconds; missing = code default of the role
	Priority     int
	Enabled      bool
	ExtraHeaders map[string]string
	ExtraBody    map[string]any
	Limits       map[string]any
	Metadata     map[string]any

	// EmbedProfiles is the embedding model register (context_embed_models,
	// migration 200) of the snapshot this row was loaded in: every row of
	// one Pool.Reload shares the same map, read in the same reload as
	// context_backends, so the model a role resolves to (ModelMap) and the
	// prefixes that model embeds under (EmbedProfile) come from one read.
	// nil on rows that were not loaded by a reload (config-derived tuples,
	// test rows): every model then embeds with ctx's built-in prefixes.
	// Read-only; never serialized.
	EmbedProfiles EmbedProfiles `json:"-"`

	// Route is what Pool.Chain knew about the row's health when it put the
	// row into a chain (RouteMark, balance.go); the zero value outside a
	// chain. Never serialized.
	Route RouteMark `json:"-"`
}

// EmbedProfile is one embedding model's register row as the pool loads it
// (context_embed_models.query_prefix / document_prefix, migration 200): the
// instruction prefix put in front of a search query and of a document before
// they are embedded. nil: the column is NULL — ctx's built-in prefix of that
// side (embed.Prefix.Builtin). "": no prefix, the text is embedded as it is.
// Any other value: that text, byte for byte.
type EmbedProfile struct {
	QueryPrefix    *string
	DocumentPrefix *string
	// NativeDims, StoredDims and Matryoshka are the row's dimensions: an
	// embed call of the model must answer with exactly NativeDims components,
	// a Matryoshka model too — ctx never asks for fewer and cuts the vector
	// itself. Another length is another model behind the name (embed.Embed
	// refuses it, never cuts it into the vector column).
	NativeDims int
	StoredDims int
	Matryoshka bool
}

// EmbedProfiles is the register of one pool snapshot: model_key → its row.
// A model without a register row is absent and embeds with the built-in
// prefixes. Built by Pool.Reload and never written afterwards.
type EmbedProfiles map[string]EmbedProfile

// EmbedProfile returns model's register row from the snapshot b was loaded
// in; ok is false when the model has no row there (or b was not loaded by a
// reload). The caller passes the model it resolved for the role it embeds
// under (ModelFor), so a fallback row with its own model string is looked up
// under that string, not under the chain head's.
func (b *Backend) EmbedProfile(model string) (EmbedProfile, bool) {
	p, ok := b.EmbedProfiles[model]
	return p, ok
}

// EgressGuarded reports whether this row is tenant-owned and therefore an
// SSRF-relevant egress target (GHSA 2026-10-31 §3): a tenant-admin chooses its
// base_url, so the wire clients dial it only through internal/ssrfguard, the
// validator admits only publicly routable hosts for it, and /health never
// pings it. '_global' rows are the operator's choice (LAN backends such as a
// docker Ollama are legitimate there) and stay unguarded; so do unscoped
// tuples (Scope == "": config-derived F1 tuples and test rows — the DB
// enforces scope NOT NULL DEFAULT '_global', and every write path sets it).
// The "" ∪ _global = shared rule is the one VisibleTo uses. This is the ONE
// predicate every backend egress path keys its client choice on.
func (b *Backend) EgressGuarded() bool {
	return b.Scope != "" && b.Scope != GlobalScope
}

// HasRole reports whether the backend carries the given role.
func (b *Backend) HasRole(role string) bool {
	for _, r := range b.Roles {
		if r == role {
			return true
		}
	}
	return false
}

// ModelFor resolves the model spec for a role: exact role key, then
// "default", then the F1 Model field (config-derived tuples without a map),
// then the zero spec (caller decides whether that is an error).
func (b *Backend) ModelFor(role string) ModelSpec {
	if spec, ok := b.ModelMap[role]; ok {
		return spec
	}
	if spec, ok := b.ModelMap["default"]; ok {
		return spec
	}
	return ModelSpec{Model: b.Model}
}

// Rerank score domains. The wire container name and the score domain are
// coupled backend properties (cohere/llama.cpp: "results" + raw logits;
// Voyage: "data" + calibrated [0,1] probability). ScoreDomainAuto keeps
// exactly that coupling — the behaviour every existing configuration has
// today; the explicit values override it for dialect-mixing backends
// (a gateway speaking "results" but scoring in probabilities, or vice
// versa). Changing the domain on a rerank-capable backend is guarded by
// the handler's confirm flow: it changes how every future query ranking
// interprets this backend's scores.
const (
	ScoreDomainAuto        = "auto"
	ScoreDomainLogit       = "logit"
	ScoreDomainProbability = "probability"
)

// scoreDomainKey is the metadata slot carrying the override. Metadata
// (JSONB) is the deliberate home: the slot is a rerank-role dialect
// property, not a wire-merge field (extra_body) — and it needs no schema
// migration.
const scoreDomainKey = "score_domain"

// ScoreDomain resolves the backend's rerank score domain: the
// metadata.score_domain override when set, ScoreDomainAuto otherwise.
// An invalid stored value also resolves to auto — ValidateBackend rejects
// it at write time, so this is belt-and-suspenders for hand-edited rows.
func (b *Backend) ScoreDomain() string {
	if v, ok := b.Metadata[scoreDomainKey].(string); ok {
		switch v {
		case ScoreDomainLogit, ScoreDomainProbability:
			return v
		}
	}
	return ScoreDomainAuto
}

// foreignLoadProbeKey is the metadata slot that turns the status collector's
// foreign-load detector on for the row's origin (W06-8, design/06 §4.9): the
// value names the engine whose GET /metrics vocabulary the detector reads.
// Metadata again, for the score_domain reason: an observation flag of the
// server operator, not a wire-merge field, and no migration.
const foreignLoadProbeKey = "foreign_load_probe"

// The probe kinds, each named after the /metrics vocabulary the detector reads
// (the families themselves live in the status collector's profile table):
//
//   - ForeignLoadProbeSGLang: an SGLang engine (sglang:num_running_reqs,
//     sglang:http_requests_active, sglang:http_responses_total, by endpoint).
//   - ForeignLoadProbeQ4Batch: an engine that exposes the q4_batch family
//     (q4_batch:active_requests, q4_batch:waiting_requests,
//     q4_batch:completed_requests_total, without an endpoint label) next to
//     vLLM-style token counters that carry no request gauge.
const (
	ForeignLoadProbeSGLang  = "sglang"
	ForeignLoadProbeQ4Batch = "q4_batch"
)

// foreignLoadProbeKinds is every known kind, sorted: the one list the
// resolution and the write-time validation (and its message) read.
var foreignLoadProbeKinds = []string{ForeignLoadProbeQ4Batch, ForeignLoadProbeSGLang}

// ForeignLoadProbe resolves the probe kind of the row: the metadata value when
// it is a known kind AND the row is server-shared ('_global', or an unscoped
// tuple — the EgressGuarded complement), "" otherwise. The scope half repeats
// the write-time rule (ValidateBackend) on purpose: a tenant row that carries
// the marker anyway — written past the API, by hand — must still never make
// the collector dial its tenant-chosen host, and an invalid stored value
// resolves to "not probed" rather than to a guess.
func (b *Backend) ForeignLoadProbe() string {
	if b.EgressGuarded() {
		return ""
	}
	if v, ok := b.Metadata[foreignLoadProbeKey].(string); ok && slices.Contains(foreignLoadProbeKinds, v) {
		return v
	}
	return ""
}

// promptFloorKey is the metadata slot that lets the /v1 gateway refuse a
// prompt that cannot fit the row's window (num_ctx) before it calls the row:
// the value names a counter whose count of the prompt's text is a proven
// lower bound of the row's own token count. Metadata, for the score_domain
// reason: a property of the engine behind the row, not a wire-merge field,
// and no migration.
const promptFloorKey = "prompt_floor"

// PromptFloorWordDigitSplit declares an engine whose tokenizer is a
// byte-level BPE that never puts two ASCII letters with an ASCII non-letter
// between them into one token, gives every ASCII digit a token of its own and
// writes its special tokens as <…> (no whitespace inside), and whose chat
// template renders the text of system, developer, user and tool messages into
// the prompt as it was sent. The Qwen 2 to 4 tokenizers are of this kind (a
// pre-tokenizer that splits letters, single digits and punctuation apart);
// tokenizers that keep up to three digits in one token (cl100k, o200k,
// Llama 3) or that have no such pre-tokenizer (SentencePiece) are not. The
// counter lives in the gateway (oai.promptFloor).
const PromptFloorWordDigitSplit = "word_digit_split"

// promptFloorKinds is every known counter, sorted.
var promptFloorKinds = []string{PromptFloorWordDigitSplit}

// PromptFloor resolves the row's prompt counter: the metadata value when it
// is a known kind, "" otherwise (no check before the call). An unknown stored
// value resolves to "" rather than to a guess; ValidateBackend refuses it at
// write time.
func (b *Backend) PromptFloor() string {
	if v, ok := b.Metadata[promptFloorKey].(string); ok && slices.Contains(promptFloorKinds, v) {
		return v
	}
	return ""
}

// modelListKey is the metadata slot that tells the readers of a server's
// model list how the row's model is found in it (#732 point 7). Without it
// a list with exactly one entry stands for the row's model whatever the
// entry's id (the vision probe's model-list source, window discovery): a
// server that lists one model runs that one, and if it checked the name it
// would refuse every request of the row. Metadata, for the score_domain
// reason: a property of the server behind the row, and no migration.
const modelListKey = "model_list"

// ModelListExact declares a server that lists only the model it has loaded
// and swaps models by the request's name: its one entry says nothing about
// the row's model, which is found by its id only.
const ModelListExact = "exact"

// modelListKinds is every known rule, sorted.
var modelListKinds = []string{ModelListExact}

// ExactModelList reports whether the row's model is found in its server's
// model list by its id only (metadata.model_list = "exact"). An unknown
// stored value resolves to false, the default rule; ValidateBackend refuses
// it at write time.
func (b *Backend) ExactModelList() bool {
	v, ok := b.Metadata[modelListKey].(string)
	return ok && v == ModelListExact
}

// ModelListMetadata is the model_list entry of a metadata object alone (nil
// without one): what the probe of an unsaved row takes from the row it will
// write, and nothing else of its metadata (#732).
func ModelListMetadata(md map[string]any) map[string]any {
	if v, ok := md[modelListKey]; ok {
		return map[string]any{modelListKey: v}
	}
	return nil
}

// TimeoutFor resolves the per-role timeout override, falling back to def.
func (b *Backend) TimeoutFor(role string, def time.Duration) time.Duration {
	if secs, ok := b.Timeouts[role]; ok && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return def
}

// maskedAPIKey is presence-only: backends never expose key material or
// fingerprints — fingerprinting is the boot-dump's privilege (config.Redacted).
func (b Backend) maskedAPIKey() string {
	if b.APIKey == "" {
		return ""
	}
	return "set"
}

// LogValue implements slog.LogValuer: structured logging of a Backend can
// never leak the APIKey, regardless of call-site discipline. Pool fields log
// identity + policy, never ExtraHeaders values (denylist-validated, but the
// log path stays leak-free even against a missed pattern).
func (b Backend) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("name", b.Name),
		slog.String("host", b.Host),
		slog.String("api_key", b.maskedAPIKey()),
		slog.String("protocol", string(b.Protocol)),
		slog.String("model", b.Model),
		slog.Int("num_ctx", b.NumCtx),
		slog.String("think", string(b.Think)),
		slog.Duration("timeout", b.Timeout),
		slog.String("trust", string(b.Trust)),
		slog.String("locality", b.Locality),
		slog.String("roles", strings.Join(b.Roles, ",")),
		slog.Int("priority", b.Priority),
		slog.Bool("enabled", b.Enabled),
	)
}

// String implements fmt.Stringer (covers %v, %+v, %s) with the same masking.
func (b Backend) String() string {
	return fmt.Sprintf(
		"Backend{Name:%q, Host:%q, APIKey:%q, Protocol:%q, Model:%q, NumCtx:%d, Think:%q, Timeout:%s, Trust:%q, Locality:%q, Roles:%q, Priority:%d, Enabled:%t}",
		b.Name, b.Host, b.maskedAPIKey(), string(b.Protocol), b.Model, b.NumCtx, string(b.Think), b.Timeout,
		string(b.Trust), b.Locality, strings.Join(b.Roles, ","), b.Priority, b.Enabled,
	)
}

// GoString implements fmt.GoStringer: %#v bypasses Stringer and would print
// every field raw without this.
func (b Backend) GoString() string {
	return b.String()
}
