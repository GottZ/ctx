// Package config is the central runtime configuration: typed parsing from a
// keyed source (env in F1, context_settings on top in F2), an invariant layer
// (Validate), an atomic snapshot store, and a redacted boot dump.
//
// Layering rule (machine-enforced via depguard): only cmd/**,
// internal/handler, internal/events and internal/settings (the F2 reload
// owner) may import this package. Domain packages (llm, embed, dream, rrf,
// rerank, …) stay parameter-pure — they receive backends.Backend tuples and
// plain values as arguments.
//
// Immutability convention: a *Config published through Store.Replace or
// NewStore is never mutated afterwards. Updates are copy-on-write:
//
//	c := *store.Snapshot()
//	c.Rerank.BlendWeight = 0.5
//	store.Replace(&c)
//
// A shallow copy suffices as long as reference fields are replaced, not
// mutated: Scheduler.ReadScopes (fresh slice per load; read-only for
// consumers), Query.Timezone (*time.Location is immutable by contract), and
// the unexported sources map (written once by the loader). ThinkMode is a
// string, and ThinkMode.Ptr allocates fresh — no *bool is shared between
// generations.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/oai"
	"github.com/GottZ/ctx/internal/rrf"
)

// Hours is a duration in hours parsed from the domain suffix form h|d|w|m|y
// (m = month = 30d — deliberately NOT time.ParseDuration, where m means
// minutes) or a bare number meaning hours.
type Hours float64

// Field tags (the registry contract):
//
//	key      canonical settings key — the F2 context_settings namespace
//	env      env var name, or "-" for fields without an env source
//	default  raw default value, parsed by the same typed parser as env input
//	mut      hot | restart | coupled | coupled:embed-cache — F2 rejects
//	         settings-writes on restart-only keys instead of silently
//	         accepting them. Both coupled classes are UNOCCUPIED since β7:
//	         their last carriers were the embed tuple, and the embed-cache
//	         flush obligation moved to the pool write path (α5,
//	         events/listener.go). A new key taking either tag inherits the
//	         admission behaviour, not a settings-side flush.
//	parse    strict (malformed value = boot abort, today's getEnvInt fatal
//	         paths) | safe/default (malformed value = WARN + default, today's
//	         getEnv*Safe paths). F2 may flip safe fields to strict via this
//	         flag once the UI validates input (decision §7.3: F1 no, F2 yes).
//	secret   fp (machine-generated keys: presence + sha256 fingerprint ≥
//	         fpMinLen, boot dump only) | presence (human-chosen values: never
//	         fingerprinted — an unsalted hash prefix would be an offline
//	         dictionary oracle)
//	         (Historie: a `superseded` tag once marked the keys the
//	         context_backends rows had replaced. Its last carrier, the chat
//	         tuple, left the registry in β8; the tag, its API field, the PUT
//	         409, the CLI hint and the FE legacy card were removed in β9 — E11,
//	         complete teardown. That a retired NAME may never return to the
//	         registry is now stated solely by the collision pin in
//	         config/retired.go, which does not need a marker to say it.)
//	tenancy  tenant-overridable | global-only (MANDATORY — MT3-W2): may a
//	         tenant override this key on top of _global, or does it live in
//	         _global only? A missing/unknown value is a boot panic, so no key
//	         escapes the classification. Classification rule: a key is
//	         tenant-overridable only when overriding it per-tenant touches
//	         NOTHING process-shared — it affects solely that tenant's own
//	         query/dream/policy resolution (retrieval tuning, rate limits,
//	         scope/sensitivity policy, per-tenant budgets). Everything that
//	         touches a host/physical or process-wide resource is global-only:
//	         the DSN/listener (restart), gaming.active (GPU is one host), the
//	         scheduler cadences and offline jobs, and the server egress-audit
//	         retention. Fail-closed default for any NEW key: global-only.
//	         History: the class was written around the six backend tuples —
//	         their HOST/MODEL/PROTOCOL keys were the archetypal global-only
//	         topology, their api_key secret_refs the archetypal tenant-
//	         overridable per-tenant credential, and the embed-cache-coupled
//	         keys the reason a tenant may not reach a process-wide cache
//	         (R-SCALE6). All of them left the registry in β3–β8; per-tenant
//	         backends and per-tenant credentials come from the F3 pool's own
//	         scope dimension now. The rule is unchanged, only its examples.
//	merge    "" | max (MergeMax, issue #750): on a tenant-overridable scope
//	         floor or sensitivity, a tenant row raises the _global value
//	         (per entry for a floor) instead of replacing it — the
//	         operator's value, its row or else the env/default value, is a
//	         lower bound no tenant row goes below. Without it a tenant row
//	         replaces the _global value of the key (precedence tenant >
//	         _global).

// Config is the complete runtime configuration. One immutable value per
// generation; consumers take one snapshot per operation and pass values down
// as parameters.
type Config struct {
	Server         ServerConfig
	Dream          DreamConfig
	Rerank         RerankConfig
	Graph          GraphConfig
	GraphOverview  GraphOverviewConfig
	RootMap        RootMapConfig
	Digest         DigestConfig
	GraphCache     GraphCacheConfig
	Cluster        ClusterConfig
	ClusterOps     ClusterOpsConfig
	Query          QueryConfig
	Scheduler      SchedulerConfig
	Pool           PoolConfig
	Events         EventsConfig
	Project        ProjectConfig
	LLMLog         LLMLogConfig
	Audit          AuditConfig
	WebChat        WebChatConfig
	Writes         WritesConfig
	Tenant         TenantConfig
	Dispatch       DispatchConfig
	Contract       ContractConfig
	Status         StatusConfig
	EmbedBackfill  EmbedBackfillConfig
	EmbedMigration EmbedMigrationConfig
	RecallCheck    RecallCheckConfig
	Selector       SelectorConfig
	Distill        DistillConfig
	Gateway        GatewayConfig
	Federation     FederationConfig
	MCP            MCPServerConfig
	Search         SearchConfig
	Pack           PackConfig
	Guard          GuardConfig
	Archive        ArchiveConfig

	// sources records the origin per registry key ("env" | "default"; F2 adds
	// "settings"). Written once by the loader, read-only afterwards.
	sources map[string]string

	// refused records the keys on which a settings row this generation was
	// built from did not take effect (RowRefused). Written once by Build, nil
	// when every row did; read-only afterwards.
	refused refusals

	// globalSens is the value at _global of each merge:"max" sensitivity key
	// that this generation holds a tenant row on, or a refused one
	// (GlobalSensitivity). Written once by Build, nil without either;
	// read-only afterwards.
	globalSens map[string]backends.Sensitivity
}

// ServerConfig is the restart-only process surface: DB connection + listener.
//
// ListenAddr defaults to loopback: a bare ctxd on a host must not listen on
// every interface (#49 Punkt 4). Inside a container 127.0.0.1 is out of reach
// of any published port, so go/Dockerfile and docker-compose.yml set :8080 —
// the three are pinned together in listen_addr_test.go.
type ServerConfig struct {
	DB         string `key:"server.db" env:"CONTEXT_DB" default:"context_store" mut:"restart" tenancy:"global-only"`
	DBUser     string `key:"server.db_user" env:"CONTEXT_DB_USER" default:"context_user" mut:"restart" tenancy:"global-only"`
	DBPass     string `key:"server.db_password" env:"CONTEXT_DB_PASSWORD" default:"" mut:"restart" secret:"presence" tenancy:"global-only"`
	DBHost     string `key:"server.db_host" env:"CONTEXT_DB_HOST" default:"localhost" mut:"restart" tenancy:"global-only"`
	DBPort     int    `key:"server.db_port" env:"CONTEXT_DB_PORT" default:"5432" mut:"restart" parse:"strict" tenancy:"global-only"`
	DBSSL      string `key:"server.db_sslmode" env:"CONTEXT_DB_SSLMODE" default:"disable" mut:"restart" tenancy:"global-only"`
	ListenAddr string `key:"server.listen_addr" env:"LISTEN_ADDR" default:"127.0.0.1:8080" mut:"restart" tenancy:"global-only"`
	// InstanceKind is what this process claims to BE: "live" (default) or
	// "measure-copy" — a corpus restored from backups/*.dump for the shadow
	// measurement programme (design/05 §5 B4b, M-W2). The armsweep driver reads
	// it off the measured instance and refuses to dump shadow types against an
	// instance that does not carry "measure-copy"; the dump stamp records it, so
	// a later compare can refuse a mixed pair.
	//
	// Restart-only and global-only ON PURPOSE, and both halves are load-bearing:
	// the identity of a corpus is a property of the process that serves it, and
	// a hot or tenant-overridable key would let a settings write turn the live
	// instance into a "measure copy" for the duration of one dump. The value is
	// NOT validated against the two names: an unknown value fails the driver
	// gate like every other non-"measure-copy" value, which is the fail-closed
	// direction, and a boot that refuses to start over a typo in a provenance
	// label would trade a refused measurement for a refused service.
	InstanceKind string `key:"server.instance_kind" env:"CTX_INSTANCE_KIND" default:"live" mut:"restart" tenancy:"global-only"`
}

// ChatConfig died with the primary chat/synthesis tuple in β8 — the LAST of the
// six backend tuples to leave the registry, and with it the whole class. Three
// contracts ended here, none of them silently:
//
//   - chat.api_key was the last carrier of secret:"fp". The class stays valid
//     registry vocabulary and is now unoccupied; server.db_password (presence,
//     env-only, mut:"restart") is the only sensitive key left, and it is never
//     admitted as a settings row — so no registry key can reach the settings-
//     side secret_ref resolver any more. The resolver itself is live and pinned
//     on an injected synthetic registry (config/synthreg_test.go).
//     Its TENANT-DECISION(provider-api-key) is settled by removal: a tenant
//     brings its own provider credential through the pool row's api_key_ref,
//     resolved at the tenant's own scope, never through a config key.
//   - chat.host was the last carrier of the .host namespace. redactHostURL
//     (dump.go) keeps guarding the convention for every FUTURE .host key; today
//     it has none.
//   - chat.protocol and chat.host were the last inputs of V4 and V7, so
//     validateBackendTuples and validateHostURL are gone with them (validate.go
//     carries the history). The userinfo rejection V7 stood for lives on the
//     pool write path since α3 (backends/validate.go validateIdentity).
//
// Which backend serves a synthesis call is a pool question: the query path
// resolves the role-synthesis chain out of context_backends and reads host,
// credential, protocol, model, context window and think mode off the serving
// row (backends.Backend, llm.ChatChainVia).

// EmbedConfig died with the query-path embed tuple in β7. Its five keys were
// the last carriers of two mutability classes: mut:"coupled" (embed.model, the
// vector space) and mut:"coupled:embed-cache" (embed.host/protocol, the two
// values that change the vector space under an unchanged model name). Both
// classes stay valid registry vocabulary (validMut, registry.go) and are now
// unoccupied; the cache obligation they carried lives entirely on the pool
// side since α5 (events/listener.go coupledSet + the Migration-132
// fingerprint), which is where an embed-role backend is actually chosen.

// DreamConfig is the dream pipeline: the master switch, the scheduler cadence,
// the report language and the back-off policy. Both backend tuples it once
// carried have left — the embedding tuple in β5, its own chat tuple in β6.
// Which backend serves a dream job is a pool question (context_backends, roles
// dream and dream-embed, resolved in dream/router.go), and with the tuples went
// the field-by-field inheritance from chat/embed as well as the two checks that
// guarded it (V1 dual-runner num_ctx, V12 credential boundary).
type DreamConfig struct {
	Enabled bool `key:"dream.enabled" env:"CTX_DREAM_ENABLED" default:"false" mut:"restart" tenancy:"global-only"`

	// idle_wait (scheduler cadence) and parallelism (process-wide worker count,
	// restart) are background-pipeline infrastructure — global-only.
	IdleWait    time.Duration `key:"dream.idle_wait" env:"CTX_DREAM_IDLE_WAIT" default:"20" mut:"hot" tenancy:"global-only"`
	Parallelism int           `key:"dream.parallelism" env:"CTX_DREAM_PARALLELISM" default:"1" mut:"restart" tenancy:"global-only"`
	// Language selects the daily-synthesis report language. EMPTY (the
	// default) = legacy behavior: German report, title "Tagesbericht <date>",
	// tag "tagesbericht" — byte-identical for existing deployments, whose
	// report series is keyed by that very title ((category, title, scope) is
	// the upsert identity). Set it explicitly to localize; a primary subtag
	// of "de" ("de", "de-DE", …) stays on the legacy German surface, every
	// other tag switches title/tag/system-prompt to English + the named
	// language. V14 validates the shape (see validateDream).
	Language string `key:"dream.language" env:"CTX_DREAM_LANGUAGE" default:"" mut:"hot" tenancy:"global-only"`
	// JSONMode is the WIRE policy of the four dream stages that PARSE their
	// answer — link evaluation, keyword extraction, the recurrence confirm and
	// the temporal Phase-2 review.
	//
	// "strict" (the default) is today's behavior byte for byte: the request
	// carries the dialect's JSON-mode marker (OpenAI
	// response_format:{"type":"json_object"}, Ollama top-level
	// "format":"json"). "off" sends plain chat; the JSON contract stays in the
	// prompt and the package's local parsers become the ONLY validator, which
	// is what they already are on every answer that arrives well-formed. The
	// empty string reads as strict (legacy sentinel, same doctrine as
	// dream.language "" and the timeout keys' 0); anything else is fatal at
	// boot / 422s the settings write (V20) — a typo must not silently mean
	// strict, because the failure it hides is a slow backend, not a wrong one.
	//
	// Why it exists: on a grammar-enforcing runtime the constraint costs
	// roughly half the decode throughput (and disables speculative decoding on
	// some), and the dream pipeline is the throughput floor of the corpus. The
	// key is hot, so an operator can A/B it on a live install without a
	// restart, and global-only, because the wire policy belongs to whoever
	// operates the backend, not to a tenant.
	//
	// The daily-synthesis stage is NOT covered and never sends the marker: its
	// answer is prose stored verbatim, so JSON mode there is corruption, not
	// validation (dream/synthesize_report.go).
	JSONMode string `key:"dream.json_mode" env:"CTX_DREAM_JSON_MODE" default:"strict" mut:"hot" tenancy:"global-only"`
	// DecideMode switches the two dream CLASSIFIERS — link evaluation and the
	// recurrence confirm — from JSON-generating prompts to prefill-only
	// decisions read off the first token's top-logprobs (llm.DecideChoice;
	// dream/decide_eval.go). "off" (the default) is today's behavior byte for
	// byte. "eval" decides link evaluation only, "all" both classifiers.
	//
	// Why: on the serving hardware one output token costs ~100× an input
	// token, and a classification needs none; the JSON parse layer and its
	// truncation/drift failures disappear with it. Measured 2026-09-20 on the
	// goldbench gold sets: link_score 0.605 vs 0.599, recurrence accuracy
	// 0.885 = 0.885, at zero output tokens and 2.1× the throughput
	// (.project/bench-jev-2026-09-20/REPORT.md).
	//
	// Requires a backend that reports logprobs on the OpenAI wire (SGLang,
	// vLLM, llama.cpp server, most OpenRouter routes); a chain landing on a
	// backend without them (Ollama) falls back to the generating prompt per
	// block, so the key is safe to flip on a mixed pool. Hot, so it can be
	// A/B'd live; global-only, because the wire shape belongs to the operator
	// of the backend. Unknown spellings are fatal at boot / 422 on the
	// settings write (V21), same doctrine as dream.json_mode.
	DecideMode string `key:"dream.decide_mode" env:"CTX_DREAM_DECIDE_MODE" default:"off" mut:"hot" tenancy:"global-only"`
	// DecideTieOdds is the near-tie distance of decide-mode link writing, as
	// an odds ratio: of the gated links of one block, the most confident one
	// (the anchor) is written, and every other one whose odds lie within this
	// factor of the anchor's — beyond it a candidate is not a tie, whatever
	// its absolute probability (dream.applyTieDistance). The default is the
	// golden ratio φ: calibration 2026-10-03 (.project/bench-calib-2026-10-03)
	// put the read probability at 33–41 % hits in 0.70–0.90, so a threshold
	// cannot separate, but the per-block ranking can (gold link = top-1 in
	// 50/54); φ took gold precision 0.61 → 0.73 at recall 0.87 → 0.85 and the
	// live replay from 4.5 to 1.7 links per evaluation, heavy-tailed rather
	// than pinned at the cap. A relative distance, not a cardinality, so the
	// hard cap stays the resource bound only. 0 disables the rule; 1 writes the
	// anchor and exact ties; values between 0 and 1 have no reading (V22).
	// Only read in decide mode — the generating path is untouched.
	DecideTieOdds float64 `key:"dream.decide_tie_odds" env:"CTX_DREAM_DECIDE_TIE_ODDS" default:"1.618034" mut:"hot" tenancy:"global-only"`
	// LinkFloorConfidence is the raw confidence assigned to relationship
	// links the LLM names WITHOUT a strength signal (string-map drift form,
	// absent confidence fields — PR #12). The default 0.9 keeps such links
	// above the RRF graph-expansion retrieval gate (graph.min_confidence,
	// default 0.75), so a type-only answer still yields retrieval-live
	// edges. Set 0.7 for the conservative PR-#12 semantics — links persist
	// and show in the ego graph but stay out of RRF expansion until a later
	// dream cycle re-classifies them — or any other [0,1] float. The link
	// meets the write gate of its type (dream.min_confidence_<type>,
	// WriteGates below, or the row's own) with this value: a gate above the
	// floor drops type-only answers of that type (issue #625). Out-of-range
	// values are fatal at boot (V15), as is a value that is no number.
	LinkFloorConfidence float64 `key:"dream.link_floor_confidence" env:"CTX_DREAM_LINK_FLOOR_CONFIDENCE" default:"0.9" parse:"strict" mut:"hot" tenancy:"global-only"`
	// WriteGates are the strength gates below which the dream does not write
	// a link or a recurrence verdict (dream.WriteGates, handed to the router
	// per cycle — so the keys are hot).
	WriteGates DreamWriteGatesConfig
	// TemporalTimeout bounds the dream-temporal Phase-2 LLM review (seconds).
	// Default 90 matches the legacy ValidateTimeout constant; raise for slow
	// reasoning models (nemotron-super-trt needs >90s on full prompts).
	// DEFAULT ONLY: the Phase-2 call runs under role dream, so a timeouts.dream
	// entry on the serving context_backends row takes precedence (Backend.
	// TimeoutFor, walked in llm.ChatChainVia). On such a row raise the row
	// value instead — it bounds dream eval/keywords/recurrence too, while this
	// key is temporal-only.
	TemporalTimeout time.Duration `key:"dream.temporal_timeout" env:"CTX_DREAM_TEMPORAL_TIMEOUT" default:"90" mut:"hot" tenancy:"global-only"`
	// CycleTimeout bounds the WHOLE dream cycle (seconds) — the single
	// context.WithTimeout in RunDreamCycle that wraps pick → temporal →
	// keywords → RRF → eval → recurrence. Default 700 matches the legacy
	// package CycleTimeout constant; raise for slow reasoning models
	// (Qwen3.8-27B-NVFP4 needs >700s on full 16-20-candidate prompts).
	// OUTER CEILING, not a default: a timeouts.dream entry on the serving
	// context_backends row (Backend.TimeoutFor, walked in llm.ChatChainVia)
	// still bounds each single call — but that call runs on a CHILD of the
	// cycle context (dispatch.Acquire derives runCtx from it, llm.ChatJSON
	// puts the per-call WithTimeout under that), and a child can never
	// outlive its parent's deadline. So a row value above the remaining
	// cycle budget has no effect at all: the row value can only SHORTEN a
	// call, never lengthen one. Raise THIS key first, and use the row value
	// only to cap individual calls below it.
	// Necessary but not sufficient: without such a row the per-call
	// ceilings are the code defaults — eval dream.DreamTimeout 180s,
	// keywords dream.KeywordsTimeout 120s — so on a stock row an eval that
	// needs 600-690s is cut at 180s no matter how high this key is. The
	// recipe is two steps, row first: (1) timeouts.dream >= the expected
	// eval duration, (2) this key >= temporal + keywords + eval +
	// recurrence.
	// SHUTDOWN: the cycle context is rooted at context.Background() so that
	// SetDreamMode(Off) owns its cancellation; SIGTERM therefore does NOT
	// cut an in-flight cycle — Scheduler.Wait() drains it, unbounded by the
	// 15s HTTP shutdown budget. Raising this key raises the worst-case
	// shutdown wait by the same amount.
	// Validated by V16c (validateDream): a negative value is an ERROR — 0 is
	// the "package default" sentinel and a negative one would render as a
	// configured deadline while CycleTimeoutFor served the constant — and a
	// positive value below dream.KeywordsTimeout + dream.DreamTimeout is a
	// WARN on this key, because such a cycle is cut before the link-writing
	// stages run.
	CycleTimeout time.Duration `key:"dream.cycle_timeout" env:"CTX_DREAM_CYCLE_TIMEOUT" default:"700" mut:"hot" tenancy:"global-only"`
	// NumPredict caps the OUTPUT tokens of the dream chat calls that share
	// DreamOptions: link evaluation and the recurrence confirm (the
	// scheduler builds one options value for the cycle and both consume it).
	// Not every dream call — temporal keeps its own 1000 and copies only
	// NumCtx from these options, keywords has its own 200.
	// Default 600 = the measured worst case of the object-map drift form
	// (five links, pretty-printed, ~500 tokens on the Qwen3 tokenizer) plus
	// margin; raise it when a backend's drift form is wordier still, which
	// today needs a rebuild or a per-row param edit. 0 = the package default
	// (dream.DefaultNumPredict), which the registry default is pinned to.
	// DEFAULT ONLY: a num_predict / max_tokens param in the serving
	// context_backends row's model_map takes precedence at dispatch
	// (applyModelParams, walked in llm.ChatChainVia) — the same precedence
	// story as dream.temporal_timeout against a timeouts.dream row entry.
	// On such a row tune the row value instead.
	// Validated by V18 (validateDream): a negative value is an ERROR — 0 is
	// the sentinel and a negative one would render as a configured cap while
	// DreamOptionsFor served the constant — and a positive value BELOW the
	// package default is a WARN, because it reopens the truncation the
	// default was measured against. WARN, not a clamp: a shorter cap is a
	// legitimate setting for an install whose backend answers compactly.
	NumPredict int `key:"dream.num_predict" env:"CTX_DREAM_NUM_PREDICT" default:"600" mut:"hot" tenancy:"global-only"`
	// EvalCapRetryFactor scales the output cap of ONE bounded retry after the
	// link evaluation hit that cap. A cap hit is now detectable rather than
	// inferable (the provider's finish_reason since issue #26, the
	// completion-tokens heuristic where the provider reports none), so the
	// cycle no longer has to book a truncated answer as ordinary malformed
	// output: it re-asks once at factor x the RESOLVED cap — resolved meaning
	// after a model_map num_predict/max_tokens override, since the scaling
	// happens where that override is applied (llm.applyModelParams).
	// <= 1 DISABLES the retry and restores today's behaviour exactly: one
	// call, the plain parse error, the 5-minute transient cooldown, a re-pick.
	// The key is a true kill switch — nothing else changes with it off.
	// A SECOND cap hit is booked as a completed-but-inert eval
	// (dream_eval_count + 1, dream_last_inert, the inert back-off offset)
	// instead of the 5-minute transient: an answer that overruns twice the
	// cap is far more plausibly prompt-specific (the eval prompt scales with
	// the candidate count) than a permanent backend defect, and the transient
	// path has no attempt counter — without the escalation such a block
	// re-burns one eval call every five minutes forever.
	// LIMIT: a serving context_backends row whose extra_body carries a
	// numeric max_tokens outbids Options.NumPredict on the wire
	// (applyOpenAIBodyExtras merges last-write-wins; the ollama wire sends no
	// extra_body), and so does a max_completion_tokens in its extra_body or
	// params, so the retry could not take effect there. The pipeline detects
	// that row (llm.OutputCapFor) and SKIPS the retry, returning the plain
	// parse error — the "no behaviour change when the retry cannot take
	// effect" side, not a silent inert booking. Tune the pinned value on such
	// rows instead.
	// Validated by V19 (validateDream): a negative value is an ERROR — the
	// off-semantics are <= 1, and a negative factor would render as a
	// configured multiplier while shrinking the cap if it ever applied.
	EvalCapRetryFactor float64 `key:"dream.eval_cap_retry_factor" env:"CTX_DREAM_EVAL_CAP_RETRY_FACTOR" default:"2" mut:"hot" tenancy:"global-only"`

	Backoff BackoffConfig
}

// DreamWriteGatesConfig is the write side of the dream's strength gates: a
// link or recurrence verdict below the gate of its type and path is not
// written (dream.WriteGates). The defaults are the numbers the pipeline used
// before they were settings (pinned equal to dream.DefaultWriteGates by a
// config test), measured on qwen3.6; they are a property of the model that
// serves role dream, not of the code — a model that reports its confidence
// lower (or reads its logprobs differently) needs other values, measured
// against the goldbench gold sets of the axes links and recurrence at chosen
// gates (ctx-goldbench -write-gates): on the generating path by the …_gated
// values of those two axes, on the decide path by links-decide and
// recurrence-decide.
//
// Two paths, two sets of keys, because they gate different numbers: the
// generating prompts' SELF-REPORTED confidence (dream.min_confidence_<type>,
// one key per relationship type — the types are reported on different
// scales, recurrent was set a quantisation step higher), and the decide
// mode's READ probability off the first token's top-logprobs
// (dream.decide_min_confidence_*): 1 − P(none) of a topical/factual/causal
// decision (one key — the number is the same whatever the argmax type),
// P(supersedes) of a supersedes decision on either classifier, 1 − P(none)
// of a recurrent verdict. Retuning one path for a model must not move the
// other.
//
// Not here, and not a setting: the gate that RETIRES a superseded block.
// WriteLinks writes a supersedes link at the write gate, but the target
// becomes a snapshot only at a weighted confidence ≥ 0.7
// (store.SupersedesSnapshotConfidence) and a query hides it only at
// raw_confidence ≥ 0.7 (dream.SupersedesMap), whatever these keys say.
//
// The retrieval gates are separate keys too (graph.min_confidence,
// graph.min_confidence_recurrent): a link written below them is stored and
// shown in the ego graph but not traversed — at the defaults that is already
// the case for generated links in [0.7, 0.75) and decided recurrent verdicts
// in [0.5, 0.8).
//
// Global-only like their neighbours (dream.link_floor_confidence,
// dream.decide_tie_odds): they belong to whoever operates the serving model.
// Each must lie in [0,1]; anything else, NaN included, is fatal at boot /
// 422 on the settings write (V74). A value that is no number stops the boot
// too (parse strict): it ran at the default before, with a log line.
//
// They are the installation's: a row of role dream that serves another model
// sets its own for it (backends.WriteGateOverrides in its model_map entry).
type DreamWriteGatesConfig struct {
	// Generating path: the model's self-reported confidence of a link from
	// the link evaluation, or of a verdict from the recurrence confirm
	// (recurrent, supersedes).
	Topical    float64 `key:"dream.min_confidence_topical" env:"CTX_DREAM_MIN_CONFIDENCE_TOPICAL" default:"0.7" parse:"strict" mut:"hot" tenancy:"global-only"`
	Factual    float64 `key:"dream.min_confidence_factual" env:"CTX_DREAM_MIN_CONFIDENCE_FACTUAL" default:"0.7" parse:"strict" mut:"hot" tenancy:"global-only"`
	Causal     float64 `key:"dream.min_confidence_causal" env:"CTX_DREAM_MIN_CONFIDENCE_CAUSAL" default:"0.7" parse:"strict" mut:"hot" tenancy:"global-only"`
	Supersedes float64 `key:"dream.min_confidence_supersedes" env:"CTX_DREAM_MIN_CONFIDENCE_SUPERSEDES" default:"0.7" parse:"strict" mut:"hot" tenancy:"global-only"`
	Recurrent  float64 `key:"dream.min_confidence_recurrent" env:"CTX_DREAM_MIN_CONFIDENCE_RECURRENT" default:"0.8" parse:"strict" mut:"hot" tenancy:"global-only"`
	// Decide path (dream.decide_mode eval|all). A decided link exists only
	// while none is not the argmax, so its 1 − P(none) is above 0.5, and a
	// decided recurrent verdict likewise: below 0.5 DecideLink and
	// DecideRecurrent cannot bind. The built-in DecideRecurrent 0.5 replaced
	// the generating 0.8 on this path (goldbench recurrence, 96 cases: gated
	// accuracy 0.823 at 0.8 vs 0.885 at 0.5, none-FP 0.0 at every threshold).
	DecideLink       float64 `key:"dream.decide_min_confidence_link" env:"CTX_DREAM_DECIDE_MIN_CONFIDENCE_LINK" default:"0.7" parse:"strict" mut:"hot" tenancy:"global-only"`
	DecideSupersedes float64 `key:"dream.decide_min_confidence_supersedes" env:"CTX_DREAM_DECIDE_MIN_CONFIDENCE_SUPERSEDES" default:"0.7" parse:"strict" mut:"hot" tenancy:"global-only"`
	DecideRecurrent  float64 `key:"dream.decide_min_confidence_recurrent" env:"CTX_DREAM_DECIDE_MIN_CONFIDENCE_RECURRENT" default:"0.5" parse:"strict" mut:"hot" tenancy:"global-only"`
}

// BackoffConfig is the re-dream back-off policy (curve by eval count).
type BackoffConfig struct {
	// The re-dream back-off curve is an atomic per-tenant unit: it shapes when a
	// tenant's own blocks are re-dreamed (the scheduler reads it per block), no
	// cross-tenant effect — tenant-overridable as a group (mode §3.3-listed).
	Mode        string  `key:"dream.backoff_mode" env:"CTX_DREAM_BACKOFF_MODE" default:"exp" mut:"hot" tenancy:"tenant-overridable"`
	Factor      float64 `key:"dream.backoff_factor" env:"CTX_DREAM_BACKOFF_FACTOR" default:"1.6" mut:"hot" tenancy:"tenant-overridable"`
	Grace       int     `key:"dream.backoff_grace" env:"CTX_DREAM_BACKOFF_GRACE" default:"0" mut:"hot" tenancy:"tenant-overridable"`
	CapHours    Hours   `key:"dream.backoff_cap" env:"CTX_DREAM_BACKOFF_CAP" default:"45d" mut:"hot" tenancy:"tenant-overridable"`
	MinHours    Hours   `key:"dream.backoff_min" env:"CTX_DREAM_BACKOFF_MIN" default:"12h" mut:"hot" tenancy:"tenant-overridable"`
	InertOffset int     `key:"dream.backoff_inert_offset" env:"CTX_DREAM_BACKOFF_INERT_OFFSET" default:"7" mut:"hot" tenancy:"tenant-overridable"`
}

// RerankConfig is the post-RRF rerank stage. Since the β3 cut it carries the
// query-time knobs only: WHICH reranker runs is a pool question — a rerank-role
// row dispatches to the cross-encoder sidecar, no such row leaves the
// LLM-as-judge path (handler/query.go). host/api_key/model retired with the
// tuple (retired.go names their pool destinations).
type RerankConfig struct {
	// All three surviving keys are query-time tuning of the tenant's OWN
	// queries — isolation-safe, so the whole group is tenant-overridable
	// (blend_weight §3.3-listed). The topology half of the group, which had to
	// stay global-only because it named a backend, is gone with the cut.
	Enabled     bool    `key:"rerank.enabled" env:"CTX_RERANK_ENABLED" default:"false" mut:"hot" tenancy:"tenant-overridable"`
	MaxDocs     int     `key:"rerank.max_docs" env:"CTX_RERANK_MAX_DOCS" default:"50" mut:"hot" tenancy:"tenant-overridable"`
	BlendWeight float64 `key:"rerank.blend_weight" env:"CTX_RERANK_BLEND_WEIGHT" default:"1.0" mut:"hot" tenancy:"tenant-overridable"`
	// Timeout is the deadline of the query path's ONE cross-encoder call, in
	// seconds from admission on (#223). The default is rerank.Timeout (180 s),
	// the wire's own safety net, and it is also the cap: V64 refuses a larger
	// value, because the wire would end the call at 180 s anyway. 0 reads as
	// the default (the timeout keys' sentinel). A call the deadline ends fails
	// open on the pre-rerank order, as every rerank failure does — the key lets
	// a deployment for which query latency is a constraint give up earlier.
	//
	// What it does not bound: the wait for a lease in ctx's own dispatcher on
	// a rerank target with declared slots, which runs before admission (the
	// in-house classes carry no wait budget). On a target without declared
	// slots the engine's own queue runs inside this deadline.
	//
	// tenant-overridable with the rest of the group: it shapes only the
	// tenant's OWN queries, and it ends a call earlier, never later — the
	// lease is released when it does. Whether the engine stops scoring when
	// the client goes away is not verified; a client that disconnects from a
	// query early ends the call the same way today. A call it ends is reported
	// to the pool like any timeout (ClassTimeout: a failure streak, no
	// cooldown — backends/classify.go), the same report a tenant's large
	// rerank.max_docs already produces.
	Timeout time.Duration `key:"rerank.timeout" env:"CTX_RERANK_TIMEOUT" default:"180" mut:"hot" tenancy:"tenant-overridable"`
	// ConfidentThreshold is the confidence label's threshold when a
	// cross-encoder ranked the answer (llm.ClassifySources): the highest
	// cross-encoder relevance among the sources — the sigmoid of the model's
	// logit, a probability in (0,1) — at or above it is confident, below it
	// low_confidence (the low-confidence cut, query.low_confidence_max_sources,
	// then applies). query.confident_threshold does not apply to such an
	// answer: it is calibrated for the fusion's scores, and the blended score
	// of the best candidate is at least the blend weight, whatever the
	// cross-encoder made of it.
	//
	// The default is a measurement of bge-reranker-v2-m3 (Q8_0, llama.cpp)
	// on the production corpus (2026-12-20, 392 questions, readers' grades):
	// eval.sh's five off-topic questions reach at most 0.048, the weakest
	// question it expects to be confident 0.071, and 0.06 lies between them
	// in the logit; at 0.06 six of 341 questions with a carrying source
	// among the first five fall to low_confidence. The value belongs to the
	// model: another cross-encoder needs its own measurement, and until
	// ConfidentModel names it the threshold is not read for its answers. 0
	// lets no
	// relevance lower the label; that settles the relevance comparison, not
	// the final label. Before the comparison an answer whose kept sources all
	// scored below query.score_threshold before the reranker is
	// no_relevant_blocks_found without a model call; before the key that rule
	// read the blended score, by which the score filter keeps a source, so 0
	// is not a complete way back (#764). On the synthesis path an armed
	// query.semantic_floor can refuse the answer before the synthesis, and a
	// model refusal turns confident into low_confidence. V79 keeps it in
	// [0,1].
	//
	// tenant-overridable with the rest of the group: it changes only how the
	// tenant's OWN answers are labelled and cut.
	ConfidentThreshold float64 `key:"rerank.confident_threshold" env:"CTX_RERANK_CONFIDENT_THRESHOLD" default:"0.06" mut:"hot" tenancy:"tenant-overridable"`
	// ConfidentModel names the cross-encoder ConfidentThreshold was measured
	// for (#764): the threshold is read only for an answer whose rerank row
	// sends a model name that contains it, case aside (CalibratedFor), so
	// "bge-reranker-v2-m3" covers the row of a GGUF file and of
	// "BAAI/bge-reranker-v2-m3" alike. An answer another model ranked is
	// labelled on the fusion's scale by the query.* thresholds, as after the
	// LLM judge (llm.ClassifySources): a relevance is a probability by its
	// form only, and what 0.06 of it means is a property of the model. "*" is
	// every model, the behaviour before the key; empty is the same.
	//
	// tenant-overridable with the threshold it belongs to: a tenant that
	// brings its own rerank row, or overrides the threshold, sets the pair.
	// Each key resolves by itself; changed threshold first and model second,
	// no answer reads a mixed pair.
	ConfidentModel string `key:"rerank.confident_model" env:"CTX_RERANK_CONFIDENT_MODEL" default:"bge-reranker-v2-m3" mut:"hot" tenancy:"tenant-overridable"`
}

// CalibratedFor reports whether ConfidentThreshold was measured for the
// cross-encoder model, the name the rerank row sends (ConfidentModel).
func (r RerankConfig) CalibratedFor(model string) bool {
	want := strings.TrimSpace(r.ConfidentModel)
	return want == "" || want == "*" || strings.Contains(strings.ToLower(model), strings.ToLower(want))
}

// GraphConfig is the dream-graph expansion stage (post-RRF 1-hop traversal).
type GraphConfig struct {
	// All graph-expansion knobs are query-time RRF augmentation tuning — a tenant
	// tuning its own expansion affects only its own queries, zero cross-tenant
	// effect → tenant-overridable as a group.
	Enabled                bool    `key:"graph.enabled" env:"CTX_GRAPH_EXPAND_ENABLED" default:"false" mut:"hot" tenancy:"tenant-overridable"`
	Directed               bool    `key:"graph.directed" env:"CTX_GRAPH_EXPAND_DIRECTED" default:"true" mut:"hot" tenancy:"tenant-overridable"`
	HopDepth               int     `key:"graph.hop_depth" env:"CTX_GRAPH_EXPAND_HOP_DEPTH" default:"1" mut:"hot" tenancy:"tenant-overridable"`
	SeedCount              int     `key:"graph.seed_count" env:"CTX_GRAPH_EXPAND_SEED_COUNT" default:"5" mut:"hot" tenancy:"tenant-overridable"`
	SeedScoreFloor         float64 `key:"graph.seed_score_floor" env:"CTX_GRAPH_EXPAND_SEED_SCORE_FLOOR" default:"0.5" mut:"hot" tenancy:"tenant-overridable"`
	PerSeedCap             int     `key:"graph.per_seed_cap" env:"CTX_GRAPH_EXPAND_PER_SEED_CAP" default:"3" mut:"hot" tenancy:"tenant-overridable"`
	MaxInjected            int     `key:"graph.max_injected" env:"CTX_GRAPH_EXPAND_MAX_INJECTED" default:"10" mut:"hot" tenancy:"tenant-overridable"`
	MinConfidence          float64 `key:"graph.min_confidence" env:"CTX_GRAPH_EXPAND_MIN_CONFIDENCE" default:"0.75" mut:"hot" tenancy:"tenant-overridable"`
	MinConfidenceRecurrent float64 `key:"graph.min_confidence_recurrent" env:"CTX_GRAPH_EXPAND_MIN_CONFIDENCE_RECURRENT" default:"0.8" mut:"hot" tenancy:"tenant-overridable"`
	BoostWeight            float64 `key:"graph.boost_weight" env:"CTX_GRAPH_EXPAND_BOOST_WEIGHT" default:"0.20" mut:"hot" tenancy:"tenant-overridable"`
	HubDamping             bool    `key:"graph.hub_damping" env:"CTX_GRAPH_EXPAND_HUB_DAMPING" default:"true" mut:"hot" tenancy:"tenant-overridable"`
	WeightTopical          float64 `key:"graph.weight_topical" env:"CTX_GRAPH_EXPAND_WEIGHT_TOPICAL" default:"0.5" mut:"hot" tenancy:"tenant-overridable"`
	WeightFactual          float64 `key:"graph.weight_factual" env:"CTX_GRAPH_EXPAND_WEIGHT_FACTUAL" default:"0.9" mut:"hot" tenancy:"tenant-overridable"`
	WeightCausal           float64 `key:"graph.weight_causal" env:"CTX_GRAPH_EXPAND_WEIGHT_CAUSAL" default:"0.9" mut:"hot" tenancy:"tenant-overridable"`
	WeightRecurrent        float64 `key:"graph.weight_recurrent" env:"CTX_GRAPH_EXPAND_WEIGHT_RECURRENT" default:"1.0" mut:"hot" tenancy:"tenant-overridable"`
	NewPlacementFrac       float64 `key:"graph.new_placement_frac" env:"CTX_GRAPH_EXPAND_NEW_PLACEMENT_FRAC" default:"0.6" mut:"hot" tenancy:"tenant-overridable"`
}

// GraphOverviewConfig is the F5-W6 landkarte rebuild job (precomputed Louvain
// cluster supergraph, design 07-graph-overview.md). Distinct from GraphConfig
// (the RRF query-time 1-hop expansion) — same graph domain, separate surface.
// The rebuild runs offline in the scheduler; the read endpoint (W2) gates on
// Enabled too. RebuildInterval default is seconds (6h), like the other
// duration keys.
type GraphOverviewConfig struct {
	// The landkarte is an offline, process-global supergraph rebuilt by the
	// scheduler over the whole corpus — not per-tenant today → global-only.
	// (The per-tenant rebuild loop is under construction on the B line; the
	// rebuild POLICY knobs below stay server-global even then.)
	Enabled         bool          `key:"graph_overview.enabled" env:"CTX_GRAPH_OVERVIEW_ENABLED" default:"false" mut:"hot" tenancy:"global-only"`
	RebuildInterval time.Duration `key:"graph_overview.rebuild_interval" env:"CTX_GRAPH_OVERVIEW_REBUILD_INTERVAL" default:"21600" mut:"hot" tenancy:"global-only"`
	Resolution      float64       `key:"graph_overview.resolution" env:"CTX_GRAPH_OVERVIEW_RESOLUTION" default:"1.0" mut:"hot" tenancy:"global-only"`
	// MaxNodes is the load-bearing liveness guard (B-W1/B2-C1): Louvain past
	// ~200k nodes hits a convergence wall (bench 019ec56f); a larger node set
	// skips the rebuild fail-safe. 0 = uncapped.
	MaxNodes int `key:"graph_overview.max_nodes" env:"CTX_GRAPH_OVERVIEW_MAX_NODES" default:"200000" mut:"hot" parse:"strict" tenancy:"global-only"`
	// RebuildTimeout bounds one rebuild run (secondary liveness guard, B-W1).
	// Seconds, like the other duration keys. A running Modularize cannot be
	// interrupted — the timeout abandons it (documented goroutine leak) and
	// keeps the scheduler loop alive. 0 → 900s.
	RebuildTimeout time.Duration `key:"graph_overview.rebuild_timeout" env:"CTX_GRAPH_OVERVIEW_REBUILD_TIMEOUT" default:"900" mut:"hot" tenancy:"global-only"`
	// TombstoneRetention is the window in which a RETIRED topic keeps its
	// substance available for a re-attach (E2-01 / Amendment A01-2, wave W3):
	// a birth candidate first probes its members against the core_blocks of
	// tombstones of the SAME scope that died no longer ago than this, and
	// re-attaches instead of minting a fresh identity. That is what lets a
	// batch import which tears a partition apart across several rebuilds find
	// its old topics again instead of renaming the whole map.
	//
	// Seconds like the other duration keys; 45 d is the proposal of the
	// decision record (dream.backoff_cap order of magnitude) and covers
	// several rebuild cycles at the 6 h cadence. 0 disables the re-attach
	// path entirely — the run then behaves like pure one-generation matching,
	// which mints a NEW topic and never revives a foreign identity, so the
	// off state is the fail-closed one.
	//
	// NOT parse:"strict": a retention horizon is a cadence, not a security
	// ceiling — same classification as rebuild_timeout one line up. The purge
	// that consumes the same key is wave W8; W3 only reads it.
	TombstoneRetention time.Duration `key:"graph_overview.tombstone_retention" env:"CTX_GRAPH_OVERVIEW_TOMBSTONE_RETENTION" default:"3888000" mut:"hot" tenancy:"global-only"`

	// RunRetention is the horizon of the run journal (Achse 04 / S2, migration
	// 130). Seconds like every other duration key; 90 d is the design proposal.
	//
	// The journal is one row per rebuild ATTEMPT, and the rebuild is a
	// background job on a fixed cadence — at 4 runs/day over 3 scopes that is
	// ~12 rows/day, so 90 d is ~1.100 rows. The retention exists not because
	// the table grows dangerously but because an unbounded audit table is a
	// slow leak: the row count has to have a ceiling somebody chose.
	//
	// 0 keeps every row forever — a deliberate operator choice for a forensic
	// window, not an accident: the purge is a no-op then, never an error.
	//
	// NOT parse:"strict": a retention horizon is a cadence, not a security
	// ceiling — same classification as rebuild_timeout and tombstone_retention.
	RunRetention time.Duration `key:"graph_overview.run_retention" env:"CTX_GRAPH_OVERVIEW_RUN_RETENTION" default:"7776000" mut:"hot" tenancy:"global-only"`

	// CSRLoader switches the rebuild's input path from the []rawEdge
	// materialisation to the two-pass CSR cursor build (Achse 04 / S3).
	//
	// Ships OFF and is meant to stay off until the identity gate has been green
	// across several deploys. The reason is operational, not technical: on a
	// live system whose deploys are built from tag worktrees, rolling a binary
	// back is the most expensive form of undo there is, and flipping a config
	// key is the cheapest. The old path stays in the binary next to it.
	//
	// What flipping it buys, measured: the []rawEdge slice, the symmetrisation
	// map and the string→index map all disappear. At the 200k node cap those
	// three are the bulk of the 423 MB the current path peaks at.
	CSRLoader bool `key:"graph_overview.csr_loader" env:"CTX_GRAPH_OVERVIEW_CSR_LOADER" default:"false" mut:"hot" tenancy:"global-only"`

	// ── S6+S7: engine switch and time budget (design/04 §4.9) ──────────────
	//
	// Engine ships "gonum" and is meant to stay there until an announced
	// release cut: switching it is a ONE-TIME, GLOBAL partition break — every
	// cluster_id is recomputed, and the topic layer absorbs that through the
	// tombstone re-attach window, which has to be widened over the cut first
	// (UD-03-04). Flipping this key casually renames the whole map.
	//
	// parse:"strict" — an unknown value is a BOOT error, never a silent
	// fallback to gonum. Someone who writes engine=leiden has an expectation;
	// a fallback would disappoint it silently, with a partition that looks as
	// if it had been computed as asked.
	Engine string `key:"graph_overview.engine" env:"CTX_GRAPH_OVERVIEW_ENGINE" default:"gonum" mut:"hot" parse:"strict" tenancy:"global-only"`
	// TimeBudget is the PRIMARY liveness guard once engine=ctx: the own mover
	// checks ctx between queue blocks and aborts cleanly, where gonum's
	// Modularize can only be SIGKILLed. Seconds. 0 = off.
	//
	// It bounds the COMPUTE phase alone, not the load: a budget spanning both
	// would report a slow disk as compute time. The load stays under
	// rebuild_timeout like everything else.
	TimeBudget time.Duration `key:"graph_overview.time_budget" env:"CTX_GRAPH_OVERVIEW_TIME_BUDGET" default:"600" mut:"hot" tenancy:"global-only"`
	// MaxNodesCtx is the emergency stop of the own kernel — NOT a second
	// max_nodes. The ENGINE picks which key applies (UD-07-04): max_nodes for
	// gonum, this one for ctx. Two keys with static defaults rather than one
	// engine-dependent default, because the struct-tag mechanism cannot
	// express the latter and a hot engine switch would make it ambiguous.
	// The value that actually applied is in every journal row (max_nodes_eff).
	MaxNodesCtx int `key:"graph_overview.max_nodes_ctx" env:"CTX_GRAPH_OVERVIEW_MAX_NODES_CTX" default:"5000000" mut:"hot" parse:"strict" tenancy:"global-only"`
	// Refine enables the Leiden refinement pass (S5) — every delivered
	// community is connected. Default ON, effective only at engine=ctx
	// (UD-04-04): a disconnected community is a bad topic and a bad
	// core_blocks core, so the quality of axes 01 and 03 depends on it.
	Refine bool `key:"graph_overview.refine" env:"CTX_GRAPH_OVERVIEW_REFINE" default:"true" mut:"hot" tenancy:"global-only"`
	// WorkerMemLimit caps the rebuild CHILD's Go heap, in bytes (S7b). 0 = off.
	//
	// DEFAULT IS OFF, and that deviates from design/04 §3.4 on purpose. The
	// design proposed 160 MiB — a figure that predates the S1 measurement.
	// The current compute path peaks at ~423 MB at the 200k node cap, so a
	// 160 MiB ceiling would abort EVERY run at today's cap: a memory guard
	// would become a memory ban and the map would freeze permanently.
	//
	// Pick the value against `peak_rss_kb` in the run journal, which exists
	// for exactly this. UD-02-04 suggests ~60 % of the container limit as a
	// starting point once the compute path has been measured on your corpus.
	//
	// The child ALSO reads this through the inherited environment
	// (overview.WorkerMemLimitEnv) to limit its own heap before it has any
	// options — a runtime knob has to be available before the protocol is.
	// ComponentSplit enables the connected-component pre-pass with γ rescaling
	// (S8), effective only at engine=ctx. Default ON because it is PROVABLY
	// objective-identical (design/04 §4.4), not a heuristic trade: a community
	// spanning two components can always be split with strictly positive ΔQ, so
	// the global maximisation decomposes exactly — provided γ is rescaled per
	// component (γ_t = γ·m_t/m). Without the rescaling the pre-pass would
	// silently change the resolution for small components.
	//
	// The honest yield today is 6.3 % (75 of 1 192 live nodes sit outside the
	// giant component) and it shrinks as the corpus grows, because a giant
	// component is the structurally enforced normal form above the percolation
	// threshold. The lasting gain is component_n as a measurable quantity.
	// DeltaPersist writes only CHANGED member rows instead of delete-all +
	// insert-all (S9b). Result-identical — that is a gate, not an assumption.
	//
	// What it is actually for is not speed but VACUUM PRESSURE: the full
	// replacement rewrites every member row on every run and marks every old
	// one dead. At 9.8M members and four runs a day that is 39.2M dead tuples
	// per day on a table with 9.8M live rows — permanent autovacuum plus index
	// bloat on three indexes, a operational risk that has nothing to do with
	// compute time.
	//
	// Default ON: it is strictly less work for an identical result. `false`
	// reproduces the pre-S9b behaviour exactly, which is the rollback path.
	DeltaPersist   bool `key:"graph_overview.delta_persist" env:"CTX_GRAPH_OVERVIEW_DELTA_PERSIST" default:"true" mut:"hot" tenancy:"global-only"`
	ComponentSplit bool `key:"graph_overview.component_split" env:"CTX_GRAPH_OVERVIEW_COMPONENT_SPLIT" default:"true" mut:"hot" tenancy:"global-only"`
	WorkerMemLimit int  `key:"graph_overview.worker_mem_limit" env:"CTX_GRAPH_OVERVIEW_WORKER_MEM_LIMIT" default:"0" mut:"hot" tenancy:"global-only"`

	// ── W6: the LLM label pipeline (design/01 §3.5/§4.8, Amendments A01-3/A01-4) ──
	//
	// LabelEnabled ships TRUE, unlike graph_overview.enabled — decision E7-01
	// ("wir wollen ja, dass nutzer das auch verwenden"). The knob that keeps a
	// fresh install quiet is NOT this one but LabelMinTopics one line down: a
	// corpus with fewer living topics than the threshold is not complex enough
	// for automatic naming to be worth an inference budget, and the
	// deterministic W5 fallback already labels every topic. false stays the
	// hard opt-out.
	LabelEnabled bool `key:"graph_overview.label_enabled" env:"CTX_GRAPH_OVERVIEW_LABEL_ENABLED" default:"true" mut:"hot" tenancy:"global-only"`
	// LabelInterval is the label arm's cadence — deliberately DECOUPLED from
	// rebuild_interval (6 h): a label only has to follow a core drift, and the
	// cold-start backlog needs a place to work itself off. Seconds.
	LabelInterval time.Duration `key:"graph_overview.label_interval" env:"CTX_GRAPH_OVERVIEW_LABEL_INTERVAL" default:"3600" mut:"hot" tenancy:"global-only"`
	// LabelBatch is the TICK cap — topics per tick, across ALL scopes of the
	// tenant that tick serves, never per scope (design/01 §3.5). A per-scope
	// limit would be S × batch calls for a tenant with S scopes and the cap
	// would not cap. This is layer one of the three against the cold-start
	// storm (B8); layer two is the demand yield INSIDE the batch loop, layer
	// three the background lease preempt.
	LabelBatch int `key:"graph_overview.label_batch" env:"CTX_GRAPH_OVERVIEW_LABEL_BATCH" default:"200" mut:"hot" parse:"strict" tenancy:"global-only"`
	// LabelMinTopics is the complexity threshold of decision E7-01: below this
	// many LIVING topics a scope is not labelled at all — no LLM call, no
	// error, the W5 fallback carries the map. It is what turns "default on"
	// from a boot-time storm into an event that happens exactly once, when a
	// corpus becomes complex enough to need names, and incrementally after.
	LabelMinTopics int `key:"graph_overview.label_min_topics" env:"CTX_GRAPH_OVERVIEW_LABEL_MIN_TOPICS" default:"10" mut:"hot" parse:"strict" tenancy:"global-only"`
	// LabelPromptMaxTitles caps how many core-block titles reach one prompt.
	// A declared RESOURCE bound (Amendment A01-7), never a semantic one: the
	// Substanz-Kern is self-adaptive and can be large in a hub cluster, and a
	// prompt has a token budget. ~24 titles ≈ 600–800 tokens.
	LabelPromptMaxTitles int `key:"graph_overview.label_prompt_max_titles" env:"CTX_GRAPH_OVERVIEW_LABEL_PROMPT_MAX_TITLES" default:"24" mut:"hot" parse:"strict" tenancy:"global-only"`
	// LabelCredentialsFallbackOnly is stage 3 of the label output hardening
	// (Amendment A01-3 / decision E4-02) and ships OFF by design: stages 1 and
	// 2 — the sensitivity scan over the finished label and the deterministic
	// echo gate — are unconditional, this one is the opt-in that takes a
	// credentials core out of the LLM path entirely and leaves it with its
	// deterministic fallback name.
	LabelCredentialsFallbackOnly bool `key:"graph_overview.label_credentials_fallback_only" env:"CTX_GRAPH_OVERVIEW_LABEL_CREDENTIALS_FALLBACK_ONLY" default:"false" mut:"hot" tenancy:"global-only"`
	// LabelTimeout is the budget of ONE topic label, in seconds. The default 90
	// is the legacy topiclabel package constant verbatim, so an unset key is
	// the behaviour that shipped.
	//
	// It is a TOTAL budget, not a wire ceiling — and that distinction is the
	// whole point of the key (issue #37). The deadline is attached BEFORE the
	// call enters the dispatch admission queue (topiclabel labelOne →
	// llm.ChainCall → dispatch Acquire), so the queue wait is spent from the
	// same 90 s the model call then has to finish inside. On a saturated
	// single-backend pool that is not a theoretical split: the label can burn
	// the entire budget waiting for a slot and die with `acquire_expired`
	// before it ever reaches a wire.
	//
	// A `timeouts.digest` entry on the serving context_backends row is
	// therefore NOT the knob for that situation. It bounds only the wire call,
	// and it is additionally clamped by this key — the outer deadline is
	// already running when the per-backend one is applied, so the smaller of
	// the two wins and a row value above this key cannot take effect. Raise
	// THIS key first, the row second.
	//
	// global-only for the verbatim GraphOverviewConfig rationale: labelling is
	// one background job producing one shared artefact, so its budget steers a
	// process resource, not a tenant's own query resolution.
	LabelTimeout time.Duration `key:"graph_overview.label_timeout" env:"CTX_GRAPH_OVERVIEW_LABEL_TIMEOUT" default:"90" mut:"hot" tenancy:"global-only"`
}

// RootMapConfig is the Achse-02 root-map surface (plan-cluster-topicmap
// design/02 §4.8): the cluster-per-line map that replaces the block-per-line
// topic map. It is the third prefix of the K6 namespace cut — `graph_overview.*`
// owns the rebuild, `cluster.*` the consumption, `root_map.*` the MAP — and
// wave W-D declares it ONCE and COMPLETELY, including the two knobs whose
// consumer (W-F, the meta-cluster level) lands later. A namespace that grows
// wave by wave forces a compose edit per wave, and a knob the container cannot
// receive is not a knob.
//
// EVERY key is global-only, with the GraphOverviewConfig rationale verbatim:
// the map is written per tenant, but its PRODUCTION is one background job over
// one shared artefact — cadence, budget and caps steer a process resource, not
// a tenant's own query resolution.
type RootMapConfig struct {
	// Enabled is the master gate. Default OFF makes W-D a no-op deploy: the
	// scheduler's tail call returns before its first query, so the wave changes
	// nothing observable until the flag is flipped (pausability invariant).
	Enabled bool `key:"root_map.enabled" env:"CTX_ROOT_MAP_ENABLED" default:"false" mut:"hot" tenancy:"global-only"`
	// BudgetBytes is the map's line budget — the deckel, not the target: the
	// renderer MEASURES and stops, so a smaller corpus simply produces a
	// smaller map. parse:"strict" because it is a size ceiling on a persisted
	// artefact: a malformed value must abort the boot, never silently widen the
	// budget. Run refuses anything above the 50 KB public write cap
	// (context_store blockSizeLimit parity) before it touches the database.
	BudgetBytes int `key:"root_map.budget_bytes" env:"CTX_ROOT_MAP_BUDGET_BYTES" default:"15360" mut:"hot" parse:"strict" tenancy:"global-only"`
	// SmallClusterMax is the collector-line threshold (§4.4c): clusters at or
	// below it are counted, never rendered as topics. At scale this is what
	// turns tens of thousands of link-poor clusters into one honest line.
	SmallClusterMax int `key:"root_map.small_cluster_max" env:"CTX_ROOT_MAP_SMALL_CLUSTER_MAX" default:"2" mut:"hot" tenancy:"global-only"`
	// FooterReserveBytes is the space the measuring loop keeps free for the two
	// accounting lines. The renderer errors instead of truncating them: a map
	// that loses its own footer is a map that stops accounting.
	FooterReserveBytes int `key:"root_map.footer_reserve_bytes" env:"CTX_ROOT_MAP_FOOTER_RESERVE_BYTES" default:"512" mut:"hot" tenancy:"global-only"`
	// CountTimeout caps the coverage counts — the only O(corpus) step of the
	// map. Bare seconds like every other duration key. On expiry the map drops
	// the denominator instead of estimating it: pg_class.reltuples can filter
	// neither scope nor is_archived, and a global figure inside a scope-owned
	// block is the BP-1 difference channel.
	CountTimeout time.Duration `key:"root_map.count_timeout" env:"CTX_ROOT_MAP_COUNT_TIMEOUT" default:"5" mut:"hot" tenancy:"global-only"`
	// The three super_* knobs are consumed: events/scheduler.go:1264, :1423-1427
	// and handler/digest.go:125 carry them into rootmap/run.go:283 and
	// overview/cluster.go:606-609.
	SuperEnabled       bool    `key:"root_map.super_enabled" env:"CTX_ROOT_MAP_SUPER_ENABLED" default:"false" mut:"hot" tenancy:"global-only"`
	SuperMinResolution float64 `key:"root_map.super_min_resolution" env:"CTX_ROOT_MAP_SUPER_MIN_RESOLUTION" default:"0.2" mut:"hot" tenancy:"global-only"`
	SuperMaxNodes      int     `key:"root_map.super_max_nodes" env:"CTX_ROOT_MAP_SUPER_MAX_NODES" default:"20000" mut:"hot" parse:"strict" tenancy:"global-only"`
}

// ClusterConfig is the Achse-03 cluster-consumption RANKING surface
// (plan-cluster-topicmap design/03 §4.9): the query-time knobs of the
// categorical retrieval stage that boosts results sharing a Louvain cluster
// with the strong hits of a query. It is the sibling of GraphConfig (the
// kantenbasierte dream-graph expansion) — same domain, kategorische instead of
// kantenbasierte Evidenz — and split from ClusterOpsConfig along the same line
// GraphConfig / GraphOverviewConfig already draw: ranking policy here,
// wire/operations there.
//
// Wave C0 declares the group COMPLETELY and without a consumer (K6: the only
// cluster.*-declaring wave); C3/C8/C9 wire their fields later. Every default is
// therefore the SHIPPED-dark state — flipping Enabled is a data flip, not a
// re-tuning exercise.
type ClusterConfig struct {
	// Every knob is query-time RRF augmentation tuning: a tenant tuning its own
	// cluster boost affects only its own queries, zero cross-tenant effect →
	// tenant-overridable as a group (verbatim the GraphConfig rationale above).
	Enabled     bool    `key:"cluster.enabled" env:"CTX_CLUSTER_ENABLED" default:"false" mut:"hot" tenancy:"tenant-overridable"`
	SeedCount   int     `key:"cluster.seed_count" env:"CTX_CLUSTER_SEED_COUNT" default:"10" mut:"hot" tenancy:"tenant-overridable"`
	TopClusters int     `key:"cluster.top_clusters" env:"CTX_CLUSTER_TOP_CLUSTERS" default:"2" mut:"hot" tenancy:"tenant-overridable"`
	MinShare    float64 `key:"cluster.min_share" env:"CTX_CLUSTER_MIN_SHARE" default:"0.25" mut:"hot" tenancy:"tenant-overridable"`
	BoostWeight float64 `key:"cluster.boost_weight" env:"CTX_CLUSTER_BOOST_WEIGHT" default:"0.12" mut:"hot" tenancy:"tenant-overridable"`
	// SizeDamping normalises a cluster's share by its corpus share. Default TRUE
	// (UD-04-03): at the Ziel-Scale the measured Heavy-Tail (live Median 6 vs
	// max 133 = 11 % of all nodes) degenerates the un-damped boost — a mega
	// cluster wins nearly every query by construction. Shipping it armed keeps
	// the semantics identical from day one instead of changing behaviour on the
	// way to scale; the A/B knob stays.
	SizeDamping bool `key:"cluster.size_damping" env:"CTX_CLUSTER_SIZE_DAMPING" default:"true" mut:"hot" tenancy:"tenant-overridable"`
	// The centroid arm (C8) is the query-INDEPENDENT prior: "where does this
	// question live" even when RRF returns nothing usable. Read only once the
	// centroid table (migration 128) exists and is filled — an empty table is a
	// documented state, not an error: share_centroid is then 0 and the fusion
	// falls back onto the seed arm scaled by (1-centroid_weight).
	CentroidEnabled bool    `key:"cluster.centroid_enabled" env:"CTX_CLUSTER_CENTROID_ENABLED" default:"false" mut:"hot" tenancy:"tenant-overridable"`
	CentroidWeight  float64 `key:"cluster.centroid_weight" env:"CTX_CLUSTER_CENTROID_WEIGHT" default:"0.5" mut:"hot" tenancy:"tenant-overridable"`
	CentroidTopK    int     `key:"cluster.centroid_top_k" env:"CTX_CLUSTER_CENTROID_TOP_K" default:"3" mut:"hot" tenancy:"tenant-overridable"`
	// InjectMax caps how many unseen blocks of the winning cluster C9 may add to
	// a result set. Default 0 = the stage never injects — arming it is a
	// deliberate step after the eval measurement, never a side effect of a
	// deploy. Declared here (not in C9) because K6 keeps the namespace in ONE
	// wave; a knob whose default is a documented no-op is not an operator trap.
	InjectMax int `key:"cluster.inject_max" env:"CTX_CLUSTER_INJECT_MAX" default:"0" mut:"hot" tenancy:"tenant-overridable"`
}

// ClusterOpsConfig is the Achse-03 WIRE and OPERATIONS surface (design/03 §4.9)
// — the counterpart to ClusterConfig, cut exactly like GraphOverviewConfig sits
// next to GraphConfig.
//
// EVERY key is global-only, and the reason differs per group but never
// disappears: ego_annotate / ego_annotate_max_nodes / facet_enabled /
// route_enabled are WIRE CONTRACTS (a response shape that differs per tenant is
// a shape no client can rely on), max_staleness guards the integrity of a
// SHARED artefact (the landkarte), and the centroid_* knobs steer ONE
// process-wide background build.
type ClusterOpsConfig struct {
	// MaxStaleness is the age past which the cluster stage switches itself off
	// (C4): a boost computed from a frozen map is a confident wrong answer.
	// Bare seconds like the other duration keys (24h).
	MaxStaleness time.Duration `key:"cluster.max_staleness" env:"CTX_CLUSTER_MAX_STALENESS" default:"86400" mut:"hot" tenancy:"global-only"`
	EgoAnnotate  bool          `key:"cluster.ego_annotate" env:"CTX_CLUSTER_EGO_ANNOTATE" default:"false" mut:"hot" tenancy:"global-only"`
	// EgoAnnotateMaxNodes is the annotation's OWN ceiling, deliberately below
	// the ego route ceiling (egoMaxLimit 1500): above it C2 answers with empty
	// arrays plus a trip instead of lowering the whole route's ceiling or
	// blowing the latency gate. /api/graph/all defaults limit to the ceiling, so
	// this is the normal case there, not the corner case.
	EgoAnnotateMaxNodes int  `key:"cluster.ego_annotate_max_nodes" env:"CTX_CLUSTER_EGO_ANNOTATE_MAX_NODES" default:"500" mut:"hot" tenancy:"global-only"`
	FacetEnabled        bool `key:"cluster.facet_enabled" env:"CTX_CLUSTER_FACET_ENABLED" default:"false" mut:"hot" tenancy:"global-only"`
	RouteEnabled        bool `key:"cluster.route_enabled" env:"CTX_CLUSTER_ROUTE_ENABLED" default:"false" mut:"hot" tenancy:"global-only"`
	// The centroid build (C8) runs in its OWN transaction after the persist
	// commit — never inside it: the rebuild is all-or-nothing under
	// graph_overview.rebuild_timeout, so a centroid step inside would roll back
	// a complete, good rebuild whenever the sum overruns.
	CentroidBuild   bool          `key:"cluster.centroid_build" env:"CTX_CLUSTER_CENTROID_BUILD" default:"false" mut:"hot" tenancy:"global-only"`
	CentroidTimeout time.Duration `key:"cluster.centroid_timeout" env:"CTX_CLUSTER_CENTROID_TIMEOUT" default:"300" mut:"hot" tenancy:"global-only"`
	CentroidBatch   int           `key:"cluster.centroid_batch" env:"CTX_CLUSTER_CENTROID_BATCH" default:"500" mut:"hot" tenancy:"global-only"`
	// CentroidWorkMem is the per-statement work_mem of the aggregation step (a
	// PG memory literal, e.g. "256MB"). C8 owns its validation and its
	// application — it is a SET LOCAL value, so the consumer must whitelist the
	// literal form rather than interpolate it raw.
	CentroidWorkMem string `key:"cluster.centroid_work_mem" env:"CTX_CLUSTER_CENTROID_WORK_MEM" default:"256MB" mut:"hot" tenancy:"global-only"`
	// CentroidANNThreshold is a declared RESOURCE limit, not a semantic one
	// (UD-02-03): below it the centroid read is an exact scan — no recall
	// question, no index churn — above it C8 builds the HNSW index.
	//
	// 5.000, CALIBRATED AGAINST THE C8 MEASUREMENT, not the 50.000 placeholder
	// C0 shipped. Two numbers moved it (centroid_cost_integration_test.go,
	// reproducible): halfvec(1024) is 2052 B and therefore lands JUST over the
	// 2-kB TOAST threshold, so every centroid is an out-of-line read — 3.604 B
	// touched per row on a full scan, 1,7× the "~2 kB/row ⇒ ~170 MB @83.000" the
	// design assumed; and the measured exact-scan p95 holds the 25 ms retrieval
	// budget up to ≈3.300 centroids on a warm cache. 5.000 keeps the exact scan
	// where it is genuinely cheaper than an index and hands over before the hot
	// path pays for it. At 50.000 one probe would have scanned ≈172 MB.
	CentroidANNThreshold int `key:"cluster.centroid_ann_threshold" env:"CTX_CLUSTER_CENTROID_ANN_THRESHOLD" default:"5000" mut:"hot" tenancy:"global-only"`
	CentroidEFSearch     int `key:"cluster.centroid_ef_search" env:"CTX_CLUSTER_CENTROID_EF_SEARCH" default:"100" mut:"hot" tenancy:"global-only"`
}

// GraphCacheConfig is the Achse-05 CSR graph-cache track (design/05 §4.7). It
// governs the in-process adjacency cache over BOTH link tables (dream +
// structural) and its rebuild job (W05.2). Doctrine "Mechanismus = Code / Policy
// = Daten": the CSR build, the state automaton and the dirty clock are code in
// internal/graphcache; every numeric knob lives here.
//
// EVERY key is global-only — including the future serve flags — and the §4.7
// rationale is deliberately explicit (not just the fail-closed default): the
// cache is ONE process-global heap structure (a single CSR snapshot over the
// whole corpus) served by ONE rebuild goroutine. A per-tenant override would
// touch NOTHING tenant-private (config.go:62-67 tenancy rule) — enabled and the
// cadence own a shared process resource, and a tenant-tunable rebuild cadence or
// staleness ceiling could only mis-tune or disarm the one shared cache the whole
// process serves from (the OOM-Guard / Prozess-Ressource argument, §4.7). Unlike
// the security-ceiling caps, this group carries NO parse:"strict" (RecallCheck
// precedent): an operational tuning knob falling back to its protective default
// on a malformed value is the right degradation, never a boot-abort.
type GraphCacheConfig struct {
	// Enabled is the master gate (default FALSE, §4.7): the rebuild job stays
	// inert until enabled, and every consumer path (W05.5+) reads a nil Current()
	// → SQL fallback. A hot enable triggers a fresh boot-build on the next loop.
	Enabled bool `key:"graph_cache.enabled" env:"CTX_GRAPH_CACHE_ENABLED" default:"false" mut:"hot" tenancy:"global-only"`
	// RebuildInterval is the HARD interval (§4.3): an unconditional rebuild at
	// least this often, measured from the last build START — it covers missed
	// NOTIFYs (listener reconnect) and the signal-free past. Seconds (6h default),
	// like the other duration keys.
	RebuildInterval time.Duration `key:"graph_cache.rebuild_interval" env:"CTX_GRAPH_CACHE_REBUILD_INTERVAL" default:"21600" mut:"hot" tenancy:"global-only"`
	// DebounceWindow is the quiet period a dirty signal must age before a
	// signal-driven rebuild fires (§4.3, quiet = now − lastDirtyAt). Seconds.
	DebounceWindow time.Duration `key:"graph_cache.debounce_window" env:"CTX_GRAPH_CACHE_DEBOUNCE_WINDOW" default:"60" mut:"hot" tenancy:"global-only"`
	// MinRebuildInterval is the upper bound on rebuild FREQUENCY (§4.3): a
	// signal-driven rebuild is suppressed until this long since the last build
	// start, so periodic link-writes cannot trigger a rebuild storm. Seconds.
	MinRebuildInterval time.Duration `key:"graph_cache.min_rebuild_interval" env:"CTX_GRAPH_CACHE_MIN_REBUILD_INTERVAL" default:"300" mut:"hot" tenancy:"global-only"`
	// MaxPendingAge is the starvation bound (§4.3): a rebuild fires no later than
	// this after the OLDEST unconsumed signal (firstPendingAt), even under writes
	// denser than DebounceWindow. Seconds.
	MaxPendingAge time.Duration `key:"graph_cache.max_pending_age" env:"CTX_GRAPH_CACHE_MAX_PENDING_AGE" default:"600" mut:"hot" tenancy:"global-only"`
	// MaxStaleness is the Dirty-Age degradation threshold (§4.3/§4.6): once a
	// signal is pending AND its Dirty-Age (now − firstPendingAt) exceeds this, the
	// automaton goes Degraded and consumers fall back to SQL. It bounds the
	// maximum cache lie. Seconds (15 min default). It is Dirty-Age, NOT build age
	// — an idle DB never degrades (§4.3 idle regime).
	MaxStaleness time.Duration `key:"graph_cache.max_staleness" env:"CTX_GRAPH_CACHE_MAX_STALENESS" default:"900" mut:"hot" tenancy:"global-only"`
	// FailedThreshold is the number of consecutive build failures after which the
	// state turns Failed (status red + an error log per attempt, §4.6).
	FailedThreshold int `key:"graph_cache.failed_threshold" env:"CTX_GRAPH_CACHE_FAILED_THRESHOLD" default:"3" mut:"hot" tenancy:"global-only"`
	// DegreeWalkBudget caps the hint-filtered degree walk (§4.1, E-05-3a); the
	// degree becomes a lower bound past it. Consumed by the W05.6 degree path;
	// laid down here so the whole graph_cache.* group is one surface.
	DegreeWalkBudget int `key:"graph_cache.degree_walk_budget" env:"CTX_GRAPH_CACHE_DEGREE_WALK_BUDGET" default:"4000" mut:"hot" tenancy:"global-only"`
	// ServeEgo / ServeExpand are the W05.5 / W05.7 consumer flags (default false):
	// laid down here so the surface is complete, but no consumer reads them yet.
	ServeEgo    bool `key:"graph_cache.serve_ego" env:"CTX_GRAPH_CACHE_SERVE_EGO" default:"false" mut:"hot" tenancy:"global-only"`
	ServeExpand bool `key:"graph_cache.serve_expand" env:"CTX_GRAPH_CACHE_SERVE_EXPAND" default:"false" mut:"hot" tenancy:"global-only"`
}

// QueryConfig is the query-path tuning surface: synthesis thresholds, prompt
// version, temporal timezone, rate limits.
type QueryConfig struct {
	// Query-path tuning is per-tenant request behavior (synthesis thresholds,
	// prompt version, temporal timezone, rate limits — score_threshold and the
	// rate limits §3.3-listed); each affects only that tenant's own queries.
	ScoreThreshold     float64        `key:"query.score_threshold" env:"CTX_SCORE_THRESHOLD" default:"0.001" mut:"hot" tenancy:"tenant-overridable"`
	ConfidentThreshold float64        `key:"query.confident_threshold" env:"CTX_CONFIDENT_THRESHOLD" default:"0.008" mut:"hot" tenancy:"tenant-overridable"`
	PromptVersion      string         `key:"query.prompt_version" env:"CTX_PROMPT_VERSION" default:"v5.2" mut:"hot" tenancy:"tenant-overridable"`
	Timezone           *time.Location `key:"query.timezone" env:"CTX_TIMEZONE" default:"" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	// RateLimitWrite is this scope's value alone. A key's write budget also
	// counts the rows at its tenant's other scopes: settings.ReadWriteBudget.
	RateLimitWrite     int            `key:"query.rate_limit_write" env:"CTX_RATE_LIMIT_WRITE" default:"100" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	RateLimitRead      int            `key:"query.rate_limit_read" env:"CTX_RATE_LIMIT_READ" default:"0" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	// SemanticFloor is the post-fusion confidence gate (E-M6). The 4-Way RRF
	// fusion is purely RANK-based: the semantic arm always returns its 75
	// nearest neighbours no matter how far away they are, so an off-topic query
	// still produces a rank-1 semantic hit (0.45/61 = 0.0074) that a single
	// lexical graze lifts past ConfidentThreshold. The result set then looks
	// answerable, and the only thing that says otherwise is a full synthesis
	// call whose entire output is a refusal.
	//
	// The floor is the distance signal the fusion throws away: a MINIMUM cosine
	// similarity the best embedding-compared result must reach before the
	// question is worth an LLM call. It is deliberately NOT a candidate filter
	// inside the arm (that kills recall on DE↔EN and terse phrasings and acts
	// BEFORE fusion) — it reads the fused set and only decides go/no-go.
	//
	// 0 = off, and off is the shipped default: the separating value is a
	// property of the CORPUS (how far the nearest neighbour of a foreign
	// question lands), so it can only be set from a measurement of the corpus
	// it guards. Range is [0,1) — see V26 in validate.go.
	//
	// Measured on the live corpus (2026-08-25, 39 of the 47 eval queries):
	// off-topic questions top out at 0.407 nearest-neighbour similarity, the
	// weakest genuine question sits at 0.437, and nothing lies between them —
	// 0.42 separates the two classes with room on both sides. Those are ONE
	// corpus's numbers and deliberately not the default: a floor shipped
	// pre-armed would start refusing questions on installs nobody measured.
	//
	// tenant-overridable like the two thresholds above and for the same reason:
	// it changes only how that tenant's OWN queries are answered.
	//
	// A cosine of the serving embedding model's space (scale:"cosine",
	// migration 202): a settings row counts only for the model it was written
	// under (settings.bindCosineRows).
	SemanticFloor float64 `key:"query.semantic_floor" env:"CTX_SEMANTIC_FLOOR" default:"0" mut:"hot" tenancy:"tenant-overridable" scale:"cosine"`
	// LowConfidenceMaxSources is how many sources a low_confidence answer's
	// synthesis prompt carries (#226; llm.LowConfidenceMaxSources is the
	// default). The response still lists every source; the ones the cut kept
	// out carry no citation_index. A value at or above the query limit (at
	// most llm.MaxPromptSources) is no cut. 0 is refused (V62): a prompt
	// without a source is not "no cut", it is no answer.
	//
	// It sits beside the two thresholds because it is what follows from them:
	// a tenant whose good answers are spread over several records each partly
	// relevant scores them low_confidence, and today the only way out of the
	// two-source cut is to lower confident_threshold, i.e. to call weak
	// answers confident. tenant-overridable for the thresholds' reason — it
	// changes only how that tenant's OWN answers are synthesized, and the
	// prompt stays inside promptguard.BudgetSynthesis whatever the value.
	LowConfidenceMaxSources int `key:"query.low_confidence_max_sources" env:"CTX_LOW_CONFIDENCE_MAX_SOURCES" default:"2" mut:"hot" tenancy:"tenant-overridable"`
	// MaxSourceRunes is the per-source content cut of a synthesis prompt and
	// of the include_content snippet (#208; llm.MaxBlockChars is the default).
	// What a prompt with n sources applies is llm.SourceRuneCap: this value,
	// bounded by llm.SourceRunesShare / n — so a query with the default limit
	// of 5 can show the model up to 6000 runes of each source, while a query
	// at the 20-source clamp keeps 1500, and no prompt carries more source
	// text than the worst case the H12 budget gate already proves. V63 keeps
	// it in [llm.MaxBlockChars, llm.SourceRunesShare]: below, the head-heavy
	// formats sized against 1500 (derived/render.go, the distiller's block)
	// would lose their head; above, the value renders as configured and acts
	// as the share.
	//
	// tenant-overridable like the thresholds: it shapes only that tenant's OWN
	// prompts, and the prompt-size bound is the same one every tenant already
	// reaches with limit = 20 — a raised value moves no request past it.
	MaxSourceRunes int `key:"query.max_source_runes" env:"CTX_MAX_SOURCE_RUNES" default:"1500" mut:"hot" tenancy:"tenant-overridable"`
	// Translate switches the query path's detect+translate step (#210):
	// "auto" (llm.TranslateAuto, the default) translates a question
	// llm.NeedsTranslation matches into English before retrieval; "off"
	// (llm.TranslateOff) sends every question to the retrieval arms as
	// written, with no translate-role call. The empty value reads as auto;
	// anything else is refused after trim + lower-case (V65) — a tolerant
	// reading would be auto, so a typo of "off" would silently keep the step
	// the operator was switching off (the V20 reasoning).
	//
	// auto translates German and Swedish, Danish, Norwegian and Finnish
	// questions (whatever letters they are written with) and leaves English
	// ones with English function words as written (llm.NeedsTranslation says
	// what it reads and misses): right for an English corpus, no measurable
	// difference for a German one. For a corpus in
	// the users' own third language the English text works against the
	// full-text and title arms, and no detector fixes that — the step has to
	// go. Temporal normalisation is unaffected (it reads the original
	// question), and pinned_translation still applies.
	//
	// tenant-overridable with the thresholds: it changes only how that
	// tenant's OWN questions reach retrieval, and "off" removes a wire call
	// (the translation; the temporal fallback on the same role stays).
	Translate string `key:"query.translate" env:"CTX_QUERY_TRANSLATE" default:"auto" mut:"hot" tenancy:"tenant-overridable"`
	// EfSearch is the hnsw.ef_search of the semantic arm (issue #694): how
	// many candidates the HNSW graph search keeps while it looks for the
	// nearest vectors. rrf sets it for the transaction of the ctx_rrf
	// statement, so a request and a dream candidate search use it and the
	// pooled connection keeps the session's value.
	//
	// 0, the default, sets nothing: the value the connection has applies —
	// pgvector's own, or the one an operator gave the database or the role
	// (ALTER DATABASE … SET hnsw.ef_search). The depth a store needs is a
	// property of its vectors and its graph, so the key carries no number of
	// its own; docs/operations.md, "Check the search after the confirm", says
	// what to read before and after a change. V80 keeps a set value inside the
	// range pgvector takes.
	//
	// global-only, unlike the keys above and like guard.ef_search and
	// cluster.centroid_ef_search: it sets how much of the shared index one
	// search reads. parse:"strict" for guard.ef_search's reason: a value the
	// parser cannot read must not run as "not set".
	EfSearch int `key:"query.ef_search" env:"CTX_QUERY_EF_SEARCH" default:"0" mut:"hot" parse:"strict" tenancy:"global-only"`
}

// DigestConfig is the LINEAR topic map's remaining knob (plan-cluster-topicmap
// design/02 §4.6, wave W-E) — one key, and it exists to retire the artefact it
// governs.
//
// The map has one line per BLOCK: 80.103 characters for 1.215 blocks today,
// ~113 MB at the 10M target, built by materialising the whole corpus in memory
// inside a 512 MiB container. Its replacement (root_map.*) has one line per
// CLUSTER. The three modes are the migration path, not a preference:
//
//	full — today's behaviour, byte for byte. The shipped default: the switch is
//	       an operational step after the root map has proven itself live, never
//	       a side effect of a deploy.
//	stub — the linear map stops growing and becomes a ~300 B pointer to the root
//	       map. Consumers that look it up (by its title or its tags) still find
//	       something that tells them WHERE to look — the reason this is a stub
//	       and not an archival (E2-02/E9-02: the stub carries the transition).
//	off  — no digest write at all. The existing block stays exactly as it is.
//
// global-only: the digest is an offline background job over a shared pipeline
// (the config.go tenancy rule names scheduler cadences and offline jobs
// explicitly), and a per-tenant mode would make "is the linear map still being
// built" unanswerable for the operator who has to retire it.
type DigestConfig struct {
	Mode string `key:"digest.mode" env:"CTX_DIGEST_MODE" default:"full" mut:"hot" tenancy:"global-only"`
}

// SchedulerConfig is the background-pipeline scope surface.
// TODO(multi-tenant): home_scope/read_scopes are server-global today; in the
// multi-tenant line they become per-key/per-tenant resolution (F2 settings
// scope column + key home_scope), and this group degrades to defaults.
type SchedulerConfig struct {
	// TENANT-DECISION(scheduler-scope): read_scopes/home_scope are tenant-
	// overridable (§3.3-listed — they ARE the per-tenant scope-resolution keys).
	// CONSUMER OBLIGATION (04-W6/T38, NOT W2): the per-tenant background pipeline
	// MUST intersect a tenant's configured read_scopes with that tenant's actual
	// entitlements (ctx_auth own ∪ grants, _-filtered) before reading — a raw
	// config value is NOT grant-gated, so an unintersected consumer would be a
	// cross-tenant background leak. Alt: global-only (background stays server-
	// scoped); umentscheidbar because the per-tenant background consumer (T38) is
	// unbuilt. Pausable: no tenant rows + no per-tenant background path until W3/W4.
	ReadScopes []string `key:"scheduler.read_scopes" env:"CTX_READ_SCOPES" default:"private,shared,work" mut:"hot" tenancy:"tenant-overridable"`
	// HomeScope has no env knob in F1 (hardcoded "private" until now); the
	// key-keyed loader makes it settings-fillable from F2 without a special
	// path (env:"-" skips the env source, not the lookup).
	HomeScope string `key:"scheduler.home_scope" env:"-" default:"private" mut:"hot" tenancy:"tenant-overridable"`
	// LLMLogRetentionDays is the age after which the background janitor NULLs
	// the prompt/response BODIES in context_llm_log. The telemetry row
	// (pipeline/model/tokens/cost/block_ids/backend/trust) survives — the
	// egress audit stays lossless, only the plaintext shadow corpus is dropped
	// (Body-NULLing, NOT a chunk drop; masterplan E4). 0 disables retention:
	// bodies are kept forever (operator opt-in). The 90-day default ships safe.
	// global-only (design 03 §8-D5): the body-NULLing janitor runs process-global
	// over the one hypertable; per-tenant retention needs a scope-aware janitor
	// (telemetry achse, own wave). The operator owns the egress-audit policy.
	LLMLogRetentionDays int `key:"scheduler.llmlog_retention_days" env:"CTX_LLMLOG_RETENTION_DAYS" default:"90" mut:"hot" parse:"strict" tenancy:"global-only"`
	// WriteLogRetentionDays is the age after which the six-hour janitor
	// deletes rows of context_write_log, the audit of the guard batch, the
	// dream's link writes and resolves (store.EvictWriteLog, issue #277): in
	// batches over idx_write_log_created, rows past the horizon only. 0 keeps
	// every row forever, as before the key existed — an upgrade changes
	// nothing. A value from 1 to WriteLogRetentionFloorDays-1 is refused (V69):
	// the daily synthesis report reads the decisions of the 24 hours before
	// its run. With a horizon set, guard-stats' write_log_entries counts the
	// rows inside it, and a report backfill (?date=) of a day whose window
	// reaches past it is refused. global-only like its llmlog sibling: one
	// janitor over one process-wide table.
	WriteLogRetentionDays int `key:"scheduler.writelog_retention_days" env:"CTX_WRITELOG_RETENTION_DAYS" default:"0" mut:"hot" parse:"strict" tenancy:"global-only"`
	// BlockCountReconcileInterval is the cadence of the block-counter
	// reconcile (issue #266, store.ReconcileBlockCounts): every interval the
	// scheduler compares context_block_counts with a real count, scope by
	// scope, and corrects drift (logged per key). The triggers keep the
	// counters exact for every write they see; the pass exists for the writes
	// they cannot see (DISABLE TRIGGER, session_replication_role = replica).
	// One pass reads every block once, so the default is a daily pass; 0 = off
	// (the manage action stats-reconcile still runs on demand). global-only:
	// one process-wide pass over every tenant's scopes.
	BlockCountReconcileInterval time.Duration `key:"scheduler.block_count_reconcile_interval" env:"CTX_BLOCK_COUNT_RECONCILE_INTERVAL" default:"86400" mut:"hot" tenancy:"global-only"`
}

// EventsConfig is the status-collector / SSE timing surface (design 04 §3.6).
// Policy as data, same line gaming.active rides: a fronting-proxy change
// becomes a settings flip, not a rebuild. F4-W6 (the status collector) reads
// both keys today; F4-W7 (SSE) layers ping/cap keys on top of the same group.
type EventsConfig struct {
	// TickInterval is the collector base cadence: the cheap sources (health,
	// pool.Status, dream mode, gaming, llm-24h aggregate) refresh at most this
	// often, and GET /api/status serves the cache instead of rebuilding per
	// request — N pollers cost one refresh, not N.
	TickInterval time.Duration `key:"events.tick_interval" env:"CTX_EVENTS_TICK_INTERVAL" default:"5" mut:"hot" tenancy:"global-only"`
	// QueueStatsInterval decouples dream.QueueDepth — an O(n) full-scan CTE
	// over context_blocks with no covering index — from the base tick. The
	// queue forecast's smallest window is 1h, so 30s is fresh enough and the
	// scan never rides the 5s cadence. 1M+ follow-up (partial index /
	// maintained counters) is named in design 04 §3.6 / R12.
	QueueStatsInterval time.Duration `key:"events.queue_stats_interval" env:"CTX_EVENTS_QUEUE_STATS_INTERVAL" default:"30" mut:"hot" tenancy:"global-only"`
	// PingInterval is the SSE keepalive cadence (a ": ping" comment line). It
	// MUST stay below the fronting proxy's read timeout (nginx
	// proxy_read_timeout, currently 60s) — an idle stream between diffs is
	// dropped otherwise. Policy-as-data: a proxy retune is a settings flip, not
	// a rebuild; 25s leaves ~2 pings inside a 60s window. F4-W7 (GET
	// /api/events) only; the query heartbeat shares the same 25s rationale.
	PingInterval time.Duration `key:"events.ping_interval" env:"CTX_EVENTS_PING_INTERVAL" default:"25" mut:"hot" tenancy:"global-only"`
	// MaxConnections caps concurrent SSE streams; the admin-only endpoint
	// answers 429 above it and the client degrades to polling. The default is
	// sized for the 256M container — autonomous agents / friend-tenant panels
	// (O5) raise it via a settings flip, not a redeploy. parse:"strict": a
	// malformed cap is an operator typo worth a loud boot abort (same call as
	// llmlog.max_limit), not a silent fall-back that hides the intended ceiling.
	// max_connections is a per-tenant SSE stream cap (§3.3-listed) — tenant-
	// overridable, while the cadences above stay process-global (one collector,
	// one proxy-bound ping window).
	MaxConnections int `key:"events.max_connections" env:"CTX_EVENTS_MAX_CONNECTIONS" default:"8" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	// DBStatsInterval decouples the /api/status "db" section (Evokoa-Clean-
	// Room design/03 §4.7 — migrations/contract/extensions/relations/HNSW/
	// embed-backlog) from the base tick, the QueueStatsInterval pattern
	// applied to a second source: catalog/pg_stat reads are cheap but
	// pointless at the 5s cadence. 60s mirrors contract.recheck_interval's
	// own default — both cadences answer "how fresh does drift/ops
	// visibility over the SAME schema need to be". global-only: the db
	// section is server-wide schema/relation telemetry with no per-tenant
	// dimension (classification mirrors QueueStatsInterval, not
	// MaxConnections).
	DBStatsInterval time.Duration `key:"events.db_stats_interval" env:"CTX_EVENTS_DB_STATS_INTERVAL" default:"60" mut:"hot" tenancy:"global-only"`
	// LLMCallCoalesceThreshold is the per-tick llmlog row count above which the
	// stream's `llmcalls` frame degrades to a content-free {kind:'llmcalls-bulk',
	// count, cursor} refetch signal instead of carrying the rows — the exact
	// contract project.events.coalesce_threshold runs on the domain-event hub
	// (issues-bulk), so both SSE hubs share ONE coalescing doctrine. Below it the
	// rows ride the frame; the tick ALWAYS costs one frame per connection, never
	// one per row (the per-row fan-out overflowed a 16-deep mailbox above ~14
	// rows and dropped every open panel). global-only + strict for the same
	// reasons the sibling carries: a process-global fan-out knob, and a typo'd
	// threshold silently falling back to the default would hide the intended
	// degradation point. The cadences above stay non-strict (a stream cadence is
	// not a ceiling).
	LLMCallCoalesceThreshold int `key:"events.llmcall_coalesce_threshold" env:"CTX_EVENTS_LLMCALL_COALESCE_THRESHOLD" default:"20" mut:"hot" parse:"strict" tenancy:"global-only"`
}

// ProjectConfig is the workflow project surface (design/03 §4.4). The forge SYNC
// trigger and the SSE domain-event hub (W9) carry runtime knobs; the webhook
// rate/retention keys land with the W13 inbound surface.
type ProjectConfig struct {
	Sync    ProjectSyncConfig
	Events  ProjectEventsConfig
	Webhook ProjectWebhookConfig
}

// ProjectWebhookConfig governs the unauthenticated GitHub inbound surface (POST
// /webhooks/github/{project_id}, workflow W13, design/03 §3.4/§4.4/§5.3). W11
// deliberately did NOT create these keys (no webhook surface yet); they land with
// the inbound wave.
//
// RateLimit is counted PER PROJECT over a fixed 60-s window
// (context_webhook_events, idx_webhook_project_recent) and applies ONLY to
// signature-valid deliveries (§5.3 order Body-Cap → Lookup → HMAC → Rate-Limit →
// INSERT) — an unsigned flood never reaches the counter, so it cannot push GitHub
// into disabling the hook. An int ceiling like events.max_connections ⇒
// parse:"strict" (a typo'd cap silently defaulting would hide the intended
// Denial-of-Sync protection). tenant-overridable (a per-tenant repo-traffic
// profile), 120/min the GitHub-comfortable default.
//
// Retention is the age past which the scheduler Janitor arm evicts PROCESSED
// deliveries index-gestützt (idx_webhook_done); the queue is a through-buffer,
// not an archive (the block-write audit lives in context_write_log). Duration
// suffix h/d/w/m/y (Hours parser), 0 = keep forever (operator opt-out, same
// convention as scheduler.llmlog_retention_days / webchat.session_retention).
// global-only: the janitor is one process-wide sweep over the one queue table,
// like the llmlog body-NULLing janitor (design/03 §3.4/§8).
type ProjectWebhookConfig struct {
	RateLimit int   `key:"webhook.rate_limit" env:"CTX_WEBHOOK_RATE_LIMIT" default:"120" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	Retention Hours `key:"webhook.retention" env:"CTX_WEBHOOK_RETENTION" default:"14d" mut:"hot" tenancy:"global-only"`
}

// ProjectEventsConfig governs the GET /api/project/events SSE domain-event hub
// (workflow W9, design/03 §4.5/§6.2). MaxConnections is counted PER TENANT in
// projectHub.subscribe() (§4.4/§6.2) — deliberately NOT the server-global
// events.max_connections (/api/events, telemetry): a global 8-cap would push
// whole tenants into the expensive per-request auth poll path at target scale
// (§6.4). FlushInterval is the coalescing cadence: NOTIFY writes accumulate per
// project for one interval, then flush as ONE frame set — a 10k-import burst
// collapses to O(subs) frames per tick, not O(writes) (§6.2). CoalesceThreshold
// is the per-project-per-tick block count above which the frame degrades to a
// content-free {kind:'issues-bulk', count} refetch signal instead of an id list.
// PingInterval is the keepalive; it reuses the events.ping_interval rationale
// (below the fronting-proxy read timeout).
type ProjectEventsConfig struct {
	MaxConnections    int           `key:"project.events.max_connections" env:"CTX_PROJECT_EVENTS_MAX_CONNECTIONS" default:"16" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	FlushInterval     time.Duration `key:"project.events.flush_interval" env:"CTX_PROJECT_EVENTS_FLUSH_INTERVAL" default:"1" mut:"hot" tenancy:"global-only"`
	PingInterval      time.Duration `key:"project.events.ping_interval" env:"CTX_PROJECT_EVENTS_PING_INTERVAL" default:"25" mut:"hot" tenancy:"global-only"`
	CoalesceThreshold int           `key:"project.events.coalesce_threshold" env:"CTX_PROJECT_EVENTS_COALESCE_THRESHOLD" default:"20" mut:"hot" parse:"strict" tenancy:"global-only"`
}

// ProjectSyncConfig governs the manual forge-sync trigger (POST /api/project/{id}
// /sync, workflow W11). RateLimit is counted PER PROJECT over context_project_
// sync_runs (§4.4 — NOT per api_key_id like the I6 write throttle: N agent keys of
// one repo share the budget, so they cannot storm one GitHub token). MaxConcurrent
// is a PROCESS-global semaphore over the per-project run-state map — it can carry
// no tenant override (a process-wide slot count is not a per-tenant quantity), so
// it is global-only + restart (the semaphore is sized once at boot).
type ProjectSyncConfig struct {
	RateLimit     int `key:"project.sync.rate_limit" env:"CTX_PROJECT_SYNC_RATE_LIMIT" default:"6" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	MaxConcurrent int `key:"project.sync.max_concurrent" env:"CTX_PROJECT_SYNC_MAX_CONCURRENT" default:"3" mut:"restart" parse:"strict" tenancy:"global-only"`
	// RunTimeout is the deadline of one sync run (issue #474): a forge that
	// answers each page slowly gives the slot back after it, and the next run
	// goes on from the saved cursor. The default (4 h) leaves each page of the
	// two pull legs' 1000-page bound 7.2 s. Process-global like the slot it
	// bounds, read at boot.
	RunTimeout time.Duration `key:"project.sync.run_timeout" env:"CTX_PROJECT_SYNC_RUN_TIMEOUT" default:"14400" mut:"restart" tenancy:"global-only"`
}

// LLMLogConfig is the telemetry read surface. The retention knob (body-NULLing
// after N days) lives under scheduler.* because it is a janitor job; this is
// the per-request read cap for GET /api/llmlog.
type LLMLogConfig struct {
	// MaxLimit caps GET /api/llmlog?limit=. The endpoint is admin-only and
	// rides the created_at DESC hypertable path; 200 keeps one page bounded
	// without a full chunk walk.
	// Server read-endpoint cap (bounds one /api/llmlog page over the hypertable)
	// — global-only by fail-closed default; not a per-tenant tuning surface.
	MaxLimit int `key:"llmlog.max_limit" env:"CTX_LLMLOG_MAX_LIMIT" default:"200" mut:"hot" parse:"strict" tenancy:"global-only"`
}

// AuditConfig is the audit read surface (GET /api/audit, design/06 §4.10).
type AuditConfig struct {
	// MaxLimit caps GET /api/audit?limit= — and is the page size when the
	// parameter is absent. 200 is the endpoint contract of design/06 §4.10;
	// the cap bounds one page, not the index walk behind it (a tenant-admin
	// read filters metadata.tenant_id along the entity's created_at range).
	// Server read-endpoint cap like llmlog.max_limit: global-only, strict (a
	// typo'd cap aborts boot instead of silently falling back).
	MaxLimit int `key:"audit.max_limit" env:"CTX_AUDIT_MAX_LIMIT" default:"200" mut:"hot" parse:"strict" tenancy:"global-only"`
}

// WebChatConfig is the F6 web-chat harness surface (design 06 §3.2). All knobs
// are hot — a turn reads a fresh config snapshot at start, so a settings flip
// hits the next turn, not the running one. The integer BUDGETS stay non-strict
// (a bad value falls back to the default, and the engine's withDefaults() is a
// second net) — only ConcurrentTurns is parse:"strict": it is a per-tenant
// fairness ceiling like events.max_connections, and a typo'd cap that silently
// fell back to the default would hide the intended limit on the single
// llama.cpp slot (R1).
type WebChatConfig struct {
	// Enabled gates POST /api/chat/stream + the session routes; off ⇒ 404 (the
	// SPA route reads the /health feature bit and hides itself).
	Enabled bool `key:"webchat.enabled" env:"CTX_WEBCHAT_ENABLED" default:"true" mut:"hot" tenancy:"tenant-overridable"`
	// MaxIterations caps the tool loop per turn; one closing call WITHOUT tools
	// follows the cap (E4 — never tool_choice:none).
	MaxIterations int `key:"webchat.max_iterations" env:"CTX_WEBCHAT_MAX_ITERATIONS" default:"6" mut:"hot" tenancy:"tenant-overridable"`
	// MaxTokens clamps max_tokens per model call (a request may ask less, never
	// more); the per-backend limits.chat_max_tokens clamp applies on top (CPU 512).
	MaxTokens int `key:"webchat.max_tokens" env:"CTX_WEBCHAT_MAX_TOKENS" default:"2048" mut:"hot" tenancy:"tenant-overridable"`
	// CompletionBudget caps Σ completion_tokens across all iterations of one turn.
	CompletionBudget int `key:"webchat.completion_budget" env:"CTX_WEBCHAT_COMPLETION_BUDGET" default:"8192" mut:"hot" tenancy:"tenant-overridable"`
	// ToolResultMaxChars truncates one tool result (ctx_get pages the rest via
	// the offset marker so a >window block stays fully readable).
	ToolResultMaxChars int `key:"webchat.tool_result_max_chars" env:"CTX_WEBCHAT_TOOL_RESULT_MAX_CHARS" default:"8000" mut:"hot" tenancy:"tenant-overridable"`
	// HistoryBudgetChars bounds the session history fed into the prompt (~15k
	// tokens); older tool results condense, then oldest messages drop (§3.6).
	HistoryBudgetChars int `key:"webchat.history_budget_chars" env:"CTX_WEBCHAT_HISTORY_BUDGET_CHARS" default:"60000" mut:"hot" tenancy:"tenant-overridable"`
	// LLMTimeout bounds one model call (bare seconds; CPU-fallback worst case is
	// why it is large — the per-backend MaxTokens clamp keeps that bounded).
	LLMTimeout time.Duration `key:"webchat.llm_timeout" env:"CTX_WEBCHAT_LLM_TIMEOUT" default:"900" mut:"hot" tenancy:"tenant-overridable"`
	// ConcurrentTurns caps simultaneously running turns per home_scope (the
	// in-memory semaphore §3.3); above it the handler answers 429 before stream
	// start. Bounds the turn FREQUENCY per tenant, not just one turn's budget (R1).
	ConcurrentTurns int `key:"webchat.concurrent_turns" env:"CTX_WEBCHAT_CONCURRENT_TURNS" default:"1" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	// SessionRetention enables the retention janitor: sessions whose updated_at
	// is older than this are deleted (messages cascade). 0 = off (kept forever,
	// the shipped default). Duration suffix h/d/w/m/y (Hours parser, since v2.6.0).
	SessionRetention Hours `key:"webchat.session_retention" env:"CTX_WEBCHAT_SESSION_RETENTION" default:"0" mut:"hot" tenancy:"tenant-overridable"`
}

// WritesConfig governs the F6-C6 write-confirmation staging store
// (context_pending_writes, migration 089): LLM-path writes (MCP/Chat) are
// staged and only a hash-selected confirm executes them; REST/CLI stay direct.
// TWO DECOUPLED knobs (masterplan D-E3 — the coupled draft was a double-break,
// D2-C1: expiry=eviction meant ttl=0 rejected every confirm AND grew unbounded).
type WritesConfig struct {
	// ConfirmTTL is the expiry clock: a staged write must be confirmed within
	// this window (bare seconds; default 600 = 10min — long enough for human
	// confirm latency). 0 = staged writes never expire (0-is-off convention),
	// which is NOT feature-death: expiry and eviction are separate knobs.
	// global-only: the D-W3 ticker is one process-wide sweep.
	ConfirmTTL time.Duration `key:"writes.confirm_ttl" env:"CTX_WRITES_CONFIRM_TTL" default:"600" mut:"hot" tenancy:"global-only"`
	// ConfirmRetention is the eviction window: the D-W3 ticker chunk-drops
	// hypertable chunks whose rows (created_at) are older than this — consumed
	// history and never-confirmed stages alike (D2-M3). 0 = keep forever
	// (operator opt-out, same convention as llmlog/webchat/webhook retention).
	// Duration suffix h/d/w/m/y (Hours parser); keep well above confirm_ttl.
	ConfirmRetention Hours `key:"writes.confirm_retention" env:"CTX_WRITES_CONFIRM_RETENTION" default:"24h" mut:"hot" tenancy:"global-only"`
	// BatchMaxItems caps one all-or-none block batch (MCP store_batch, REST
	// POST /api/store/batch, issue #211). The batch is ONE transaction that
	// holds the supersedes lock of every scope it writes and a row lock per
	// existing block until it commits, so the cap bounds how long a batch
	// keeps dream batches, archives, scope moves, declarations and other
	// batches of those scopes waiting. 0 switches batches off (every batch is
	// refused by name); the 1 MB body cap of both routes bounds the bytes.
	// global-only: the lock time is spent in the shared database. At most
	// WritesBatchMaxItemsCeiling (V67, issue #483): the batch's afterwork
	// runs under one follow-up bound.
	BatchMaxItems int `key:"writes.batch_max_items" env:"CTX_WRITES_BATCH_MAX_ITEMS" default:"100" mut:"hot" parse:"strict" tenancy:"global-only"`
	// BlockTagsMaxBytes and BlockMetadataMaxBytes bound what one block may
	// hold in its tags and its metadata (issue #569, store.BlockBounds), in
	// bytes of the JSON text PostgreSQL stores for them; a request's write that
	// would leave a block with more, and with more than it held, is refused
	// (size_cap), and the forge's pull cuts what it takes from the forge at the
	// metadata's (store.CapForgeMeta). 0 = no bound.
	// global-only: every reader of the block pays for it, in the database and
	// in the answer, whoever wrote it.
	//
	// The defaults are what the rest of ctx carries, not a taste of how much
	// is enough:
	//
	//   - metadata: 1 MiB, the body cap of the JSON write routes
	//     (DefaultMaxBodySize, cmd/ctxd). What merges pile up beyond it is a
	//     document no request to them could send back whole (get, edit,
	//     update).
	//   - tags: 32 KiB. Every compact search row carries its tags whole, and the
	//     ctx CLI reads an answer up to 10 MiB (internal/cli maxResponseSize)
	//     and cuts the rest: 32 KiB is the largest binary size at which a page
	//     of store.SearchMaxLimit compact rows still fits when every byte of
	//     them takes the six of a JSON escape.
	//
	// Both derivations are tests: TestBlockMetadataDefaultIsTheRequestCap
	// and TestBlockBoundDefaultsFitTheCLI (cmd/ctxd).
	BlockTagsMaxBytes     int `key:"writes.block_tags_max_bytes" env:"CTX_WRITES_BLOCK_TAGS_MAX_BYTES" default:"32768" mut:"hot" parse:"strict" tenancy:"global-only"`
	BlockMetadataMaxBytes int `key:"writes.block_metadata_max_bytes" env:"CTX_WRITES_BLOCK_METADATA_MAX_BYTES" default:"1048576" mut:"hot" parse:"strict" tenancy:"global-only"`
}

// ScopeFloor maps a scope to its minimum effective sensitivity (F3 §2.3d).
// The floor only RAISES — effective = max(block.sensitivity, floor[scope]) —
// so friend-tenant and future workflow/issue scopes are blanket-protectable
// without block mutation. Loader builds a fresh map per generation; consumers
// are read-only (immutability convention above).
type ScopeFloor map[string]backends.Sensitivity

// Apply returns the floor-adjusted sensitivity for a block of the given
// scope. No floor entry = unchanged; an entry can only RAISE (monotone —
// MaxSensitivity never lowers).
func (f ScopeFloor) Apply(s backends.Sensitivity, scope string) backends.Sensitivity {
	if min, ok := f[scope]; ok {
		return backends.MaxSensitivity(s, min)
	}
	return s
}

// RoleList is the registry list of pool roles (parser parseRoleListValue,
// wire type "roles"): comma-separated in env and settings, and — unlike the
// scopes list ([]string), which refuses an empty value and falls back to its
// default — the empty list is a value, so a key can default to empty and a
// settings write can put it back to empty. Loader builds a fresh slice per
// generation; consumers are read-only (immutability convention above).
type RoleList []string

// PoolConfig holds the per-tenant POOL policy: the F3 trust-gating surface it
// was born as, plus the blob write budget B2 added to it (settings-only, no env
// source — these keys are born in F2, not migrated from env vars).
// The sensitivity keys are guard:"sensitivity-downgrade": LOWERING them, the
// removal of a row included, needs a confirm flag in the settings write (one
// wrong F4 dropdown / CLI typo on 'public' would silently mark ALL new
// unclassified blocks external-eligible until the first failover — F3 §3.5; a
// scope left out of the floor does the same to the blocks there).
type PoolConfig struct {
	// Per-tenant trust policy (§3.3-listed): a tenant sets its own default
	// sensitivities and per-scope floor — affects only its own blocks' egress
	// eligibility. The floor only RAISES (ScopeFloor.Apply is monotone) and all
	// four sensitivity keys are guard:"sensitivity-downgrade" (lowering needs a
	// confirm flag), so per-tenant override stays fail-closed within the tenant.
	//
	// The four sensitivity keys are merge:"max" (issue #750, the owner's
	// decision of 2026-12-19: _global is a compliance bound, no backend of a
	// lower classification than the operator's value is used): a tenant row
	// raises the _global value — the operator's row, else the default — and
	// cannot lower it. A row on one of them that does not take effect, or a
	// start that did not read the rows, leaves the generation's value unknown:
	// Build sets a scalar one to credentials (fail-closed, nothing below any
	// level an operator can set) and records it (RowRefused); the floor
	// readers send nothing on it (settings.RefusedRow).
	DefaultQuerySensitivity backends.Sensitivity `key:"pool.default_query_sensitivity" env:"-" default:"personal" mut:"hot" guard:"sensitivity-downgrade" merge:"max" tenancy:"tenant-overridable"`
	DefaultBlockSensitivity backends.Sensitivity `key:"pool.default_block_sensitivity" env:"-" default:"credentials" mut:"hot" guard:"sensitivity-downgrade" merge:"max" tenancy:"tenant-overridable"`
	// ScopeSensitivityFloor is merge:"max" (issue #750, the owner's decision
	// of 2026-12-19): a tenant generation's floor is, per scope, the higher
	// of the _global row's and the tenant row's level. A tenant raises the
	// operator's floor for a scope, it cannot lower it or drop it by leaving
	// the scope out of its map. The guard compares per scope: a write that
	// lowers one scope or leaves one out is a lowering, whatever it raises.
	ScopeSensitivityFloor ScopeFloor `key:"pool.scope_sensitivity_floor" env:"-" default:"{}" mut:"hot" guard:"sensitivity-downgrade" merge:"max" tenancy:"tenant-overridable"`
	// LLMAuditMinSensitivity is the floor of the G41 audit verdict (design 04
	// §4.5-c): the LLM classification may go HIGHER than this value, never
	// lower. Composed with backends.MaxSensitivity, which is monotone — the
	// same shape ScopeFloor.Apply already uses one line up.
	//
	// DEFENSE IN DEPTH: at the default this key closes NO reachable path.
	// auditOneBlock can only produce credentials, personal or internal
	// (internal/events/audit.go — public stays a manual decision by
	// construction), so 'internal' is exactly today's code floor, written down
	// as policy instead of living implicitly in a control flow. It starts
	// biting the day the verdict set is ever extended — or the day a tenant
	// raises it to 'personal' to keep its corpus off no-credentials backends.
	//
	// tenant-overridable like its pool siblings, and for the same reason: a
	// tenant may only make ITSELF stricter. That promise is only true if the
	// read point is the per-tenant snapshot the audit batch already takes
	// (internal/events/audit.go auditTenantScope) — reading the process-wide
	// base generation would silently serve the _global value. merge:"max"
	// (issue #750): the _global value is the tenant's lower bound.
	LLMAuditMinSensitivity backends.Sensitivity `key:"pool.llm_audit_min_sensitivity" env:"-" default:"internal" mut:"hot" guard:"sensitivity-downgrade" merge:"max" tenancy:"tenant-overridable"`
	// BlobRateLimitWrite caps /api/blob/store per api key and 60-second window
	// (B2/E1-A). It counts its OWN action (store.ActionBlobWrite), NOT the
	// block-write action query.rate_limit_write gates: a 50 MB binary upload and
	// a text block are different costs on different paths, and coupling them
	// meant a key at its block limit could not store a blob while blob writes
	// paid nothing back — a budget that only ever bit from the outside.
	//
	// This key does NOT follow the 0-is-off convention of its rate-limit
	// siblings: 0/unset falls back to the VALUE of query.rate_limit_write, so an
	// operator who only ever tuned the block limit keeps a bounded blob surface
	// instead of silently unlimited uploads. Off needs BOTH at 0 — deliberate,
	// because this is the surface where "unlimited" costs disk, not rows.
	// Settings-only like its PoolConfig siblings; tenant-overridable like the
	// block limit it falls back to.
	BlobRateLimitWrite int `key:"pool.blob_rate_limit_write" env:"-" default:"10" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	// BlobStageMaxBytes caps the DECODED payload one confirm_writes key may
	// have STAGED on the MCP blob_store tool (W02-8/N-28). It exists because
	// the staged path holds the authoritative payload SERVER-SIDE, in
	// context_pending_writes, until the write is confirmed or its TTL
	// (writes.confirm_ttl) runs out — a 50 MB upload, the blob surface's own
	// ceiling, would sit in a JSONB column for that whole window, and a key
	// that never confirms could park one per distinct payload.
	//
	// A payload above the cap is REFUSED with a named reason. It is
	// deliberately NOT written directly instead: the flag's whole point is
	// that this principal's writes go through a confirmation, and a size that
	// quietly restores the direct path would be a bypass of exactly the gate
	// the operator switched on.
	//
	// 0 does NOT mean "unlimited" here — it disables blob STAGING entirely, so
	// a confirm_writes key cannot store blobs at all. That is the fail-closed
	// reading of the value, and it is the one an operator can act on: the
	// alternative (0 = no cap) would turn the key that bounds a server-held
	// buffer into the switch that unbounds it. The rate-limit siblings' 0-is-
	// off convention does not carry — it governs a counter, not a buffer.
	//
	// Because 0 already carries that meaning, a NEGATIVE value has no reading
	// left at all: it would render as a configured byte count while the runtime
	// read it as the switch. It is refused (boot abort / 422) by V35, the
	// generic sign walk over every int key in validate.go — this key had its
	// own check (V9d, wave W02-8) until that walk absorbed it.
	//
	// Default 1 MiB: it holds the ~180 kB of one externalized tool-payload
	// batch with room to spare, and 1 MiB of base64 in a JSONB column is a
	// bounded cost per staged write. Settings-only and tenant-overridable like
	// its PoolConfig siblings.
	BlobStageMaxBytes int `key:"pool.blob_stage_max_bytes" env:"-" default:"1048576" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	// CapabilityProbeInterval is the cadence of the backend capability probe
	// (FOLGE-Z Z1, backends.Pool.RunCapabilityProbe): every interval each
	// enabled pool row's engine is asked what it can do (today: vision —
	// SGLang /get_model_info, llama.cpp /props, the OpenRouter model list),
	// besides one round at boot and one after every pool reload. The
	// interval is read per wait (hot). Global-only: the pool is one
	// process-wide good. V59 refuses 0 (the next round would start without a
	// pause); V17 refuses a negative value.
	CapabilityProbeInterval time.Duration `key:"pool.capability_probe_interval" env:"CTX_POOL_CAPABILITY_PROBE_INTERVAL" default:"600" mut:"hot" tenancy:"global-only"`
	// BlobScanMaxBytes caps how much of a DECODED blob payload the credentials
	// detector reads on the shared blob write core (W02-9/BP-8). The block path
	// needs no such key — a block is capped at 50 KB, so its scan is free; a
	// blob is capped at 50 MB, and the detector is regex work over every byte
	// of it on a synchronous write path.
	//
	// A payload above the cap is STORED, with metadata.sensitivity='unscanned'.
	// That is deliberately not fail-closed, and it is the same decision the
	// non-UTF-8 case makes: the live corpus is binary uploads and the 61 blobs
	// that predate any Go write path, and refusing them — or calling them
	// credentials — would turn a scanner into an outage. The unscanned state is
	// WRITTEN rather than left implicit, so the limit is a visible property of
	// the row instead of something a reader has to infer from a missing field.
	//
	// 0 means the scan is OFF: every payload is stored 'unscanned'. Unlike
	// pool.blob_stage_max_bytes, where 0 is the fail-closed reading (no
	// staging), 0 here can only ever mean "do not look" — there is no payload
	// size at which "scan nothing" protects anything. Negative is range garbage
	// in the only direction that matters (it would read as a configured byte
	// count while the runtime treated it as off), so it is a boot abort / 422 —
	// filed by V35, the generic sign walk in validate.go, which absorbed this
	// key's own check (V9e, wave W02-9).
	//
	// Default 16 MiB: it covers every payload this surface is built for by
	// three orders of magnitude (an externalized tool-payload batch is ~180 kB)
	// while keeping the worst case a bounded fraction of the 50 MB ceiling.
	// Settings-only and tenant-overridable like its PoolConfig siblings.
	BlobScanMaxBytes int `key:"pool.blob_scan_max_bytes" env:"-" default:"16777216" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	// ExternalNumCtxFallback is the operator-declared context window, in
	// TOKENS, for chain members whose row declares none (context_backends
	// .num_ctx IS NULL — H12 / decision E10). It is the ONLY way a synthesis
	// prompt may be built for such a chain; without it the budget pass
	// refuses (promptguard.ErrUndeclaredWindow). For every other pipeline it
	// is the window such a row counts with (promptguard.WindowBudget, #745);
	// without it nothing says what the row cannot hold, and the pipeline's
	// ceiling stands.
	//
	// Default 0 = UNSET = no fallback = refuse. Conservative on purpose: the
	// alternative — a compiled-in rate value — is not a conservative guess but
	// a wrong one. For the live openrouter row the routed model's per-provider
	// windows span 32 768 to 262 144, and the model-level context_length is the
	// MAXIMUM over providers, not the minimum; sizing a prompt against it
	// overflows on every provider below the top. An operator who knows which
	// floor their routing actually guarantees can declare it here (or, better,
	// put num_ctx on the row itself, which is per-backend rather than global).
	//
	// A NEGATIVE value is refused (boot abort / 422) by V35, the generic sign
	// walk over every int key in validate.go, which absorbed this key's own
	// check (V9b, H12). The reason is the consumer's reading: ChainRuneBudget
	// treats <= 0 as "unset" and refuses, so a negative would silently mean
	// "no fallback" while the settings surface rendered it as a declared window.
	//
	// tenant-overridable like its pool siblings and for the same reason: the
	// value only ever bounds the tenant's OWN prompts, and a tenant on a
	// stricter provider tier must be able to declare its own floor.
	ExternalNumCtxFallback int `key:"pool.external_num_ctx_fallback" env:"-" default:"0" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	// OpenRouterWindowTTL is the cache lifetime, in SECONDS, of the
	// per-provider endpoint discovery behind AUTO context windows (E10-W2):
	// an openrouter-class row with num_ctx NULL asks
	// GET {base_url}/v1/models/{model}/endpoints which providers serve the
	// routed model and how large their windows are, plans against the best of
	// them, and constrains each request to the providers that can hold it.
	//
	// Default 3600 s: the provider mix of a model changes on the order of
	// days, and the cost of being an hour behind is bounded on both sides —
	// a provider that vanished is caught by ordinary failover, a provider that
	// appeared merely goes unused until the refresh. Refreshes are
	// stale-while-error (a transient API failure keeps the last known mix
	// serving, up to a hard 24 h age limit inside the cache).
	//
	// 0 = OFF, following the 0-is-off convention of its rate-limit siblings:
	// discovery stops, and a NULL window falls back to
	// pool.external_num_ctx_fallback — or refuses, which is the H12 floor this
	// key can raise but never lower. Since <= 0 already reads as "discovery
	// off", a NEGATIVE value would mean off while presenting as a configured
	// TTL; it is refused (boot abort / 422) by V35, the generic sign walk in
	// validate.go, which absorbed this key's own check (V9c, wave E10-W2).
	//
	// tenant-overridable like its pool siblings: the value only affects how
	// often the tenant's OWN requests re-read a public metadata route.
	OpenRouterWindowTTL int `key:"pool.openrouter_window_ttl" env:"-" default:"3600" mut:"hot" parse:"strict" tenancy:"tenant-overridable"`
	// The legacy gaming.active / gaming.disabled_backends settings keys were
	// retired in Web-UX U01-W5 (AM-7 cutover): chain-time exclusion is now the
	// eject disable-profile (092), read live from the pool snapshot. Any leftover
	// gaming.* rows in context_settings are inert — admitOverride drops them as
	// unknown keys (build.go), so no delete-migration is needed.
	//
	// The 29 backend tuple keys retired in β3–β8 went the OTHER way, deliberately
	// (E4, design/01 §8): a delete migration removes their rows in every scope
	// and an `unset` audit row records each removal. The precedent above does not
	// carry, and the difference is the reason: gaming.* were two non-sensitive
	// global-only booleans with no env var, no documented deployment surface and
	// no foreign users. The tuple keys were the historically primary
	// configuration surface — six of them secret_ref-capable and
	// tenant-overridable, all of them printed in .env.example and compose. A left
	// row there is not just noise: an inert *.api_key row's secret_ref stops
	// counting as a reference (handler/sealbox.go referencedBy reads the
	// registry's sensitive set), so the secret it points at loses its delete
	// guard while the row remains invisible to every list and UI.
}

// StricterWriteLimit is the stricter of two values of query.rate_limit_write:
// the lower one, where 0 is no limit and so the laxest.
func StricterWriteLimit(a, b int) int {
	if a == 0 || (b != 0 && b < a) {
		return b
	}
	return a
}

// TenantConfig holds the per-tenant POLICY switches. Two shapes live here and
// the tenancy tag is what separates them — read it before adding a key:
//
//   - The two allow_* GRANTS widen what a tenant may reach OUTSIDE itself
//     (a shared _global secret, a foreign tenant's reader). Only the OPERATOR
//     may set those, hence global-only: a tenant-scope row is dropped by the
//     toOverrides gate, so a tenant cannot self-grant. Their value lives in the
//     tenant's OWN context_settings scope and is read DIRECTLY at that scope
//     (store.TenantAllowsSharedSecrets), NOT through this snapshot field — the
//     snapshot value is server-global by the global-only classification and is
//     not the per-tenant truth. The field exists so the key is a known registry
//     entry (write-gate + GET visibility), not as a consumed snapshot value.
//   - Devmode grants a tenant nothing outside itself — only a fuller view of
//     its own data — and is therefore tenant-overridable and read as a normal
//     snapshot value. See its own comment.
type TenantConfig struct {
	// AllowSharedSecrets opts a tenant INTO the shared _global secret fallback
	// (design 03 §4.3/D2): false (default = STRICT isolation) resolves a tenant
	// secret_ref ONLY at the tenant scope; true lets tenantSecretResolver fall
	// back to a shared _global provider key. global-only so a tenant-admin cannot
	// self-grant it; the operator seeds the per-tenant row out of band, and the
	// resolver / checkSecretRef read it at the tenant scope.
	// TENANT-DECISION(allow-shared-secrets): default false (strikte Isolation) —
	// Alt default true / getrennte Flags, umentscheidbar weil additiver Settings-Gate.
	AllowSharedSecrets bool `key:"tenant.allow_shared_secrets" env:"-" default:"false" mut:"hot" tenancy:"global-only"`

	// AllowCrossTenantBlockGrant opts a tenant INTO making block-level read grants
	// to a FOREIGN tenant (design/07 §5.2): false (default = strict isolation)
	// allows only INTRA-tenant block grants (department→department, the Enterprise
	// use-case); true lets an owner-tenant admin share a SINGLE block across the
	// tenant boundary. global-only so a tenant-admin cannot self-grant it; the
	// value is read DIRECTLY at the tenant scope
	// (store.TenantAllowsCrossTenantBlockGrant), NOT through this snapshot field —
	// the field exists only so the key is a known registry entry (write-gate + GET
	// visibility), exactly like AllowSharedSecrets.
	// TENANT-DECISION(allow-cross-tenant-block-grant): default false (opt-in), analog
	// E5 — Alt default true, umentscheidbar weil additiver Settings-Gate.
	AllowCrossTenantBlockGrant bool `key:"tenant.allow_cross_tenant_block_grant" env:"-" default:"false" mut:"hot" tenancy:"global-only"`

	// Devmode is the tenant's DEVELOPER-TRANSPARENCY umbrella (C6-C): the one
	// switch a tenant working ON ctx flips to see its own machinery instead of
	// the production-hardened summary of it. It is an umbrella by intent, not
	// by accident — every consumer of it is listed HERE and in
	// docs/operations.md, so it never decays into a private second switch per
	// surface.
	//
	// Consumers (exactly one today):
	//   - llmlog body sealing (E4/8b). Off: a credentials-class LLM call keeps
	//     its telemetry + block_ids but its prompt/reply bodies are dropped at
	//     WRITE time (llmlog.Entry.Slimmed) — no plaintext shadow corpus of the
	//     hottest tier. On: this tenant's credentials-class calls are stored
	//     with bodies and GET /api/llmlog/{id} renders them (body_state
	//     "present" with a credentials-class warning, never a silent unseal).
	//
	// WHICH WRITE SITES A TENANT-SCOPED OVERRIDE REACHES (review C6-C, F1/F2):
	// the interactive query path resolves the caller's tenant (SnapshotForRequest)
	// and follows the override. The five dream stages resolve the scope they run
	// under (SnapshotForTenant), and for the DEFAULT tenant that scope is
	// `_global` (events/scheduler.go backgroundScope) — a scope the overlay
	// skips by design (store.go, `_`-prefix). So on the default tenant only a
	// `_global` setting reaches the dream write sites; a named tenant's dream
	// stages follow that tenant's override. Independently of sealing, dream rows
	// carry no api_key_id and are therefore visible to the server-admin only —
	// devmode changes what is STORED for them, not who may read them.
	//
	// tenant-overridable, and that class is the whole design. Devmode widens
	// NOTHING outside the tenant: the llmlog read gate is api_key_id-based
	// (handler/llmlog.go) and this key appears nowhere in that query, so a
	// tenant switching it on gains its own bodies and cannot reach a
	// neighbour's row. It is also the only class that WORKS — a global-only key
	// has its tenant-scope row dropped before config.Build, so it could never
	// carry a per-tenant answer, and a server-admin PUT lands at _global
	// (handler.mutationScope) for every tenant at once.
	//
	// Setting it at _global is allowed and means exactly what it says: the
	// OPERATOR decided against E4 for EVERY tenant on this server, present and
	// future. That is a deliberate, audited settings write (context_settings
	// _global + the audit trigger), which is also why the key carries NO env
	// var: an env would let the privacy default fall by a compose edit that
	// leaves no trace in the audit trail.
	//
	// The switch is not retroactive in either direction. Turning it on creates
	// no bodies for calls that already happened (their columns are empty
	// strings and stay that way); turning it off removes none — the bodies
	// already written live out their scheduler.llmlog_retention_days like every
	// other body and are then NULLed by llmlog.EvictBodies. Retention is
	// untouched by this key.
	Devmode bool `key:"tenant.devmode" env:"-" default:"false" mut:"hot" tenancy:"tenant-overridable"`
}

// DispatchConfig is the internal/dispatch admission-layer surface (Vorhaben
// E, MW1 — design/01 §3.1 + design/03 §3.1). All keys are hot and
// global-only: the dispatcher arbitrates the process-shared physical
// backend targets (classification rule above). The capacity caps are
// parse:"strict" like their siblings (webchat.concurrent_turns,
// events.max_connections) — a typo'd cap silently falling back to the
// default would hide the intended ceiling on the shared llama.cpp backend.
// The per-TARGET policy (slots, preempt_background, herald_scope and the
// external opt-in internal_reserved_slots / external_offer /
// external_max_inflight) lives in context_backends.limits, not here
// (mechanism=code, policy=data). The
// settings reload owner maps this struct onto dispatch.Settings.
type DispatchConfig struct {
	// Enabled is the emergency stop, NOT a feature flag (E-U3): false
	// degrades every in-house Acquire (interactive, background) to a
	// pass-through = exactly today's behavior; the external class is
	// refused instead (ErrExternalNotOffered, never a pass-through). The
	// code waves are behavior-neutral through policy emptiness anyway;
	// a default-off switch would be a second activation truth (B7 analog).
	// Deliberately non-strict: the exact-match bool parser cannot malform,
	// so a strict tag would be an unreachable classification (see
	// TestRegistryStrictSet's contract).
	Enabled bool `key:"dispatch.enabled" env:"CTX_DISPATCH_ENABLED" default:"true" mut:"hot" tenancy:"global-only"`
	// BackgroundQueueMax caps waiting background acquires per target; above
	// it Acquire fails fast with ErrQueueFull and the arm retries on its own
	// cadence (terminal defer — the W49c back-off keeps its authority).
	BackgroundQueueMax int `key:"dispatch.background_queue_max" env:"CTX_DISPATCH_BACKGROUND_QUEUE_MAX" default:"32" mut:"hot" parse:"strict" tenancy:"global-only"`
	// InteractiveQueuePerPrincipal is the B9/E-U6 tag-1 brake: waiting
	// interactive acquires per ApiKeyID per target; 0 = off.
	InteractiveQueuePerPrincipal int `key:"dispatch.interactive_queue_per_principal" env:"CTX_DISPATCH_INTERACTIVE_QUEUE_PER_PRINCIPAL" default:"8" mut:"hot" parse:"strict" tenancy:"global-only"`
	// InteractiveQueuePerTenant closes the key-mint factorization (C8): N
	// self-minted keys of ONE tenant cannot multiply the principal cap; 0 = off.
	InteractiveQueuePerTenant int `key:"dispatch.interactive_queue_per_tenant" env:"CTX_DISPATCH_INTERACTIVE_QUEUE_PER_TENANT" default:"16" mut:"hot" parse:"strict" tenancy:"global-only"`
	// InteractiveQueueMax is the aggregate load-shed per target: an early
	// 429 beats an unservable wait slot (design/03 §4.5.4); 0 = off.
	InteractiveQueueMax int `key:"dispatch.interactive_queue_max" env:"CTX_DISPATCH_INTERACTIVE_QUEUE_MAX" default:"64" mut:"hot" parse:"strict" tenancy:"global-only"`
	// LeaseReapGrace (bare seconds) is the slack AFTER the reap reference
	// before the reaper force-releases a never-released lease (B1).
	LeaseReapGrace time.Duration `key:"dispatch.lease_reap_grace" env:"CTX_DISPATCH_LEASE_REAP_GRACE" default:"30" mut:"hot" parse:"strict" tenancy:"global-only"`
	// LeaseMaxAge (bare seconds) is the reap fallback for leases without a
	// deadline hint AND without a ctx deadline (the embed wire path since
	// wave 49). Default == the longest legitimate hold (webchat stream
	// timeout below).
	LeaseMaxAge time.Duration `key:"dispatch.lease_max_age" env:"CTX_DISPATCH_LEASE_MAX_AGE" default:"900" mut:"hot" parse:"strict" tenancy:"global-only"`
	// PreemptReleaseTimeout (bare seconds) is the preempt watchdog (MW18,
	// E-P2): a background victim canceled in favor of interactive demand
	// whose release stays out past this fence is force-released — the third
	// legitimate release path (slog-ERROR + divergence counter). It guards
	// the CLIENT half of the abort latency (cancel → wire return, purely
	// Go-side, healthy in milliseconds); 2 s is a ≥3-orders-of-magnitude
	// safety factor, calibrated against preempt_release_ms_max after MW20.
	PreemptReleaseTimeout time.Duration `key:"dispatch.preempt_release_timeout" env:"CTX_DISPATCH_PREEMPT_RELEASE_TIMEOUT" default:"2" mut:"hot" parse:"strict" tenancy:"global-only"`
	// BackgroundAgingAfter (bare seconds) arms the FA anti-starvation aging
	// escape (MW25, design/04 §4.6; key renamed from background_max_wait per
	// K6 — the semantics are an aging ESCAPE, never a wait-abort budget): a
	// background acquire waiting longer may break the herald term once. It
	// NEVER overtakes a waiting interactive acquire, and on targets with an
	// interactive role it requires preempt_background=true (coupling
	// invariant, F-B7 — the only tag-1-built exception to the herald term,
	// K7). 0 (default) = off: herald term unweakened, behavior byte-identical.
	// Activation is an operations decision under the aged-preempt waste
	// metric (E-F5), not a deploy.
	BackgroundAgingAfter time.Duration `key:"dispatch.background_aging_after" env:"CTX_DISPATCH_BACKGROUND_AGING_AFTER" default:"0" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ExternalOrder names the admission order of the external class XU
	// against ctx' own background work (wave A03-W3, DECISIONS A-E2 no. 1):
	// o1 = interactive > external > background (decision E2, the default),
	// o2 = interactive > background > external. Interactive always ranks
	// first, and the internal partition (limits.internal_reserved_slots)
	// holds in both. Validated against the dispatcher's named orders (V42:
	// trim + lower, an unknown name aborts boot / fails the settings write).
	// Hot: a switch acts on the next handoff.
	ExternalOrder string `key:"dispatch.external_order" env:"CTX_DISPATCH_EXTERNAL_ORDER" default:"o1" mut:"hot" tenancy:"global-only"`
	// ExternalQueuePerConsumer caps waiting external acquires per consumer
	// identity per target (design/03 §3.3, A-E2 no. 2) — a memory ceiling;
	// 0 = off. A refusal is ErrPrincipalSaturated.
	ExternalQueuePerConsumer int `key:"dispatch.external_queue_per_consumer" env:"CTX_DISPATCH_EXTERNAL_QUEUE_PER_CONSUMER" default:"8" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ExternalQueuePerTenant caps waiting external acquires per tenant per
	// target with a counter of its own (not the interactive 16): N consumers
	// of one tenant cannot multiply the per-consumer cap (C8, K-03-6); 0 =
	// off. A refusal is ErrTenantSaturated.
	ExternalQueuePerTenant int `key:"dispatch.external_queue_per_tenant" env:"CTX_DISPATCH_EXTERNAL_QUEUE_PER_TENANT" default:"32" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ExternalQueueMax is the aggregate cap on waiting external acquires per
	// target; 0 = off. A refusal is ErrTargetSaturated.
	ExternalQueueMax int `key:"dispatch.external_queue_max" env:"CTX_DISPATCH_EXTERNAL_QUEUE_MAX" default:"64" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ExternalLeaseMax (bare seconds) caps the reap reference of an external
	// lease at admission + this value (I-03-3: the reaper's leak net is the
	// only cancel path of an external lease; an alias timeout of up to 3600 s
	// must not hold external partition capacity that long); 0 = no external
	// cap, the general reap reference applies.
	ExternalLeaseMax time.Duration `key:"dispatch.external_lease_max" env:"CTX_DISPATCH_EXTERNAL_LEASE_MAX" default:"900" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ExternalMaxWait (bare seconds) is the ONE wait budget of an external
	// acquire (wave A03-W5, design/03 §4.9, DECISIONS A-E2 no. 2): an
	// external acquire that has to wait ends with a rejection (429
	// server_busy) when it runs out — saturation is a 429, never a hang. A
	// request's own budget (MaxWait, ServeBy) can only shorten it. 0 = an
	// external acquire never waits (admitted at once or refused at once) —
	// fail-closed, NOT unbounded. The 20 s default stays below a typical 60 s
	// proxy idle timeout, so the queue phase needs no keepalive byte. At most
	// 45 s (V43, A03-W17): the stream commit grace ceiling 50 s minus the 5 s
	// the header commit keeps above the wait budget.
	ExternalMaxWait time.Duration `key:"dispatch.external_max_wait" env:"CTX_DISPATCH_EXTERNAL_MAX_WAIT" default:"20" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ExternalRetryAfterSteps are the Retry-After steps of an external
	// rejection in whole seconds, comma-separated (wave A03-W6, DECISIONS A-E2
	// no. 2 verbatim: the steps are a setting, not a constant; design/03
	// §4.9, E-03-13): the Retry-After an external refusal carries — derived
	// from the refused request's own position, never from the depth of other
	// tenants' queues — rounds up to the next step, and the largest step caps
	// it. Validated by V46 (at least one entry, whole numbers >= 1, strictly
	// ascending, the largest at most dispatch.external_lease_max): a
	// malformed list aborts boot / fails the settings write. Hot: the next
	// refusal reads the new steps. Not strict: a string cannot malform at
	// parse time, V46 refuses instead.
	ExternalRetryAfterSteps string `key:"dispatch.external_retry_after_steps" env:"CTX_DISPATCH_EXTERNAL_RETRY_AFTER_STEPS" default:"1,2,5,10,20,30" mut:"hot" tenancy:"global-only"`
}

// ContractConfig is the schema-contract check surface (Evokoa-Clean-Room
// design/03 §4.4/§4.5, wave W03-3). Both keys are global-only — the check
// runs once per process over the one shared schema, there is no per-tenant
// dimension.
//
// Mode carries a DOCUMENTED, DELIBERATE exception to this registry's normal
// DB>env>default precedence. It is registered here — with ordinary tags —
// only so contract.mode is a known registry entry (visible/writable through
// the generic GET/PUT /api/settings surface, counted by
// TestRegistryCoversEveryField, classified by TestRegistryTenancySet)
// exactly like every other key. Its OWN merged value is deliberately NEVER
// read by any enforcement decision: internal/schemacontract.ResolveMode
// (called from cmd/ctxd's schemaContractBoot and
// schemacontract.RunCheckSingleFlight) resolves the EFFECTIVE mode
// independently, straight from os.Getenv(schemacontract.EnvContractMode)
// and a direct context_settings read, with ENV-DOMINANT precedence (env >
// DB > default; an "off" row written to the DB is not honored) — the
// opposite order of this field's own registry-merged value. Consuming
// cfg.Contract.Mode anywhere for an enforcement decision would silently
// reinstate the exact DB>env precedence bug §4.4 documents: a DB writer —
// the very actor migration_integrity distrusts — could then override an
// operator's env break-glass (CTX_CONTRACT_MODE=off). See
// internal/schemacontract's package doc and mode.go for the real
// resolution.
//
// RecheckInterval carries NO such exception: cfgStore is genuinely how the
// periodic re-check ticker (cmd/ctxd's startContractRecheckTicker) learns a
// hot cadence change, normal DB>env>default precedence applies.
type ContractConfig struct {
	// Mode is registry-complete but behaviorally inert — see the type doc
	// above. Deliberately untyped/unvalidated (plain string, no Validate
	// entry): schemacontract.ResolveMode already treats any value outside
	// off|warn|enforce as "unrecognized" and falls through safely, so a
	// second validation layer here would only duplicate that logic against
	// a value nothing ever acts on.
	Mode string `key:"contract.mode" env:"CTX_CONTRACT_MODE" default:"warn" mut:"hot" tenancy:"global-only"`
	// RecheckInterval (bare seconds) is the periodic re-check cadence
	// (design/03 §4.5): 0 = off (the ticker keeps polling on its own fixed
	// cadence so a later hot flip to a positive value is picked up without
	// a restart, but runs no check while off). Default 60s: Introspect+Diff
	// are catalog-only and row-count-independent (design/03 §6) — the
	// cadence buys "drift laut binnen ≤60s am laufenden Prozess" at
	// millisecond cost per tick. Non-strict like events.tick_interval and
	// its cadence siblings: a malformed value falls back to the default
	// instead of aborting boot — a re-check cadence is not a security
	// ceiling (unlike the dispatch.*/events.max_connections int caps).
	RecheckInterval time.Duration `key:"contract.recheck_interval" env:"CTX_CONTRACT_RECHECK_INTERVAL" default:"60" mut:"hot" tenancy:"global-only"`
	// BuildIndexes: a start builds the indexes that a migration left out at
	// its row threshold, or that somebody dropped, CONCURRENTLY and in the
	// background (store.SettleIndexes); under contract.mode enforce
	// before the start is refused for one. Off keeps an index away
	// that an operator dropped on purpose. Read once per start.
	BuildIndexes bool `key:"contract.build_indexes" env:"CTX_CONTRACT_BUILD_INDEXES" default:"true" mut:"restart" tenancy:"global-only"`
}

// StatusConfig is the /api/status observability surface OUTSIDE the
// events.db_stats_interval cadence (design/03 §4.7, W03-8): the four-channel
// (semantic/fts_de/fts_en/trigram) latency probe against ctx_rrf's own CTEs.
type StatusConfig struct {
	// ChannelProbeInterval gates the ChannelProbe (design/03 §4.7/E-03-5).
	// Default 0 = OFF, deliberately WITHOUT the <=0-falls-back-to-N convention
	// events.db_stats_interval/contract.recheck_interval use: 0 here means the
	// probe NEVER runs and dbStatus.ChannelProbe stays permanently null (Gate
	// 1 default-off golden) — not "runs on some default cadence". The probe
	// shares recall_check's Probe-Input-Quelle (context_embed_cache) and the
	// same "wieviel Eigenlast ist akzeptabel" question; E-03-5's recommendation
	// is to flip this on together with the Achse-01 recall_check rollout, not
	// on deploy. Non-strict, same cadence-field convention as
	// RecheckInterval/DBStatsInterval — a malformed value falls back to the
	// default (off) rather than aborting boot.
	ChannelProbeInterval time.Duration `key:"status.channel_probe_interval" env:"CTX_STATUS_CHANNEL_PROBE_INTERVAL" default:"0" mut:"hot" tenancy:"global-only"`

	// The foreign-load detector (W06-8, design/06 §4.9): on its own cadence
	// the collector reads GET <origin>/metrics of every '_global' backend
	// marked metadata.foreign_load_probe and compares the engine's running
	// requests with the dispatcher's held leases, plus hourly the engine's
	// request counter with the LLM-usage rollup. The marker on the row is the
	// switch; these five keys are its policy (A-E2: no magic values).
	//
	// ForeignLoadInterval is that cadence (W06-8b): one probe round per
	// interval, whether or not anyone reads /api/status — the detector is
	// A-E5's standard observation and runs headless; the ticker also wakes at
	// each UTC hour boundary for the hourly check. Read per tick, so a change
	// applies from the next wait on. Must be >= 1 s (V37): 0 would spin the
	// ticker; and interval + timeout (the hourly grace) must stay below 1 h
	// (V37), or no hour is ever read. The default is the events.tick_interval
	// default, the cadence the 2-round hysteresis default was set for.
	ForeignLoadInterval time.Duration `key:"status.foreign_load_interval" env:"CTX_STATUS_FOREIGN_LOAD_INTERVAL" default:"5" mut:"hot" tenancy:"global-only"`
	// ForeignLoadTimeout bounds one /metrics GET (and the hourly read of the log).
	// The pull runs off the status path, so the timeout bounds how long a hung
	// engine keeps the probe round busy, never a status read. Must be >= 1 s
	// (V37): 0 would fail every probe on the spot.
	ForeignLoadTimeout time.Duration `key:"status.foreign_load_timeout" env:"CTX_STATUS_FOREIGN_LOAD_TIMEOUT" default:"2" mut:"hot" tenancy:"global-only"`
	// ForeignLoadHysteresisTicks is how many CONSECUTIVE probe rounds must see
	// running > held before a target turns suspected — and how many must see
	// running <= held before it clears again. Must be >= 1 (V37).
	ForeignLoadHysteresisTicks int `key:"status.foreign_load_hysteresis_ticks" env:"CTX_STATUS_FOREIGN_LOAD_HYSTERESIS_TICKS" default:"2" mut:"hot" tenancy:"global-only"`
	// ForeignLoadHourlyMinAbs and ForeignLoadHourlyMinRatio form the hourly
	// tolerance max(abs, ratio × ctx requests): an hour whose engine request
	// delta exceeds ctx's own logged requests to that origin by MORE than it
	// is suspected_hourly. 0 for either term leaves the other one alone; the
	// ratio must lie in [0,1] (V37).
	ForeignLoadHourlyMinAbs   int     `key:"status.foreign_load_hourly_min_abs" env:"CTX_STATUS_FOREIGN_LOAD_HOURLY_MIN_ABS" default:"5" mut:"hot" tenancy:"global-only"`
	ForeignLoadHourlyMinRatio float64 `key:"status.foreign_load_hourly_min_ratio" env:"CTX_STATUS_FOREIGN_LOAD_HOURLY_MIN_RATIO" default:"0.01" mut:"hot" tenancy:"global-only"`
}

// EmbedBackfillConfig is the Achse-04 W04-2 safety-valve surface for the two
// regular (non-migration) embed-backfill paths: the scheduler arm
// (backfillOneEmbedding, Pfad B) and the query-path pre-search loop
// (backfillPending, Pfad A). Both share the same context_embed_failures memo
// mechanic (migration_id NULL) that closes the Vorfall-2026-07-10 head-of-
// line class (design/04 §4.4). global-only: this governs a single shared
// physical resource (the embed backend pool + one process-wide failures
// table) the same way scheduler.llmlog_retention_days and
// events.db_stats_interval do — not a per-tenant query-time knob. The one
// exception is SyncDisabled: a tenant may switch its own queries' step off,
// which only takes load off the shared pool.
type EmbedBackfillConfig struct {
	// SyncDisabled skips Pfad A, the query path's pre-search backfill step,
	// altogether (issue #221). SyncCap and SyncBudget cannot: their 0 is the
	// documented opt-out to UNBOUNDED, and their tightest values (1 block,
	// 1 s) still have every query attempt a pending block. A false zero value
	// is today's behavior, so a raw &Config{} in a test keeps the step on
	// (the SyncCap convention below). Tenant-overridable, unlike the rest of
	// the group: switching the step off only lowers what a tenant's queries
	// take from the shared embed pool, so one tenant can opt out alone, while
	// SyncCap and SyncBudget stay global-only because a tenant value of 0
	// (unbounded) would let one query take the shared pool for the whole
	// backlog. Pending blocks are then embedded by the background arm
	// (Interval > 0), by Dream, and with the arm off by other tenants'
	// queries at the old end of their pick; V61 refuses switching it off
	// where neither the arm nor Dream runs. Settings-only (no env source).
	SyncDisabled bool `key:"embed_backfill.sync_disabled" env:"-" default:"false" mut:"hot" tenancy:"tenant-overridable"`
	// SyncCap bounds Pfad A's synchronous per-request work (design/04 §4.3
	// "Pfad-A-Kappung"): the query-path backfill loop today has no cap and
	// embeds EVERY pending block inline before the triggering search runs —
	// after a large rest-transient the FIRST interactive query pays the
	// entire nachzug. 0 = uncapped (explicit opt-out, GraphOverview.MaxNodes
	// convention), never the accidental zero-value: a raw &Config{} in a
	// unit test that never sets this field disables the cap rather than
	// silently blocking every backfillPending call.
	SyncCap int `key:"embed_backfill.sync_cap" env:"CTX_EMBED_BACKFILL_SYNC_CAP" default:"4" mut:"hot" tenancy:"global-only"`
	// SyncBudget bounds Pfad A in SECONDS, next to SyncCap's count: the
	// whole pre-search loop of one request runs inside this wall-clock
	// budget, and each block's embed call runs under what is left of it.
	// SyncCap alone could not stop one slow block from eating the caller's
	// entire deadline (the tracking issue, force-push.me/damienmoon/ctx/issues/1: a ~10k-token block against a
	// CPU embed backend at ~23 tok/s needs ~7 min, the CLI client's deadline
	// is 120 s — the question's own embed was never admitted and the query
	// answered 500 instead of degrading). A block that overruns the budget
	// is memoized as caller_timeout (store.EmbedFailureCallerTimeout) and
	// left to the background arm while that arm runs (Interval > 0; with
	// the arm off the query path retries it itself after a backoff); the
	// search keeps the rest of the deadline (the question is embedded before
	// the loop, issue #222). Default 30 s (a quarter
	// of the CLI deadline). 0 = unbounded, the pre-budget behavior (explicit
	// opt-out, SyncCap convention): no deadline on the wire call, and a
	// request cancel keeps the class wire.
	SyncBudget time.Duration `key:"embed_backfill.sync_budget" env:"CTX_EMBED_BACKFILL_SYNC_BUDGET" default:"30" mut:"hot" tenancy:"global-only"`
	// Interval is the hold in seconds that the dedicated background
	// backfill arm (runEmbedBackfillLoop) puts on a tenant between two empty
	// picks for it. Until
	// this key the only background backfill was the call at the top of the
	// dream loop, so with dream.enabled=false (the default) NOTHING embedded
	// pending blocks in the background and Pfad A was the only path (issue
	// force-push.me/damienmoon/ctx/issues/1). The arm runs regardless of Dream; a pick
	// that embedded or parked (oversize) a block leaves its tenant due, an
	// empty pick or a wire-class memo holds that tenant this long while the
	// other tenants are served (issue #228; a wire failure on a shared
	// backend row holds the whole arm) — the arm sleeps at most 15 s at a
	// time and re-reads the key, so a hot change applies within one slice. 0 = arm
	// off (polled every 15 s for a hot re-enable, contract.recheck_interval
	// convention); the query path then retries caller_timeout blocks
	// itself instead of handing them off: after a backoff counted from the
	// cut (BackoffBase/BackoffCap), and in the place of the cut in the
	// order, oldest first.
	Interval time.Duration `key:"embed_backfill.interval" env:"CTX_EMBED_BACKFILL_INTERVAL" default:"15" mut:"hot" tenancy:"global-only"`
	// MaxTokens is the pre-wire Oversize-Gate estimate threshold
	// (design/04 §4.4): len(embedText)/4 above this skips the block WITHOUT
	// a wire call (last_class='oversize', next_attempt_at='infinity' —
	// permanently parked, never a blind 24h-in-slow-motion retry). Default
	// 24000 sits below the live kv-unified pool's 32k (docker-
	// compose.override.yml) minus interactive headroom minus margin — see
	// docs/operations.md "Embedding backend tuning". 0 = pre-check disabled
	// (same explicit-opt-out convention as SyncCap); HTTP 400
	// exceed_context_size responses are still classified as oversize on the
	// wire-error path regardless of this gate (the estimate is the vorab-
	// filter, the classification is the net behind it).
	MaxTokens int `key:"embed_backfill.max_tokens" env:"CTX_EMBED_BACKFILL_MAX_TOKENS" default:"24000" mut:"hot" tenancy:"global-only"`
	// BackoffBase/BackoffCap shape the exponential retry backoff
	// (base * 2^(attempts-1), capped) a non-oversize embed failure (backend
	// down, transient wire error) gets memoized with, and that the query
	// path, with the arm off, lets a caller_timeout block sit out before it
	// retries it — the SAME curve
	// class as dream.backoff_* but scoped to embed failures, computed
	// server-side in the upsert (store.RecordEmbedFailure) to avoid a
	// read-then-write race across concurrent pickers. Bare seconds, like
	// the other duration keys (contract.recheck_interval convention).
	// Default 1min base / 24h cap (design/04 §4.4). Validated by V21
	// (validateEmbedBackoff, issue #38): 0 is an ERROR — the consumer reads
	// it as "retry immediately", a tight loop against a failing backend.
	BackoffBase time.Duration `key:"embed_backfill.backoff_base" env:"CTX_EMBED_BACKFILL_BACKOFF_BASE" default:"60" mut:"hot" tenancy:"global-only"`
	BackoffCap  time.Duration `key:"embed_backfill.backoff_cap" env:"CTX_EMBED_BACKFILL_BACKOFF_CAP" default:"86400" mut:"hot" tenancy:"global-only"`
	// ReleaseHold bounds a tenant-admin's repeat of manage
	// embed-backfill-release (issue #236): an oversize memo a tenant-admin
	// released, whose block was parked again, is released by a tenant-admin
	// again only ReleaseHold * 2^(attempts-2) after that release, at most
	// BackoffCap. A first release stays unbounded, and a server-admin's is
	// never held. Without it a tenant-admin releasing its blocks in a loop
	// while they kept not fitting held one turn of the background arm in
	// every round of the tenants for good. Bare seconds; 0 is refused (V70).
	ReleaseHold time.Duration `key:"embed_backfill.release_hold" env:"CTX_EMBED_BACKFILL_RELEASE_HOLD" default:"3600" mut:"hot" tenancy:"global-only"`
}

// EmbedMigrationConfig is the Achse-04 W04-4 knob surface for the re-embed
// MIGRATION worker (migrateOneEmbedding, design/04 §4.3/§4.4) — the
// dual-column sibling of EmbedBackfillConfig above, kept as its own key
// group because the two arms are tuned independently (a migration may want
// a larger batch while the regular backfill stays untouched, and vice
// versa). global-only for the same reason: one shared embed pool, one
// system-wide migration (idx_embed_migration_single_active).
type EmbedMigrationConfig struct {
	// BatchPerCycle bounds how many blocks one cycle of the migration arm
	// does (design §4.3 Takt; embed-parallel part B): the cycle's workers
	// stop taking rounds at it, or 15 s after the cycle began, whichever
	// comes first, and a cycle that ended so is followed by the next one at
	// once — the cap bounds how much counter delta a crash can lose and how
	// many blocks pass between two model guards, no longer how long a tick
	// holds the scheduler (the arm has its own goroutine). Until part B the
	// default was 8 per 15-s tick, at most 32 blocks a minute. <=0 disables
	// the arm's per-cycle work entirely (explicit opt-out, SyncCap
	// convention — a raw &Config{} in a unit test does nothing rather than
	// silently running a batch against a half-built fixture).
	BatchPerCycle int `key:"embed_migration.batch_per_cycle" env:"CTX_EMBED_MIGRATION_BATCH_PER_CYCLE" default:"256" mut:"hot" tenancy:"global-only"`
	// MaxTokens is the migration worker's pre-wire Oversize-Gate threshold
	// (design §4.4) — same len/4 estimate, same infinity-park semantics as
	// embed_backfill.max_tokens, same 24000 default (32k kv-unified pool
	// minus interactive headroom minus margin; len/4 underestimates
	// hex-dense content ~2×, the wire-error classification is the net
	// behind this gate). 0 = pre-check disabled.
	MaxTokens int `key:"embed_migration.max_tokens" env:"CTX_EMBED_MIGRATION_MAX_TOKENS" default:"24000" mut:"hot" tenancy:"global-only"`
	// BackoffBase/BackoffCap shape the exponential retry curve for
	// migration-scoped failure memos (context_embed_failures rows with
	// migration_id set) — server-side exponent, bare seconds, exactly the
	// embed_backfill.backoff_* mechanics. Default 1min base / 24h cap
	// (design §4.4). Validated by V21 like its backfill sibling: 0 is an
	// ERROR (retry-immediately tight loop).
	BackoffBase time.Duration `key:"embed_migration.backoff_base" env:"CTX_EMBED_MIGRATION_BACKOFF_BASE" default:"60" mut:"hot" tenancy:"global-only"`
	BackoffCap  time.Duration `key:"embed_migration.backoff_cap" env:"CTX_EMBED_MIGRATION_BACKOFF_CAP" default:"86400" mut:"hot" tenancy:"global-only"`
	// VerifySampleN is the W04-5 verify gate's sampling knob (design/04
	// §4.7): capacity of the guard-stage cosine-distribution reservoir
	// (Stufe 5) and cap for the named lists inside verify_report (skip
	// list). The Stufe-2 integrity checks (dims/norm/model) deliberately run
	// FULL-coverage inside the folded single-pass scan — the pass already
	// pays the TOAST detoast of every _next vector for the quality kNN, so
	// a norm check per row is one fused loop at zero marginal I/O; sampling
	// there would only re-open the exact defect class the gate exists to
	// catch. <=0 skips the guard-stage sample (section reports "skipped").
	VerifySampleN int `key:"embed_migration.verify_sample_n" env:"CTX_EMBED_MIGRATION_VERIFY_SAMPLE_N" default:"1000" mut:"hot" tenancy:"global-only"`
	// VerifyOverlapK is k for the degraded Stufe-4 quality metric
	// (Overlap@k old vs. new space, informative — the Achse-01 recall_check
	// replaces this once it exists, see events.runVerifyQualityStage).
	VerifyOverlapK int `key:"embed_migration.verify_overlap_k" env:"CTX_EMBED_MIGRATION_VERIFY_OVERLAP_K" default:"10" mut:"hot" tenancy:"global-only"`
	// VerifyOverlapSamples is the number of sample queries the Overlap@k
	// stage draws (deterministic md5-ordered draw over migrated blocks —
	// blocks-as-queries, both space vectors exact and wire-free). <=0
	// disables Stufe 4 (section reports "skipped").
	VerifyOverlapSamples int `key:"embed_migration.verify_overlap_samples" env:"CTX_EMBED_MIGRATION_VERIFY_OVERLAP_SAMPLES" default:"16" mut:"hot" tenancy:"global-only"`
}

// RecallCheckConfig is the Achse-01 recall_check surface (design/01 §3.2):
// the periodic ANN-vs-exact recall measurement on the live corpus. Doctrine
// "Mechanismus = Code / Policy = Daten": the probe mechanics (two-leg
// measurement, plan assertion, recall arithmetic, stratification) are code in
// internal/recall; every tunable (k, N, bounds, budgets, cadence, off-peak
// anchor, ef, epsilon) lives here. The whole group is laid down in W01-2; the
// core (internal/recall.RunOnce) consumes k_list/queries_per_stratum/
// strata_bounds/epsilon/ef_search plus the two leg-budget values, the
// scheduler keys (enabled/interval/offpeak_hour/park_max_ms/retention_days
// and the budget ROTATION semantics) are wired in W01-3. global-only: the
// arm measures a single shared physical resource (the one HNSW index + one
// shared buffer pool); recall metrics are server-admin-only (§5.3).
// Deliberately NO parse:"strict" anywhere in this group (the
// TestRegistryStrictSet pin stays untouched): recall_check is a trend
// monitor, not a security ceiling — a malformed value falling back to its
// protective default (E-01-7 spirit: never boot-abort power for the
// measuring arm) is the right degradation, unlike the dispatch/quota caps.
type RecallCheckConfig struct {
	// Enabled is the master gate of the arm (E-01-1: default on — "erst
	// messen"; a default-off measuring system recreates the GAP-D hole).
	Enabled bool `key:"recall_check.enabled" env:"CTX_RECALL_CHECK_ENABLED" default:"true" mut:"hot" tenancy:"global-only"`
	// Interval is the run cadence of the cheap strata (small/medium),
	// hot-reloaded per iteration (Overview pattern). Seconds.
	Interval time.Duration `key:"recall_check.interval" env:"CTX_RECALL_CHECK_INTERVAL" default:"86400" mut:"hot" tenancy:"global-only"`
	// OffpeakHour anchors the expensive strata (large/all) to a local wall-
	// clock hour (runDailySynthesis pattern); 4 is deliberately offset from
	// the daily synthesis at 03:00.
	OffpeakHour int `key:"recall_check.offpeak_hour" env:"CTX_RECALL_CHECK_OFFPEAK_HOUR" default:"4" mut:"hot" tenancy:"global-only"`
	// KList is the comma-separated measurement k set: 10 = comparability with
	// the R@10 history, 75 = the productive semantic-CTE window (073 LIMIT 75).
	KList string `key:"recall_check.k_list" env:"CTX_RECALL_CHECK_K_LIST" default:"10,75" mut:"hot" tenancy:"global-only"`
	// QueriesPerStratum is the target sample size per stratum (budget may cut).
	QueriesPerStratum int `key:"recall_check.queries_per_stratum" env:"CTX_RECALL_CHECK_QUERIES" default:"20" mut:"hot" tenancy:"global-only"`
	// StrataBounds are the class boundaries "b1,b2": small n<=b1 < medium
	// n<=b2 < large (embedded active blocks per scope). The default is PINNED
	// to the E-02-1 selector thresholds exact_max=4096 / grey_max=65536
	// (masterplan K3): the strata boundaries ARE the dispatch thresholds, so
	// the measurement calibrates the selector's buckets directly.
	StrataBounds string `key:"recall_check.strata_bounds" env:"CTX_RECALL_CHECK_STRATA_BOUNDS" default:"4096,65536" mut:"hot" tenancy:"global-only"`
	// ExactBudgetMS caps the sum of all exact legs of one run INCLUDING the
	// stratification count and the log-sampling scan (§6.2 budget clock).
	ExactBudgetMS int `key:"recall_check.exact_budget_ms" env:"CTX_RECALL_CHECK_EXACT_BUDGET_MS" default:"300000" mut:"hot" tenancy:"global-only"`
	// ExactTouchBudgetBytes is the second budget dimension: capped heap+TOAST
	// read volume of the exact legs per run. 0 = auto (25% of shared_buffers,
	// resolved at runtime — W01-3 wiring).
	ExactTouchBudgetBytes int `key:"recall_check.exact_touch_budget_bytes" env:"CTX_RECALL_CHECK_EXACT_TOUCH_BUDGET" default:"0" mut:"hot" tenancy:"global-only"`
	// LegTimeoutMS is the hard single-leg maximum (statement_timeout cap on
	// top of the remaining run budget) — one 10M leg must never eat the rest.
	LegTimeoutMS int `key:"recall_check.leg_timeout_ms" env:"CTX_RECALL_CHECK_LEG_TIMEOUT_MS" default:"60000" mut:"hot" tenancy:"global-only"`
	// ParkMaxMS bounds the mid-run demand park loop (§4.3, W01-3); beyond it
	// the run aborts with invalid_reason='demand_deferred'.
	ParkMaxMS int `key:"recall_check.park_max_ms" env:"CTX_RECALL_CHECK_PARK_MAX_MS" default:"600000" mut:"hot" tenancy:"global-only"`
	// EfSearch is the ANN-leg hnsw.ef_search; 0 = the depth the search runs
	// at (query.ef_search, and the connection's value when that is 0 too).
	// Non-zero enables live tuning probes without a deploy.
	EfSearch int `key:"recall_check.ef_search" env:"CTX_RECALL_CHECK_EF_SEARCH" default:"0" mut:"hot" tenancy:"global-only"`
	// Epsilon is the tie tolerance of the distance-based recall definition
	// (§4.2.3: hit = dist(a) <= d_ref + epsilon). Default 0; stamped into
	// meta.epsilon of every row. A config key, not a code constant — the
	// doctrine "kein Schwellwert hart kodiert" applies to the tie window too.
	// A cosine distance of the serving embedding model's space
	// (scale:"cosine", migration 202), bound like query.semantic_floor.
	Epsilon float64 `key:"recall_check.epsilon" env:"CTX_RECALL_CHECK_EPSILON" default:"0" mut:"hot" tenancy:"global-only" scale:"cosine"`
	// RetentionDays is the janitor delete horizon for context_recall_runs
	// (§3.3, W01-3 janitor line).
	RetentionDays int `key:"recall_check.retention_days" env:"CTX_RECALL_CHECK_RETENTION_DAYS" default:"365" mut:"hot" tenancy:"global-only"`
}

// SelectorConfig is the semantic strategy dispatch (Achse 02, design/02
// §3.4). Doctrine "Mechanismus = Code / Policy = Daten": the two SQL arms,
// the bounded probe, the clamps and the dispatch algorithm are code in
// internal/rrf; WHICH thresholds apply and whether the selector runs at all
// is data here.
//
// EVERY key is global-only (the fail-closed default of the registry
// doctrine, registry.go:50-57): ExactMax/GreyScanTuples dimension buffer
// touch and materialisation of the SHARED database — a tenant override would
// very much touch something process-shared (config.go:62-77: then
// global-only). The GraphConfig rationale (config.go:226-229, "zero
// cross-tenant effect") does NOT carry here: graph knobs are capped at ~10
// injected blocks, these knobs at tens of thousands of index/heap accesses
// per query. Enabled is global-only so the measurement-reservation gate
// (E-02-2) is technically enforced. Tenant opening = follow-up wave W02-8
// (two-stage ceilings).
//
// StatsTTL follows the house convention for duration defaults: UNITLESS
// SECONDS (parseDurationSeconds, load.go:141-148) — hence default:"60", not
// "60s". The pg_stats snapshot behind it is a process resource anyway (one
// cache for all tenants; it holds only scope names × frequencies, which the
// same catalog shows every DB user — no tenant datum, §5.5).
type SelectorConfig struct {
	Enabled        bool          `key:"retrieval.selector.enabled" env:"CTX_RETRIEVAL_SELECTOR_ENABLED" default:"false" mut:"hot" tenancy:"global-only"`
	ExactMax       int           `key:"retrieval.selector.exact_max" env:"CTX_RETRIEVAL_SELECTOR_EXACT_MAX" default:"4096" mut:"hot" tenancy:"global-only"`
	GreyMax        int           `key:"retrieval.selector.grey_max" env:"CTX_RETRIEVAL_SELECTOR_GREY_MAX" default:"65536" mut:"hot" tenancy:"global-only"`
	GreyScanTuples int           `key:"retrieval.selector.grey_scan_tuples" env:"CTX_RETRIEVAL_SELECTOR_GREY_SCAN_TUPLES" default:"60000" mut:"hot" tenancy:"global-only"`
	StatsTTL       time.Duration `key:"retrieval.selector.stats_ttl" env:"CTX_RETRIEVAL_SELECTOR_STATS_TTL" default:"60" mut:"hot" tenancy:"global-only"`
}

// DistillMaxConcurrency is the upper bound of distill.concurrency (wave C6-A),
// exported because the arm clamps an UNVALIDATED snapshot against the same
// number V34 refuses on.
//
// 16 is the DATABASE's number, not the GPU's. Every worker of a tick holds at
// most one pooled connection at a time and never across its LLM call (the
// distill path opens no transaction at all), but the pool is 20 connections for
// the WHOLE daemon (store.NewPool) — guard, digest, dream, recall, the HTTP
// surface and the NOTIFY listener share it. A ceiling above that would let one
// background arm queue every other one behind itself, which is a starvation
// mode rather than a throughput gain. It is also the bound dream.parallelism
// has carried since V10, for the same pool.
//
// The GPU side is deliberately NOT encoded here: what a serving backend takes
// in parallel is a property of the deployment, and the operator sets the key
// against it. This constant only says where the ARM stops being able to help.
const DistillMaxConcurrency = 16

// DistillConfig is the ctxd distiller arm (Achse A03, design/03): a scheduler
// arm that reads compaction checkpoints out of this store's OWN corpus and
// distills them into insight blocks.
//
// ONE SOURCE, and it needs no foreign file. internal/distillsource/ctxcheckpoint
// presents the manifest and part blocks of type checkpoint that live in
// context_blocks as a distillsource.Source, and Scheduler.newDistillSource
// builds that reader once per tick and hands it every tunable it takes — the
// reader itself reads no configuration (F1 layering, ctxcheckpoint package
// doc). The keys below are wired, not scaffolded.
//
// The group is the policy half of the doctrine the design states in §4:
// mechanism = code, policy = data. Every number that can change with operation
// — cadence, budgets, thresholds, category, scope — is a key here; every number
// that can only change with a code change — the prompt rune budget, the quote
// minimum — is a constant with a test (promptguard.BudgetDistill).
//
// EVERY key is tenancy:"global-only", and the reason is stronger than the
// registry's fail-closed default (§5.4): the arm holds exactly ONE scope for
// read and write and never iterates tenants (§4.8). distillScope resolves that
// single scope out of the _global snapshot and checks it against the DEFAULT
// tenant's entitlements (events/distill.go, distillScope /
// distillScopeAllowed), so a per-tenant reading of any key here would be a
// value no tick ever loads — a tenant-overridable tag would read as a promise
// the arm does not keep.
//
// Mutability follows the arm's structure, which the design copies from
// recall_check (§4.2, "Struktur exakt nach recall_check.go"): the snapshot is
// re-read once per iteration, so every gate, budget and threshold is
// mut:"hot" — including the master switch, exactly as recall_check.enabled is.
// Enabled is NOT restart-class despite dream.enabled being the source of its
// DEFAULT (false, §4.2 gate 0): dream's arm decides at process start whether
// to run, this arm evaluates gate 0 per tick and books a skip_reason for it,
// and a restart-class master switch would make that gate unreachable code.
//
// The default is OFF, and that is a load-bearing default, not caution: an
// install that has never asked for a distiller must not start spending decode
// capacity on its own transcripts, and it must not accumulate a run journal
// (E03-1). Both switches carry that posture — distill.enabled here, and
// distill.ctx_enabled on the source below.

type DistillConfig struct {
	// Enabled is gate 0 (§4.2). A disabled arm writes NO journal row at all —
	// only a debug log — which is what keeps a vanilla install's journal empty.
	Enabled bool `key:"distill.enabled" env:"CTX_DISTILL_ENABLED" default:"false" mut:"hot" tenancy:"global-only"`

	// ── The ctx-checkpoint source (design D-02, wave A02-4) ────────────────
	//
	// The arm's ONLY source since v5.17.0 retired the reader of the foreign
	// agent state file: the compaction checkpoints this store writes about its
	// own sessions, read as rows of context_blocks. The keys keep the ctx_
	// prefix they were minted with while the source was the second one (A02-4)
	// — renaming them now would retire four live names to buy a shorter
	// spelling, and the prefix still separates the per-source knobs from the
	// group-wide ones above.
	//
	// THREE OF THE FOUR KEYS BELOW ARE WIRED. distill.ctx_enabled gates the run
	// (events/distill.go:481) and carries the credential-rank rule in
	// config/validate.go:404; distill.ctx_source_label and
	// distill.ctx_session_horizon reach ctxcheckpoint.New through
	// Scheduler.newDistillSource (events/distill.go:2013, :2017). Only
	// distill.ctx_quiet_for still has no reader — gate 3 (A02-10) is the wave
	// that consumes it. The rules came WITH the keys for the reason the group
	// doc gives one screen up: a rule added after the key would be a rule added
	// against an already-configurable value.
	//
	// CtxEnabled is the per-source master switch, default OFF for the same
	// load-bearing reason distill.enabled is: an install that has never asked
	// for a distiller must not start deriving blocks from its own transcripts.
	CtxEnabled bool `key:"distill.ctx_enabled" env:"CTX_DISTILL_CTX_ENABLED" default:"false" mut:"hot" tenancy:"global-only"`
	// CtxSourceLabel is the stable half of this source's journal source_key
	// ("<label>:<session_id>", §3.1) and therefore of the DERIVED watermark.
	// Changing it renames the source: the new key has no journal history, so
	// the arm restarts every session of it at initial_backfill_rows. The
	// validator refuses an EMPTY label (V28) for the sharper reason — an empty
	// label makes every source_key start with ":", and one source_key is one
	// watermark series, so a source added next to this one would advance its
	// watermark instead of keeping its own, and the ranges in between would be
	// skipped in silence rather than re-read.
	CtxSourceLabel string `key:"distill.ctx_source_label" env:"CTX_DISTILL_CTX_SOURCE_LABEL" default:"ctx-checkpoint" mut:"hot" tenancy:"global-only"`
	// CtxQuietFor is this source's quiet gate in SECONDS: the age of the
	// youngest checkpoint of a root session, which the arm will require before
	// it touches that session. Still WITHOUT a reader — gate 3 (A02-10) is the
	// wave that consumes it, as the section note above says.
	//
	// 30 min, derived rather than inherited (decision EA-5): the inherited
	// 10 min was reasoned against a compaction distance of "~2 h 27 min", but
	// the measured median distance is 11.0 min (n = 157). At 10 min the gate
	// would open right before the next compaction in half the cases — i.e.
	// during active work. 30 min sits well above that p50 and far below p95
	// (381 min); much above ~60 min the gate would never fire in a continuous
	// session.
	CtxQuietFor time.Duration `key:"distill.ctx_quiet_for" env:"CTX_DISTILL_CTX_QUIET_FOR" default:"1800" mut:"hot" tenancy:"global-only"`
	// CtxSessionHorizon caps the ctx source's CANDIDATE aggregation to roots
	// whose newest manifest falls inside this window, in SECONDS. It is the
	// arm's half of a reader option (ctxcheckpoint.Options.SessionHorizon):
	// A02-4 deliberately shipped the reader's other values without this one,
	// because the reader reads no configuration — the arm hands it every value
	// (F1 layering rule), and the key belongs to the wave that wires them.
	//
	// It exists because the candidate query is the one query of this source
	// whose cost tracks the corpus rather than the session: GROUP BY … ORDER BY
	// max(created_at) DESC LIMIT n has no skip-scan behaviour in PostgreSQL, so
	// without a window it degenerates into a recurring full scan as the
	// checkpoint corpus grows — and that corpus has no retention path.
	//
	// 30 days, and the number is a measured margin rather than a round one: on
	// a one-million-row fixture derived from the live ingest rate (140.1
	// checkpoint blocks/day) the planner's crossover sits between 1.26 % and
	// 0.42 % selectivity, and the 30-day window selects 0.42 % — the first
	// value below the crossover, where the plan switches to idx_context_created
	// and the cost falls by two orders of magnitude (A02-3 gate, measured
	// series). What the cap buys therefore depends on the ingest RATE, not on
	// the row count. 0 means no cap and is legal: it is the pre-horizon
	// behaviour and the honest setting for a corpus small enough not to need
	// one.
	//
	// THE COST IS EXPLICIT: a root whose newest manifest is older than the
	// window disappears from the CANDIDATE list. Reading it still works — Head,
	// HasNew and Read take a session id and never consult the horizon.
	CtxSessionHorizon time.Duration `key:"distill.ctx_session_horizon" env:"CTX_DISTILL_CTX_SESSION_HORIZON" default:"2592000" mut:"hot" tenancy:"global-only"`

	// ── Cadence and gates (§4.2) ───────────────────────────────────────────
	//
	// Interval is the IDLE FALLBACK in SECONDS (house convention:
	// parseDurationSeconds, unitless seconds) — since C6-B no longer the
	// taktgeber. The arm is woken by the ctx_block_write NOTIFY of a checkpoint
	// write and ticks a debounce later (distillWakeDebounce, 2 s); this value
	// only bounds how long it may sleep with NO event at all: a reconnect gap,
	// a checkpoint un-archived by hand, a notification lost between Postgres and
	// the listener. Lowering it does not make the arm faster on the path that
	// matters and only buys empty ticks.
	//
	// 15 min, and deliberately NOT anchored to a wall clock the way
	// runDailySynthesis (03:00) and runRecallCheck (offpeak_hour) are:
	// compaction is event-driven, and a night window would mean the insights of
	// a working session reach the corpus the next morning — after the context
	// cut they exist for. The off-peak behavior comes from the gates, not from
	// the clock.
	Interval time.Duration `key:"distill.interval" env:"CTX_DISTILL_INTERVAL" default:"900" mut:"hot" tenancy:"global-only"`
	// MaxSessionsPerRun caps how many sources one tick may touch; the arm
	// rotates over the rest round-robin (§6.3). This bounds the READ order,
	// not the call budget — those are two mechanisms (spend_max_calls is the
	// other one), and the design names conflating them as a first-draft error.
	MaxSessionsPerRun int `key:"distill.max_sessions_per_run" env:"CTX_DISTILL_MAX_SESSIONS_PER_RUN" default:"4" mut:"hot" tenancy:"global-only"`
	// Concurrency is how many SOURCES of one tick may run at the same time
	// (wave C6-A). It sits next to MaxSessionsPerRun because the two bound the
	// same list from two sides: that one says how many candidates a tick takes,
	// this one how many of them are in flight at once.
	//
	// THE UNIT IS THE SOURCE, NEVER THE CALL, and that is the whole shape of the
	// key rather than an implementation note. Inside one root session everything
	// stays strictly sequential, because the watermark of a run is only moved by
	// a COMPLETE batch prefix ("PROCESSED means reached a call",
	// distill_extract.go): two calls of one source in flight would either move a
	// watermark over material no call covered, or need a second state source to
	// remember which parts of the prefix are still open — and "es gibt keine
	// zweite Zustandsquelle" (135:42) is this arm's contract. Between two root
	// sessions none of that applies: their journal rows, their dedup ledgers and
	// their blocks are keyed on the root, so they share nothing but the tick's
	// own ceilings.
	//
	// DEFAULT 1 IS TODAY'S BEHAVIOUR EXACTLY, not "a pool of one": at 1 no
	// goroutine is started at all and the tick walks its candidates in the
	// calling goroutine, under the same recover and in the same order as before
	// this wave. Raising it is the operator's decision about their serving side,
	// which is where the number belongs — the arm cannot see how many parallel
	// requests the backend behind the digest role will take.
	//
	// WHAT IT COSTS ON THE CEILINGS is named rather than left to be measured
	// (§4.6.2's own posture): both spend axes count what has LANDED — the window
	// query over context_llm_log between ticks, the in-run GPU meter after each
	// call — so with N sources in flight up to N-1 calls can be paid for that no
	// ceiling had seen yet when they were licensed. That overshoot is bounded by
	// the concurrency, it does not grow with the backlog, and it is the same
	// class the guard already documents for its once-per-tick window read.
	//
	// The upper bound is DistillMaxConcurrency; V34 refuses both ends rather
	// than clamping, for the house reason (a value that renders as configured
	// and acts as something else).
	Concurrency int `key:"distill.concurrency" env:"CTX_DISTILL_CONCURRENCY" default:"1" mut:"hot" tenancy:"global-only"`

	// ── Selection (§4.3) ───────────────────────────────────────────────────
	//
	// RowsPerRead is the mandatory LIMIT on every read (§6.3 consequence 1).
	// It reaches the source as ctxcheckpoint.Options.MaxManifests — the cap on
	// how many manifest heads one Read considers — and it is the bound on the
	// CHEAP query of the pair: the checkpoint corpus grows without a retention
	// path, so the one read whose cost tracks the corpus rather than the
	// session must never be unbounded. The expensive query is bounded from the
	// other side, by the item cap Read takes as an argument.
	RowsPerRead int `key:"distill.rows_per_read" env:"CTX_DISTILL_ROWS_PER_READ" default:"400" mut:"hot" tenancy:"global-only"`
	// MinRowRunes drops rows without substance before they cost anything
	// (exit codes, "ok", empty tool answers). Measured, not guessed: the mean
	// tool row is ~2 183 chars, and the tool families under 200 runes are
	// exactly the ones whose answers carry no insight.
	MinRowRunes int `key:"distill.min_row_runes" env:"CTX_DISTILL_MIN_ROW_RUNES" default:"200" mut:"hot" tenancy:"global-only"`
	// MaxRowRunes is the HEAD cap per surviving row. Head, not tail: the
	// live distribution has max 54 998 at mean 2 183, and the outliers are
	// terminal dumps and entity listings whose value sits in the head
	// (command, first hits) and whose tail is repetition.
	//
	// Coupled to promptguard.BudgetDistill through V24 (validate.go) and
	// through the static gate TestDistillDefaultsFitPromptBudget: RowsPerCall
	// chunks of this many runes, each in its markup, plus the system prompt
	// with its rule must fit the budget (distillPromptWorstCase).
	MaxRowRunes int `key:"distill.max_row_runes" env:"CTX_DISTILL_MAX_ROW_RUNES" default:"4000" mut:"hot" tenancy:"global-only"`
	// RowsPerCall is the batch size, i.e. the UPPER BOUND of rows per LLM
	// call; promptguard.Assemble is the safety net that cuts earlier for
	// unusually long rows (§4.3 rule 6, "whichever hits first"). It is the
	// second input of the V24 budget coupling, which is what makes it a real
	// key with a test instead of a number in a comment.
	RowsPerCall int `key:"distill.rows_per_call" env:"CTX_DISTILL_ROWS_PER_CALL" default:"5" mut:"hot" tenancy:"global-only"`
	// DryRunDir is where the arm writes the DRY-RUN dump of the chunks its
	// selection kept, one file per run, while there is no LLM call and no block
	// write yet (wave A02-6).
	//
	// THE DUMP IS AN EGRESS CHANNEL, and the default is chosen against that
	// (§5 BA13). It carries exactly the material the credential detector did
	// NOT catch — label-adjacent hex runs, partial secrets next to [REDACTED],
	// paraphrases — for up to 165 MB of private session prose. The first draft
	// of the design put it under .project/, which is a git submodule with a
	// GitHub remote that is routinely pushed; the target therefore has to lie
	// OUTSIDE every git working copy, and the arm refuses one that does not
	// (a relative path and a path inside a working tree are both refused at
	// the point of use, not only in this validator's half).
	//
	// EMPTY TURNS THE PLAINTEXT DUMP OFF, and that is a supported setting
	// rather than a broken one: BA13's own resolution is that the auditability
	// argument runs primarily over the COUNTED figures and the chunk hashes —
	// both of which stay in the run journal and the dedup ledger — and that
	// plaintext is for an explicit operator request. An operator who wants the
	// numbers without the prose empties this key.
	DryRunDir string `key:"distill.dryrun_dir" env:"CTX_DISTILL_DRYRUN_DIR" default:"/var/lib/ctx/distill-dryrun" mut:"hot" tenancy:"global-only"`

	// InitialBackfillRows is the cold-start depth when a source is seen for
	// the first time and the journal derives watermark 0: the arm starts N
	// ARCHIVED ROWS OF THAT SESSION below its head. 0 (the default) = start at
	// the head, i.e. ignore the backlog — the honest default against a
	// multi-GB file whose whole history would otherwise enter the spend guard
	// in one run.
	//
	// The unit is ROWS OF THE SESSION, never an id delta: ids are a GLOBAL
	// autoincrement over every session of the same file (live: 307 sessions in
	// one file), so subtracting a row count from a global id yields a fraction
	// of N on interleaved sessions. The key says rows, so it must mean rows —
	// the semantics gate for this belongs to the reader wave (W03-2/§3.2).
	InitialBackfillRows int `key:"distill.initial_backfill_rows" env:"CTX_DISTILL_INITIAL_BACKFILL_ROWS" default:"0" mut:"hot" tenancy:"global-only"`

	// ── The call (§4.4) ────────────────────────────────────────────────────
	//
	// The call's LOCALITY is deliberately not a key of this group: distillCall
	// sets LocalOnly fixed true in code, and the whole argument for it lives
	// at that fixed value (events/distill_extract.go). The key this group used
	// to carry for it was retired without a successor (retired.go, second
	// vintage) — it could not lower the fixed value, so it was never a knob.
	//
	// CallTimeout is the default per-call wire timeout in seconds; a timeouts
	// entry on the serving backend row takes precedence, same relation
	// dream.temporal_timeout has.
	//
	// Derived from the two neighbours rather than set: graph_overview
	// .label_timeout is 90 s for a digest-role call of ~24 titles at 128
	// predict tokens. One distill batch carries up to BudgetDistill runes of
	// prefill (~13 333 tokens) and 640 predict tokens — several times the
	// label's work on both sides — so 180 s is twice the label ceiling and
	// still a fifth of the default interval, i.e. a hung call can never
	// outlast its own cadence.
	CallTimeout time.Duration `key:"distill.call_timeout" env:"CTX_DISTILL_CALL_TIMEOUT" default:"180" mut:"hot" tenancy:"global-only"`
	// NumPredict is the answer budget of one distill call, in tokens. A KEY and
	// not a constant, and the distinction is the group's own doctrine: the
	// number is a COST POLICY, never a security floor. The predecessor design
	// carried 640 as a Go constant; EA-8 settled on 512 as "enough for 4-6
	// insights with their quotes".
	//
	// 1536 SINCE A02-8c, AND THE CORRECTION IS THE MEASUREMENT EA-8 DID NOT
	// HAVE. A02-M2 ran the arm against spark-chat over a live excerpt: 51 of 97
	// calls stopped AT the ceiling (finish_reason="length", completion_tokens =
	// 512) and lost 243 complete insight objects with the broken envelope. What
	// that run could NOT show is the true need — a censored sample says nothing
	// above its own cap — so A02-8c replayed 20 of those recorded prompts
	// against the same endpoint with the cap raised out of the way: every one
	// came back "stop" and parsed, needing 438…1357 tokens (p50 699, p90 1158).
	// 1536 clears the measured maximum with ~13 % of head room; extrapolated
	// over the 97-call population the length quote falls from 47,3 % to 0 %.
	// The extrapolation validates itself — it reproduces 47,3 % where the run
	// measured 52,6 %.
	//
	// The ceiling does not buy tokens (generated tokens are what is paid), it
	// bounds the WORST CASE — and ~82 % of a call's cost is decode, so the
	// worst case is where the money is. Both sides of raising it are measured:
	// the AVERAGE call decodes ~29 % more (439 → 568 tokens, because answers now
	// finish instead of being cut), while the worst case goes from ~17 to ~42
	// GPU-s per call (§6.2 constants as A02-M2 remeasured them). Both stay far
	// inside distill.call_timeout; what an operator sees is fewer calls per
	// distill.spend_max_gpu_seconds window, against roughly twice the yield per
	// call. That the number CAN be corrected without a build is exactly why it
	// is a key — and it is also why the arm no longer DEPENDS on it being right:
	// since A02-8c a cut answer keeps the objects the model finished
	// (distillSalvage) instead of losing the call.
	NumPredict int `key:"distill.num_predict" env:"CTX_DISTILL_NUM_PREDICT" default:"1536" mut:"hot" tenancy:"global-only"`

	// ── The write path (§4.5) ──────────────────────────────────────────────
	//
	// Scope is the target scope of the insight blocks. EMPTY (the default) is
	// the INHERITANCE path — effectiveHomeScope over scheduler.home_scope,
	// like every other arm. "shared" is refused with 422 by V22 (validate.go),
	// fail-closed BEFORE operation: shared would be, in this one case, a
	// propagation path for foreign content across the tenant border.
	//
	// The key alone is not the whole guard, and the design is explicit about
	// why: it only validates what is EXPLICITLY set, never what is inherited.
	// The runtime half — the inherited path resolving to shared — is gate 5 of
	// the arm (skipped/scope_forbidden), built in W03-5.
	Scope string `key:"distill.scope" env:"CTX_DISTILL_SCOPE" default:"" mut:"hot" tenancy:"global-only"`
	// Category is the block category the insights are written to. It is also
	// half of the upsert identity (category, title, scope), so changing it
	// starts a new series rather than rewriting the old one.
	Category string `key:"distill.category" env:"CTX_DISTILL_CATEGORY" default:"session-insights" mut:"hot" tenancy:"global-only"`
	// BlockType is the block-type registry row every insight block is written
	// under. Explicit and not inherited from the classifier, because the type
	// decides three properties of the block that the arm itself cannot: whether
	// it is retrievable at all, whether it is retrievable UNDAMPED, and whether
	// the dedup guard may archive the very originals it quotes.
	//
	// Default "insight" — the derived layer's own type name (masterplan K3
	// shortened it from "session-insight"; derived.TypeInsight is the code-side
	// constant). A key rather than a constant for the reason distill.category
	// is one: the operator surface stays honest about what the arm writes, and
	// the validator keeps the value inside the derived layer instead of the key
	// being a way out of it.
	//
	// The value is normalized (trim + lower) and then checked against the
	// COMPILED registry: it must name a type, that type must not guard, must
	// not be full-pass, and may only be excluded if it belongs to the derived
	// layer. The exception exists because the derived types start excluded by
	// board decision E-4 until the visibility pilots flip them.
	BlockType string `key:"distill.block_type" env:"CTX_DISTILL_BLOCK_TYPE" default:"insight" mut:"hot" tenancy:"global-only"`
	// CheckpointCategory is where the arm LOOKS for the checkpoint manifest it
	// links its blocks to (metadata.manifest_id, §4.5). A neighbour's category,
	// not its own — hence a key: if that neighbour renames its default, this
	// follows without a code change. No hit is not an error; manifest_id stays
	// NULL and the block is written anyway (the distiller is the checkpoint's
	// neighbour, not its child).
	CheckpointCategory string `key:"distill.checkpoint_category" env:"CTX_DISTILL_CHECKPOINT_CATEGORY" default:"compaction-checkpoints" mut:"hot" tenancy:"global-only"`
	// MaxBlockRunes caps one insight block. 6 000 is above the ~1-1.5k
	// zettelkasten doctrine on purpose (decision E03-4): an insight block is an
	// EVIDENCE COLLECTION (claim plus quote per line), not one concept. E03-4
	// settled the number as revisable, which is exactly what a key is.
	//
	// ITS LOWER END IS TWO FLOORS, NOT ONE (wave W-L4). A shard above the first
	// carries a longer frame than shard 1: the title suffix " — Teil <n>" and
	// the chain line naming its predecessor, together ~133 runes at today's
	// title length. The smallest value at which a range can still grow is
	// therefore HIGHER for shard 2 than for shard 1, and in the band between the
	// two floors shard 1 takes an insight while none of its successors can. The
	// arm answers that band by RESTING — it refuses a hand-over whose successor
	// could place nothing, ends the run partial/budget and holds the material
	// back, so the range stands still (measured at 1 900 runes: one hand-over,
	// then no further block) and resumes the moment this key is raised. Before
	// that refusal the same band wrote ONE EMPTY SHARD PER TICK up to the chain
	// bound of 256, and a written block stays corpus. Nothing in the band is
	// lost; what it costs is one read plus the first blind call per tick, which
	// is C3-1's irreducible boundary and the spend guard's business.
	// At the default 6 000 no shard of any ordinal comes near either floor.
	MaxBlockRunes int `key:"distill.max_block_runes" env:"CTX_DISTILL_MAX_BLOCK_RUNES" default:"6000" mut:"hot" tenancy:"global-only"`
	// MaxBlocksPerRoot is the shard cap of amendment C4-2 A.4 (b): how many
	// blocks ONE (root, watermark_from) range may grow to. Since wave W-L2 a
	// full block hands over to the next shard instead of ending the run, so
	// MaxBlockRunes bounds one BLOCK and no longer the layer — this key is the
	// only thing that bounds the chain itself.
	//
	// 0 IS "NO CAP", NEVER "NO BLOCKS", exactly like SpendMaxCalls' 0 is the
	// guard off and not a zero budget, and it is the default because decision
	// E5-2 says the layer "öffnet sich mit dem Material". The cost brake lives
	// in the spend guard, which counts GPU seconds; a block-count cap cannot see
	// cost and would brake the productive roots first (A.8 einwand 2). V25
	// refuses the negative for the house reason: it renders as a configured size
	// while acting as an off-switch.
	//
	// It is a NOT-AUS, not a steering knob, and E-7 applies to whoever sets it:
	// at the 6-9 shards per range the backfill projection expects (A.7 b) a cap
	// has to sit far above that to never bind in ordinary operation — A.4 (b)
	// names 64 as the smallest number that does, not 10.
	//
	// WHAT BINDING LOOKS LIKE, because a not-aus that binds should be recognised
	// rather than guessed: at run start the arm answers skipped/budget and reads
	// nothing; mid-run it answers partial/budget and HOLDS the material back —
	// the chunks whose insights found no shard stay out of the dedup ledger and
	// the watermark does not advance over them. Such a range then repeats that
	// answer on every tick until the cap is raised. Nothing is lost, and nothing
	// progresses either.
	//
	// A HOLDING TICK IS FREE ONLY WHERE max_block_runes CARRIES AN INSIGHT. Above
	// that threshold the rune meter refuses the next call before it is paid for,
	// so the tick costs a read and nothing else. Below it — a cap under the yield
	// of one blind first call — the batch is re-read and re-bought every tick
	// (measured: 20 ticks, 20 calls, no claim, at 1 800 runes). That is C3-1's
	// irreducible first-call boundary and not a property of this key: the
	// uncapped run pays the same rate on the same material, and the backstop is
	// the spend guard, which counts GPU seconds.
	//
	// IT IS ALSO THE KEY TO THE CHAIN'S UNCONDITIONAL BOUND. Reading a range,
	// walking its title chain and writing it are all bounded at 256 shards even
	// with this key at 0; setting it ABOVE 256 raises all three together, so a
	// range that legitimately needs a longer chain is a settings change rather
	// than a deletion.
	//
	// The name says "per root", the axis is the RANGE. That is the amendment's
	// own use of it (A.3 a makes it the search bound of the ascending probe over
	// distillBlockTitle(root, wm, n), which is per (root, watermark_from)), and
	// it is the only reading that does not turn the not-aus into a regular
	// brake: a cap over ALL ranges of a root would silence a root permanently as
	// soon as its watermark had moved often enough, which is the deadlock W-L2
	// exists to end.
	MaxBlocksPerRoot int `key:"distill.max_blocks_per_root" env:"CTX_DISTILL_MAX_BLOCKS_PER_ROOT" default:"0" mut:"hot" tenancy:"global-only"`
	// BlockSensitivity is the sensitivity stamped on every insight block, and
	// the only lever over the block's LIFE CYCLE (§5.5, bruch path B11): every
	// later consumer — embed backfill, dream, digest, query synthesis — derives
	// its required trust from the block's sensitivity, and none of them sets
	// LocalOnly. Without an explicit value the write would fall back to the DDL
	// default, which is the shape in which a forgotten assignment goes silent.
	//
	// Default "credentials" per decision E03-7 (operator: "configurable,
	// default: like credentials"). That is the deliberate deviation from the
	// design's "personal": it closes the no-credentials external egress path.
	// It does NOT close a full-trust external row — the design says so plainly
	// (§5.5: no sensitivity value excludes both live external rows), and the
	// remaining path is the documented exception the W03-9 egress gate carries,
	// not a claim this key makes.
	//
	// Hard floor "internal", enforced by V23: "public" is a 422. NOT
	// guard:"sensitivity-downgrade" — the floor already fails closed at the
	// bottom, and the guard would additionally turn the legitimate
	// credentials -> personal move into a confirm dance, which the wave gate
	// explicitly requires to be a plain accept.
	BlockSensitivity backends.Sensitivity `key:"distill.block_sensitivity" env:"CTX_DISTILL_BLOCK_SENSITIVITY" default:"credentials" mut:"hot" tenancy:"global-only"`

	// ── The substance floor (§4.4, wave C5-E) ──────────────────────────────
	//
	// NoveltyFloor is the per-claim minimum of derived.Adequacy's `novelty` —
	// the share of a claim's tokens that do NOT stand in the quote it cites.
	// A claim below it is discarded in the write path instead of written, and
	// the discard is counted in distill_run.rej_novelty (migration 151).
	//
	// WHY THIS IS A KEY AND THE GOODHART THRESHOLDS ARE NOT. derived's own
	// comment refuses a config key for GoodhartMinNovelty in as many words: "a
	// gate whose threshold is a settings write is not a gate (W19)". That
	// refusal is about the REPORT's verdict — the instrument by which the arm
	// is judged, which an operator must not be able to soften. This key is the
	// opposite direction: it makes the write path STRICTER than the report's
	// verdict, and its 0 does not soften a verdict but restores the behaviour
	// every measurement so far ran under. The report keeps judging at
	// GoodhartMinNovelty either way.
	//
	// DEFAULT 0,15 IS derived.GoodhartMinNovelty, deliberately and not by
	// coincidence: the report's below_floor_share counts exactly the claims
	// this floor discards, so the gate and the instrument measure ONE border
	// rather than two. The coupling is pinned by a test rather than left to
	// this sentence (distill_c5e_test.go), because a struct tag cannot carry a
	// constant. Wave C5-A-M measured what that border holds on the root stand:
	// p10 = 0,0385, 27,1 % of published claims below 0,15 and 5,85 % at exactly
	// 0 — verbatim quote copies that every one of G1-G7 passes, because each of
	// them is a perfectly anchored citation (adequacy.go: "G0-G7 cannot catch
	// that").
	//
	// 0 IS THE DOCUMENTED OFF-SWITCH, the same reading distill.retention_days
	// and the two spend ceilings give their own zero: the floor is not applied,
	// the counter stays 0, and the arm behaves exactly as it did before this
	// wave. It is fail-safe in the direction that matters — an unset value
	// yields the registry default and therefore the floor, and only an explicit
	// 0 turns it off.
	//
	// The upper bound is 1 and V33 refuses anything above it: novelty is a
	// share of a token set, so a floor above 1 rejects every claim the arm
	// ever produces while the settings surface keeps rendering it as a
	// threshold — the "renders as configured, acts as an off-switch" class this
	// file refuses everywhere else, here in its sharpest form (it would not
	// disable the arm, it would silently empty it).
	//
	// Hot like the rest of the group: the arm resolves it into the tick's
	// snapshot (distillCallOpts), so a change reaches the next tick and never
	// the one in flight.
	NoveltyFloor float64 `key:"distill.novelty_floor" env:"CTX_DISTILL_NOVELTY_FLOOR" default:"0.15" mut:"hot" tenancy:"global-only"`

	// ── The spend guard (§4.6) ─────────────────────────────────────────────
	//
	// The division of labor is explicit and taken from the reference
	// implementation: BREAKER = failures, GUARD = success without an end.
	//
	// SpendWindow is the window the guard counts calls in, in seconds. 1 h sits
	// well below the measured compaction distance (~2 h 27 min), so two healthy
	// generations never fall into the same window.
	SpendWindow time.Duration `key:"distill.spend_window" env:"CTX_DISTILL_SPEND_WINDOW" default:"3600" mut:"hot" tenancy:"global-only"`
	// SpendMaxCalls is the call ceiling inside that window, counted DURABLY
	// over context_llm_log rather than in process — a restart loop is the one
	// state in which an in-process window would be blind.
	//
	// 40: one generation is ~25 calls, plus head room for a second in the same
	// window. Whoever produces a THIRD compacts every 20 minutes, which is a
	// loop and not a rhythm, and withdrawal is the right answer there.
	//
	// 0 is the documented KILL SWITCH — guard off, effective from the next
	// tick, because the snapshot is re-read per iteration. Negative is not a
	// second off-switch but a value that renders as configured while acting as
	// off, so V25 rejects it.
	SpendMaxCalls int `key:"distill.spend_max_calls" env:"CTX_DISTILL_SPEND_MAX_CALLS" default:"40" mut:"hot" tenancy:"global-only"`
	// SpendMaxGPUSeconds is the SHARP half of the same window, and it exists
	// because the call axis cannot see the cost it is supposed to cap (NA-12):
	// at the measured 38,92 ms per output token a 640-token answer costs ten
	// times a 64-token one, and the call window counts both as 1. A guard that
	// cannot see the expensive axis bewacht the wrong one, so the two run side
	// by side — the call ceiling as the coarse second deck, this one as the
	// ceiling that actually binds (EA-2).
	//
	// 240 GPU-seconds per window is the PROPORTIONALITY statement of §4.6.1 in
	// a number: the largest single consumer measured over 24 h is dream-eval at
	// 5 642 GPU-s (5 642 / 24 = 235 GPU-s per hour), and the distiller is
	// Veredelung next to a product that already runs. It may therefore reach —
	// never exceed — today's biggest background consumer. At the §6.2 cost band
	// that is 24 calls per hour at the cheap end and 7 at the expensive one,
	// against a call ceiling of 40 that stands unchanged: whichever axis binds
	// first is the one that describes the real load.
	//
	// Counted in whole seconds against a millisecond column on purpose: the
	// operator's unit here is "how much of the GPU hour does this arm get", and
	// a millisecond key would render six digits for a question asked in dozens.
	//
	// 0 is the kill switch of THIS axis alone, exactly like spend_max_calls is
	// of its own — both at 0 is the guard off, and V25 refuses the negative
	// that would render as a configured budget while acting as an off-switch.
	SpendMaxGPUSeconds int `key:"distill.spend_max_gpu_seconds" env:"CTX_DISTILL_SPEND_MAX_GPU_SECONDS" default:"240" mut:"hot" tenancy:"global-only"`
	// SpendBackoff is how long a source rests after tripping the budget, in
	// seconds. 2 h spans a typical compaction distance: a loop is braked
	// effectively, a healthy rhythm loses at most one generation — and that one
	// is not lost but POSTPONED, because the watermark stays put and the next
	// run picks the range up.
	SpendBackoff time.Duration `key:"distill.spend_backoff" env:"CTX_DISTILL_SPEND_BACKOFF" default:"7200" mut:"hot" tenancy:"global-only"`
	// BreakerFailures is how many consecutive failures open the in-process
	// circuit breaker per backend. 3, not the reference implementation's 2: a
	// failed attempt here is consequence-free (the arm is fail-open), and the
	// evidence gate produces an additional legitimate failure class ("the model
	// returned only unsupported insights"), so 2 would be too sharp.
	BreakerFailures int `key:"distill.breaker_failures" env:"CTX_DISTILL_BREAKER_FAILURES" default:"3" mut:"hot" tenancy:"global-only"`
	// BreakerCooldown is how long an open breaker rests, in seconds. Exactly
	// one interval, and the number carries a statement: after a failure series
	// the NEXT tick is skipped and the one after it is a real attempt. (The
	// first draft wrote 10 min "rounded up to a multiple of the interval" —
	// 10 is not a multiple of 15, so the reason was empty.)
	BreakerCooldown time.Duration `key:"distill.breaker_cooldown" env:"CTX_DISTILL_BREAKER_COOLDOWN" default:"900" mut:"hot" tenancy:"global-only"`

	// ── Retention (§6.2) ───────────────────────────────────────────────────
	//
	// The BLOCKS get no retention on purpose — they are knowledge, not
	// telemetry, and live under the ordinary guard/archive regime. These two
	// keys cover the arm's own bookkeeping, both as one line in the 6 h janitor
	// bundle, both with the recall_check no-op semantics: 0 keeps forever.
	//
	// RetentionDays is the run journal's horizon.
	RetentionDays int `key:"distill.retention_days" env:"CTX_DISTILL_RETENTION_DAYS" default:"90" mut:"hot" tenancy:"global-only"`
	// SeenRetentionDays is the cross-run dedup ledger's horizon — shorter,
	// because a content hash is only useful for as long as the same output
	// keeps coming back.
	SeenRetentionDays int `key:"distill.seen_retention_days" env:"CTX_DISTILL_SEEN_RETENTION_DAYS" default:"30" mut:"hot" tenancy:"global-only"`
}

// GatewayConfig is the OpenAI-compatible gateway (/v1, /v2; design/02 §3.3,
// prefix gateway.* per masterplan K3; wave W02-02). Every key is hot — the
// gateway reads one snapshot per request through the getter cmd/ctxd builds
// over GatewaySettings — and global-only: one gateway per process, one
// memory budget, one set of caps (the fail-closed default for new keys).
//
// Enabled is the one flag (K3). Off (the default, and in production until the
// release wave W06-20, masterplan §3.2 duty 1) every /v1 and /v2 request gets
// the same OpenAI 404 BEFORE authentication: no oracle on keys, no database
// work (K4). The checks come with the keys (V38, V39), not with their later
// consumers — a check added after a key is configurable would be added
// against values already in use (precedent validateDistill).
//
// The tenant-alias ceiling is one key per dimension
// (gateway.tenant_alias_ceiling.*) instead of the design's single JSON object:
// the registry has no object type, and a new field type would need a parser,
// a typeNames entry (the settings UI dispatches widgets on it — API
// contract) and an env form, while one int/seconds key per dimension reuses
// the typed parsers, the generic sign walks (V17, V35) and the per-key
// settings audit.
type GatewayConfig struct {
	//
	// guard:"federation-ingress" (F-W8, design/04 §7.2 no. 1): the settings
	// write that would turn it on is a 409 while the router's federation
	// ingress (the LoopGuard in front of the model groups) is not
	// registered, and the boot refuses an effective true without it.
	Enabled bool `key:"gateway.enabled" env:"CTX_GATEWAY_ENABLED" default:"false" mut:"hot" guard:"federation-ingress" tenancy:"global-only"`

	// MaxRequestBytes is the strict body cap of the gateway (stage 3,
	// handler.MaxBodySizeStrictWith): a declared longer body is a 413 before
	// the handler runs. 8 MiB ≈ a 262k-token prompt without JSON escaping.
	MaxRequestBytes int `key:"gateway.max_request_bytes" env:"CTX_GATEWAY_MAX_REQUEST_BYTES" default:"8388608" mut:"hot" parse:"strict" tenancy:"global-only"`
	// InflightBudget is the process-wide sum of all running gateway
	// reservations — request share (3 × body) plus what each route books
	// past it (§4.2.1, the routes' ledgers); past it a request is refused
	// at once with 503 server_overloaded (B9: an OOM kill takes every
	// pipeline — the container limit and GOMEMLIMIT sit above it). Must
	// hold one request at every cap of every route and class (V39), or
	// such a request could never be admitted. 512 MiB (RC-D C8, bau report
	// RCD-c8-hardening-S1 §Budget): 256 MiB held 31 non-streamed or 63
	// streamed small requests at once, 512 MiB holds 63 / 127.
	InflightBudget int `key:"gateway.inflight_budget" env:"CTX_GATEWAY_INFLIGHT_BUDGET" default:"536870912" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ScanMaxRequestBytes is the largest body the sensitivity scan reads
	// (RC-D C8): a request to an alias below credentials whose body is
	// longer gets 413 request_too_large before the scan — no scan booking
	// (23 × the body + 128 KiB + its nesting state), no scan, no meter
	// admission, no wire call. An alias at credentials is not scanned and
	// takes bodies up to max_request_bytes. Above max_request_bytes it has
	// no effect (the body cap refuses first): the effective scan cap is the
	// smaller of the two (oai.EffectiveScanCap), V58 only refuses 0.
	ScanMaxRequestBytes int `key:"gateway.scan_max_request_bytes" env:"CTX_GATEWAY_SCAN_MAX_REQUEST_BYTES" default:"2097152" mut:"hot" parse:"strict" tenancy:"global-only"`
	// MaxResponseBytes caps the read of one non-streamed upstream body; the
	// response reserve of a non-stream call is twice this. At most
	// httpx.MaxResponseBytes (V39), the transport-wide cap it narrows.
	MaxResponseBytes int `key:"gateway.max_response_bytes" env:"CTX_GATEWAY_MAX_RESPONSE_BYTES" default:"4194304" mut:"hot" parse:"strict" tenancy:"global-only"`
	// MaxStreamFrameBytes caps one SSE frame relayed on /v1; the response
	// reserve of a stream is twice this. At most 4 MiB (V39), the internal
	// frame cap of the stream reader (llm/stream.go maxSSEFrameBytes).
	MaxStreamFrameBytes int `key:"gateway.max_stream_frame_bytes" env:"CTX_GATEWAY_MAX_STREAM_FRAME_BYTES" default:"1048576" mut:"hot" parse:"strict" tenancy:"global-only"`
	// EmbeddingMaxFloats is the ceiling of max_inputs × native_dims per
	// embedding alias (1048576 floats = 4 MiB of float32).
	EmbeddingMaxFloats int `key:"gateway.embedding_max_floats" env:"CTX_GATEWAY_EMBEDDING_MAX_FLOATS" default:"1048576" mut:"hot" parse:"strict" tenancy:"global-only"`

	// StreamCommitGrace is the latest header commit of a stream, measured
	// from handler entry; at most 50 s (V39) so it stays under a typical
	// 60 s proxy idle timeout. The stream route clamps it per request to
	// [dispatch.external_max_wait + 5 s, 50 s] (design/02 §4.7, W02-08;
	// oai.StreamCommitDistance/StreamCommitGraceCeiling mirror the bounds)
	// and logs a throttled WARN when it does; the commit never comes before
	// the admission (masterplan K7). V43 keeps external_max_wait <= 45 s, so
	// the lower bound never exceeds the ceiling.
	StreamCommitGrace time.Duration `key:"gateway.stream_commit_grace" env:"CTX_GATEWAY_STREAM_COMMIT_GRACE" default:"40" mut:"hot" tenancy:"global-only"`
	// KeepaliveInterval spaces the ": keepalive" comments of a committed
	// stream in silence.
	KeepaliveInterval time.Duration `key:"gateway.keepalive_interval" env:"CTX_GATEWAY_KEEPALIVE_INTERVAL" default:"15" mut:"hot" tenancy:"global-only"`
	// ClientWriteWindow is the rolling write deadline per frame after the
	// commit: a client that stops reading is cut off and its lease freed.
	ClientWriteWindow time.Duration `key:"gateway.client_write_window" env:"CTX_GATEWAY_CLIENT_WRITE_WINDOW" default:"30" mut:"hot" tenancy:"global-only"`
	// StreamRelayBufferBytes is the bounded buffer between a /v1 stream's
	// upstream reader and its client writer (A03-W10, design/03 §4.10 no. 1):
	// the lease ends at the upstream's end, the client drains from the
	// buffer; a stream whose client falls this far behind is cut with an
	// error frame. Booked in the request's ledger before it is allocated, once
	// per stream; it joins the stream's response share of V39 (2 ×
	// max_stream_frame_bytes + this) and must hold one frame at the frame cap.
	StreamRelayBufferBytes int `key:"gateway.stream_relay_buffer_bytes" env:"CTX_GATEWAY_STREAM_RELAY_BUFFER_BYTES" default:"2097152" mut:"hot" parse:"strict" tenancy:"global-only"`
	// StreamMinDrainRate and StreamMinDrainWindow are the slowest drain a
	// /v1 stream's client may keep up while the stream has frames waiting for
	// it (A03-W10, design/03 §4.10 no. 1): fewer than rate × window bytes in a
	// window ⇒ the stream is cut. They complement client_write_window, which
	// only catches a client that reads nothing at all.
	StreamMinDrainRate   int           `key:"gateway.stream_min_drain_rate" env:"CTX_GATEWAY_STREAM_MIN_DRAIN_RATE" default:"1024" mut:"hot" parse:"strict" tenancy:"global-only"`
	StreamMinDrainWindow time.Duration `key:"gateway.stream_min_drain_window" env:"CTX_GATEWAY_STREAM_MIN_DRAIN_WINDOW" default:"30" mut:"hot" parse:"strict" tenancy:"global-only"`
	// RequestTimeout is the stream fallback of the per-role LLM timeout
	// (= webchat.llm_timeout's default).
	RequestTimeout time.Duration `key:"gateway.request_timeout" env:"CTX_GATEWAY_REQUEST_TIMEOUT" default:"900" mut:"hot" tenancy:"global-only"`
	// RequestDeadline is the whole budget of a non-streamed request from
	// handler entry. Below 600 s (V39), the OpenAI SDKs' default timeout:
	// at or above it the SDK gives up and retries the whole request while
	// the first one still runs.
	RequestDeadline time.Duration `key:"gateway.request_deadline" env:"CTX_GATEWAY_REQUEST_DEADLINE" default:"540" mut:"hot" tenancy:"global-only"`

	// DefaultMaxTokens is the fallback max_tokens when neither the client
	// nor the alias sets one.
	DefaultMaxTokens int `key:"gateway.default_max_tokens" env:"CTX_GATEWAY_DEFAULT_MAX_TOKENS" default:"4096" mut:"hot" tenancy:"global-only"`
	// MaxOutputTokensCeiling is the hard ceiling of every effective
	// max_tokens, independent of alias and backend-row caps (a row without
	// a cap means unlimited).
	MaxOutputTokensCeiling int `key:"gateway.max_output_tokens_ceiling" env:"CTX_GATEWAY_MAX_OUTPUT_TOKENS_CEILING" default:"32768" mut:"hot" parse:"strict" tenancy:"global-only"`

	TenantAliasCeiling GatewayTenantAliasCeiling
	// ExportableRoles are the roles whose operator rows (_global or unscoped
	// backends) a TENANT alias's chain may reach — the export filter of
	// design/02 §4.4.2, §4.4.3 no. 3 (Finding 8b): for a tenant alias whose
	// role is not listed the chain drops every such row, so a tenant-admin
	// cannot reach an operator row (openrouter with the operator's key, say)
	// the server admin has not exported. Default empty: a tenant alias
	// reaches only its own tenant's rows. _global aliases are not filtered.
	ExportableRoles RoleList `key:"gateway.exportable_roles" env:"CTX_GATEWAY_EXPORTABLE_ROLES" default:"" mut:"hot" tenancy:"global-only"`

	// RelayUpstream4xxMessages: off (default, fail-closed) a client sees only
	// ctx's own error texts; on, a sanitized upstream 4xx text (E-02-5).
	RelayUpstream4xxMessages bool `key:"gateway.relay_upstream_4xx_messages" env:"CTX_GATEWAY_RELAY_UPSTREAM_4XX_MESSAGES" default:"false" mut:"hot" tenancy:"global-only"`
	// RetryAfterJitter widens a saturation hint: retry-after-ms = hint ×
	// U[1, 1 + jitter] ("treat it as a minimum and add a small random
	// delay"). Range [0, 1] (V39).
	RetryAfterJitter float64 `key:"gateway.retry_after_jitter" env:"CTX_GATEWAY_RETRY_AFTER_JITTER" default:"0.5" mut:"hot" tenancy:"global-only"`

	// The model-key door (handler.ModelAuth, design/01 §4.2, §4.9; wave
	// W01-6). All four are security limits of an unauthenticated path and
	// parse-strict; V40 checks them.
	//
	// AuthFailureLimit is the number of failed checks per (client address
	// prefix — IPv4 /32, IPv6 /64 — , key-hash prefix) inside one
	// AuthFailureWindow after which that pair gets 429 rate_limit_exceeded
	// without a database query. The pair, not the address, is the key: a
	// stale key behind a shared address locks only itself (B27).
	AuthFailureLimit int `key:"gateway.auth_failure_limit" env:"CTX_GATEWAY_AUTH_FAILURE_LIMIT" default:"30" mut:"hot" parse:"strict" tenancy:"global-only"`
	// AuthFailureWindow is the fixed window of that count, from the pair's
	// first failure; it is also the longest Retry-After of the lock.
	AuthFailureWindow time.Duration `key:"gateway.auth_failure_window" env:"CTX_GATEWAY_AUTH_FAILURE_WINDOW" default:"60" mut:"hot" parse:"strict" tenancy:"global-only"`
	// AuthProbeRate is the global token bucket (burst = rate, refill = rate
	// per second) a key hash without a successful check needs a token from
	// before it may reach ctx_model_auth; empty ⇒ 503 auth_overloaded. Known
	// keys pass without a token, so a forgery flood cannot lock them out
	// (B18, B26).
	AuthProbeRate int `key:"gateway.auth_probe_rate" env:"CTX_GATEWAY_AUTH_PROBE_RATE" default:"50" mut:"hot" parse:"strict" tenancy:"global-only"`
	// AuthDBConcurrency caps the concurrent ctx_model_auth calls — the door's
	// share of the 20-connection pool; ctx's own database work keeps the
	// rest under any flood. Below the pool size (V40).
	AuthDBConcurrency int `key:"gateway.auth_db_concurrency" env:"CTX_GATEWAY_AUTH_DB_CONCURRENCY" default:"4" mut:"hot" parse:"strict" tenancy:"global-only"`

	// InflightSweepInterval is the period of the periodic sweep of the
	// door's in-flight registry (design/01 §4.2; wave W01-8): one query
	// ctx_model_auth_live($ids) over the key IDs of every /v1 request this
	// process is running, whatever their number. It is the second line
	// behind the NOTIFY channel ctx_model_access_write (migration 165) and
	// the backlog sweep after a listener reconnect: a revoked or expired key
	// whose notification was lost ends its running requests within one
	// interval at the latest. A failing sweep ends nothing (a throttled
	// WARN). Parse-strict like the door's other limits; at least 1 s (V49).
	InflightSweepInterval time.Duration `key:"gateway.inflight_sweep_interval" env:"CTX_GATEWAY_INFLIGHT_SWEEP_INTERVAL" default:"30" mut:"hot" parse:"strict" tenancy:"global-only"`

	// The telemetry of the /v1 rows and the model groups' access log
	// (design/06 §4.6, masterplan K10; wave W06-9).
	//
	// BodyLogging is the one body policy of /v1 rows in context_llm_log:
	// none (default) stores no body (''), errors stores the serialized
	// request and response only on rows with an error, full on every row,
	// each capped at 64 KiB. Every row is slimmed as for a tenant without
	// devmode, so a credentials-class row stays sealed under every policy.
	// V43: trim + lower, empty reads as none, an unknown name aborts boot /
	// fails the settings write.
	BodyLogging string `key:"gateway.body_logging" env:"CTX_GATEWAY_BODY_LOGGING" default:"none" mut:"hot" tenancy:"global-only"`
	// AccessLog writes one INFO line "gateway request" per successful
	// request of the model groups (identities, op, alias, status, tokens,
	// timings — no label, no content). Refusals are never logged per
	// request: they are counted per (consumer, reason) and logged as one
	// WARN line per minute, whatever this key says.
	AccessLog bool `key:"gateway.access_log" env:"CTX_GATEWAY_ACCESS_LOG" default:"true" mut:"hot" tenancy:"global-only"`

	// The per-consumer meter L0 of the model API (design/06 §4.2, §4.11;
	// wave W06-10): one GCRA bucket for requests and one for tokens per
	// minute per (model consumer, op). Until the limits rows of W06-15 these
	// defaults are every consumer's limits. A reservation above TPM is
	// charged at TPM and the rest settles as debt (B-06-28), so TPM never
	// refuses a large request for good. V47: each int >= 1 (0 would refuse
	// every request), negatives are V35's; parse-strict — a typo'd limit
	// must not fall back to a default silently.
	//
	// ChatRPMDefault / ChatTPMDefault: chat requests and tokens per minute
	// (E-06-2).
	ChatRPMDefault int `key:"gateway.chat_rpm_default" env:"CTX_GATEWAY_CHAT_RPM_DEFAULT" default:"30" mut:"hot" parse:"strict" tenancy:"global-only"`
	ChatTPMDefault int `key:"gateway.chat_tpm_default" env:"CTX_GATEWAY_CHAT_TPM_DEFAULT" default:"60000" mut:"hot" parse:"strict" tenancy:"global-only"`
	// EmbedRPMDefault / EmbedTPMDefault: embedding requests and tokens per
	// minute; TPM above the OpenAI request maximum of 300 000 tokens, so a
	// spec-maximal batch fits a fresh minute.
	EmbedRPMDefault int `key:"gateway.embed_rpm_default" env:"CTX_GATEWAY_EMBED_RPM_DEFAULT" default:"120" mut:"hot" parse:"strict" tenancy:"global-only"`
	EmbedTPMDefault int `key:"gateway.embed_tpm_default" env:"CTX_GATEWAY_EMBED_TPM_DEFAULT" default:"500000" mut:"hot" parse:"strict" tenancy:"global-only"`
	// RerankRPMDefault / RerankTPMDefault: rerank requests and tokens per
	// minute (conservative until the first measurement).
	RerankRPMDefault int `key:"gateway.rerank_rpm_default" env:"CTX_GATEWAY_RERANK_RPM_DEFAULT" default:"60" mut:"hot" parse:"strict" tenancy:"global-only"`
	RerankTPMDefault int `key:"gateway.rerank_tpm_default" env:"CTX_GATEWAY_RERANK_TPM_DEFAULT" default:"200000" mut:"hot" parse:"strict" tenancy:"global-only"`
	// TPMReserveDefault is the completion share of a chat reservation when
	// the client names no max_tokens / max_completion_tokens; the effective
	// max_tokens (alias and ceiling clamp) caps it.
	TPMReserveDefault int `key:"gateway.tpm_reserve_default" env:"CTX_GATEWAY_TPM_RESERVE_DEFAULT" default:"1024" mut:"hot" parse:"strict" tenancy:"global-only"`
	// XUReserveRatio is r (E-06-15): a bulk-lane (XB) request is admitted
	// only up to the share 1 − r of each bucket, so the urgent lane (XU) of
	// the same consumer keeps a quarter of it by default. Range [0, 1) (V47).
	XUReserveRatio float64 `key:"gateway.xu_reserve_ratio" env:"CTX_GATEWAY_XU_RESERVE_RATIO" default:"0.25" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ConsumerConcurrencyDefault is C, the meter's L1 (wave W06-11,
	// design/06 §4.2, §4.11): the requests per model consumer and op that may
	// be open at once, waiting in the dispatcher's queue or running; one more
	// is 429 concurrency_limit_exceeded with Retry-After 1 s. The bulk lane
	// holds at most max(1, ⌊C·(1 − xu_reserve_ratio)⌋) of them, so at the
	// default 2 the urgent lane keeps one; at 1 there is no urgent reserve.
	// Until the limits rows of W06-15 the default holds for every consumer.
	// V48: >= 1 (L1 is never unbounded, design/04 R-06-4) and, while
	// dispatch.external_queue_per_consumer caps the queue, at most that cap.
	ConsumerConcurrencyDefault int `key:"gateway.consumer_concurrency_default" env:"CTX_GATEWAY_CONSUMER_CONCURRENCY_DEFAULT" default:"2" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ChatDailyTokensDefault / EmbedDailyTokensDefault /
	// RerankDailyTokensDefault are the tokens per model consumer and UTC
	// day of each op (wave W06-13, design/06 §4.11, E-06-2): chat 2 M ≈ 36 %
	// of the measured own load per consumer, embed 20 M (its own process),
	// rerank 5 M (conservative until the first measurement). Over it 429
	// insufficient_quota until 00:00 UTC. V50: >= 1.
	ChatDailyTokensDefault   int `key:"gateway.chat_daily_tokens_default" env:"CTX_GATEWAY_CHAT_DAILY_TOKENS_DEFAULT" default:"2000000" mut:"hot" parse:"strict" tenancy:"global-only"`
	EmbedDailyTokensDefault  int `key:"gateway.embed_daily_tokens_default" env:"CTX_GATEWAY_EMBED_DAILY_TOKENS_DEFAULT" default:"20000000" mut:"hot" parse:"strict" tenancy:"global-only"`
	RerankDailyTokensDefault int `key:"gateway.rerank_daily_tokens_default" env:"CTX_GATEWAY_RERANK_DAILY_TOKENS_DEFAULT" default:"5000000" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ConsumerMonthlyTokensDefault / ConsumerDailyRequestsDefault are the
	// tokens per UTC month and the requests per UTC day per model consumer
	// and op; 0 (the default) = unbounded — the day budget and the requests
	// per minute bound already (design/06 §4.11). V35: >= 0.
	ConsumerMonthlyTokensDefault int `key:"gateway.consumer_monthly_tokens_default" env:"CTX_GATEWAY_CONSUMER_MONTHLY_TOKENS_DEFAULT" default:"0" mut:"hot" parse:"strict" tenancy:"global-only"`
	ConsumerDailyRequestsDefault int `key:"gateway.consumer_daily_requests_default" env:"CTX_GATEWAY_CONSUMER_DAILY_REQUESTS_DEFAULT" default:"0" mut:"hot" parse:"strict" tenancy:"global-only"`
	// TenantEnvelopeFactor / InstanceEnvelopeFactor scale the consumer
	// budgets of an op to its envelopes (design/06 §4.3, B-06-6): a tenant's
	// consumers together use at most factor × the consumer budget per op
	// (chat 10 M/day at the defaults), all consumers of the instance at most
	// instance factor × it (chat 20 M/day ≈ 3.6 × the measured own load).
	// Both count consumer tokens only; until the limits rows of W06-15 the
	// factors hold for every tenant. V50: >= 1.
	TenantEnvelopeFactor   float64 `key:"gateway.tenant_envelope_factor" env:"CTX_GATEWAY_TENANT_ENVELOPE_FACTOR" default:"5" mut:"hot" parse:"strict" tenancy:"global-only"`
	InstanceEnvelopeFactor float64 `key:"gateway.instance_envelope_factor" env:"CTX_GATEWAY_INSTANCE_ENVELOPE_FACTOR" default:"10" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ConsumerAllowExternalDefault lets a model consumer's chains keep the
	// billable rows that report their cost (openrouter) while its monthly
	// cost budget lasts (wave W06-14, design/06 §4.3, §4.5, E-06-14). Off
	// by default: a consumer reaches the local and lan rows and the ctx
	// peers only. Rows that report no cost stay closed either way (no source
	// for allow_unmetered_external before W06-15).
	ConsumerAllowExternalDefault bool `key:"gateway.consumer_allow_external_default" env:"CTX_GATEWAY_CONSUMER_ALLOW_EXTERNAL_DEFAULT" default:"false" mut:"hot" tenancy:"global-only"`
	// ConsumerMonthlyCostUSDDefault is the provider-reported cost per model
	// consumer, op and UTC month (W06-14): once used up, the cost-reporting
	// rows drop from the consumer's chains (a degrade, never a 429); the
	// tenant envelope's is gateway.tenant_envelope_factor × it. The budget
	// only matters with the permission above. V51: > 0, finite — no 0
	// sentinel (B-06-20).
	ConsumerMonthlyCostUSDDefault float64 `key:"gateway.consumer_monthly_cost_usd_default" env:"CTX_GATEWAY_CONSUMER_MONTHLY_COST_USD_DEFAULT" default:"1.0" mut:"hot" parse:"strict" tenancy:"global-only"`
	// SoftRatio is the warning share of the day and month budgets (wave
	// W06-18, design/06 §4.11): an admitted /v1 request that brings a bounded
	// budget dimension of its consumer, tenant envelope or instance envelope
	// to at least this share of its limit carries the response header
	// x-ctx-quota-warning, and the first such request of a consumer, op,
	// dimension and window writes one soft_limit event (consumer_usage in
	// the audit trail). 0 = off. Range [0, 1) (V54).
	SoftRatio float64 `key:"gateway.soft_ratio" env:"CTX_GATEWAY_SOFT_RATIO" default:"0.8" mut:"hot" parse:"strict" tenancy:"global-only"`

	// Consumers is the administration of model consumers and their keys
	// (/api/manage model-consumer-* and model-key-*, wave W01-5).
	Consumers GatewayConsumersConfig
}

// FederationConfig is the federation policy between ctx instances
// (design/04 §3.1, prefix federation.* per masterplan K3). Every key is
// settings-only (env:"-"), hot and global-only: the federation topology and
// its limits are a property of the process, not of a tenant (classification
// rule above). Wave F-W8 brings the first key; F-W6, F-W10 and F-W12 add
// theirs here.
type FederationConfig struct {
	// MaxDepth is the longest incoming Ctx-Hop chain this instance still
	// serves (design/04 §4.6 step 3, L5; E-04-7): a request whose chain
	// already holds MaxDepth entries is refused with 508 federation_depth —
	// this instance would be hop MaxDepth+1. Read per request by the
	// LoopGuard of every authenticated group with model egress. Range 1 to
	// fedhop.MaxHopEntries (V43): 0 would refuse every request, a larger
	// value could never be reached because ParseInbound refuses a longer
	// chain with 400 first.
	MaxDepth int `key:"federation.max_depth" env:"-" default:"3" mut:"hot" parse:"strict" tenancy:"global-only"`
	// RequirePeerHop decides a ctx-peer request without Ctx-Path at the
	// PeerIngress (design/04 §3.1, §4.6 step 6; wave F-W12): true ⇒ 400
	// federation_hop_required with Ctx-Reason: hop_required; false
	// (default) ⇒ served without hints, counted
	// (federation_peer_without_path) and warned once per consumer — the
	// version mix of design/04 §7.1. Runbook: switch on only after the
	// counter stayed 0 over the observation window (§7.2 no. 5). No
	// validation rule (a bool has no invalid value; V56 stays reserved).
	RequirePeerHop bool `key:"federation.require_peer_hop" env:"-" default:"false" mut:"hot" tenancy:"global-only"`
	// BusyFailover decides where an urgent walk — a person waits: the
	// interactive and the external class — may still go after a ctx peer
	// answered busy (design/04 §3.1, §4.4, E-04-12; wave F-W10):
	// "ctx" (default) further ctx peers only, "local" also this instance's
	// own engines (locality local or LAN), "any" every row, an external and
	// a paid one included. Background work goes on to ctx peers only,
	// whatever the value; the rows of the busy row's own balance group stay
	// except its external ones (failover.Policy). Read at every busy answer
	// (failover.SetPolicySource at boot). V77: one of the three values.
	BusyFailover string `key:"federation.busy_failover" env:"-" default:"ctx" mut:"hot" tenancy:"global-only"`
}

// MCPServerConfig is what the MCP server tells a connecting agent at
// initialize (GottZ/ctx#315). Both keys are settings-only (env:"-"), hot and
// global-only: the text reaches the agents of every tenant, so only an
// operator writes it, and every custom text goes through the settings PUT,
// which records the shipped wording it was based on (context_settings metadata
// "shipped_base"). The resolution of the two keys into what is sent lives in
// one function, Config.MCPInstructions (mcpinstructions.go).
type MCPServerConfig struct {
	// InstructionsEnabled switches the instructions on; false sends none.
	InstructionsEnabled bool `key:"mcp.instructions_enabled" env:"-" default:"true" mut:"hot" tenancy:"global-only"`
	// Instructions is the text sent with initialize. Its default is not a
	// literal but the newest wording of the shipped history
	// (shippedDefaultTag): an instance that never set a text — or stored one
	// that equals any shipped wording — follows the wording of the running
	// release. V60 bounds the text (validateMCPInstructions).
	Instructions string `key:"mcp.instructions" env:"-" default:"@shipped" mut:"hot" tenancy:"global-only"`
	// ReadLogTypes are the block types whose rows the search and recent tools
	// book in the read record of context_access_log (issue #345, store.
	// RecordBlockReads): one row per answered block of these types. get books
	// every block it answers, whatever this says — one row per call, and the
	// explicit read of a whole block. A listing answers up to 50 rows per call,
	// and the record keeps its rows (the table has no retention), so the list
	// rows are booked for the types whose age at read is a question, not for
	// every row: the checkpoint chains and the insights derived from them
	// (#291). Unknown names match nothing; a list with no name falls back to
	// the default. global-only: the record is one table for every tenant, and
	// its volume is the server's to bound.
	ReadLogTypes []string `key:"mcp.read_log_types" env:"CTX_MCP_READ_LOG_TYPES" default:"checkpoint,insight" mut:"hot" tenancy:"global-only"`
}

// PackConfig is the export of knowledge packs (POST /api/pack/export, ctx pack
// export).
type PackConfig struct {
	// ExportCeiling is the highest sensitivity level an export admits when the
	// request names none: a block above it stays out of the pack. A request
	// may name another level for that one export, up to credentials. The
	// level is compared with a block's effective level, the higher of its own
	// and its scope's floor (pool.scope_sensitivity_floor), as the ceiling of
	// a search is.
	//
	// tenant-overridable: it is the default for exports of that tenant's own
	// scopes, and an admin of the tenant can name any level per export anyway.
	ExportCeiling backends.Sensitivity `key:"pack.export_ceiling" env:"-" default:"public" mut:"hot" tenancy:"tenant-overridable"`
}

// SearchConfig is the block search surface (REST /api/search, the MCP search
// tool, the CLI's ctx search and the web chat's ctx_search).
type SearchConfig struct {
	// LeaveOutNeverRanked decides what a full-text search that names no type
	// answers (issue #342). false, the shipped default, is the behaviour before
	// the key existed: every type, the ones query never ranks included. true
	// leaves the types the caller's registry snapshot marks retrieval-excluded
	// (checkpoint, system-meta, the derived layers) out of such a search, so it
	// can use the partial full-text indexes of migration 145 instead of reading
	// every block's vectors; a caller that wants those types names them in
	// `types`. A listing (empty query) and recent are not affected.
	//
	// A database a release with migration 218 installed runs with the key on
	// (the installation's default, SetSearchInstallDefault); one an upgrade
	// reached keeps this built-in false until its operator chooses, and ctxd
	// says so at boot (logSearchDefaultUnchosen in cmd/ctxd). The clients that
	// look checkpoints up without naming the type decide that split: the
	// Hermes plugins name it from ctx_checkpoint 0.16.0 and ctx_handover 0.1.2
	// on, and an older ctx_checkpoint would not find its chain head with the
	// key on and would start a new chain at every compaction.
	//
	// tenant-overridable: it changes only what that tenant's own keys find,
	// and the clients that depend on the old answer are per installation.
	LeaveOutNeverRanked bool `key:"search.leave_out_never_ranked" env:"CTX_SEARCH_LEAVE_OUT_NEVER_RANKED" default:"false" mut:"hot" tenancy:"tenant-overridable"`
	// WorkMemMax bounds how far a full-text search over the ranked types raises
	// work_mem over the server's value. It raises it to what an exact bitmap of
	// context_blocks takes, 64 bytes for each page of the table
	// (store.searchRankedPlan), so the memory of a search grows with the store.
	//
	//	auto — as far as the search needs. The shipped default.
	//	off  — never: the server's value holds. "0" reads as off.
	//	size — at most to this, with its unit (64MB); a server value above it
	//	       stays.
	//
	// Too small a value costs reads and never an answer: PostgreSQL then keeps
	// whole pages and tests every row on them. V81 refuses anything else: read
	// as auto, a typo would keep the memory the operator was taking away.
	//
	// global-only: it is the memory of the shared database.
	WorkMemMax string `key:"search.work_mem_max" env:"CTX_SEARCH_WORK_MEM_MAX" default:"auto" mut:"hot" tenancy:"global-only"`
}

// GuardConfig is the duplicate guard's batch (guard.RunGuardBatch, issue
// #381).
type GuardConfig struct {
	// EfSearch is the hnsw.ef_search the guard batch sets for its own
	// transaction, after the pick and before the first duplicate check, so
	// every ctx_guard_check of the batch searches the HNSW graph with this
	// window and nothing outside the batch sees it. At pgvector's default of
	// 40 the greedy graph search ends in a local minimum for a block in a
	// sparsely populated region and answers clean with a distant block, where
	// an exact search finds the near-duplicate (measured on a production
	// copy: 38 of 6 000 checks, 0.63 %, on graphs grown in write order;
	// 1.1-3.7 % at 1.1 M rows). At 800 none of the 6 000 was wrong, for
	// about 3 100-6 400 HNSW buffer reads and 3-10 ms per check instead of
	// about 500 and 1 ms; the guard checks at most 100 blocks a minute. The
	// bounds are V66: below 40 the search is narrower than before the key
	// existed, above 1000 pgvector refuses the value and every batch would
	// fail.
	//
	// global-only: the batch is one process-wide run over every tenant's
	// blocks, and the cost is spent in the shared database.
	EfSearch int `key:"guard.ef_search" env:"CTX_GUARD_EF_SEARCH" default:"800" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ExactMaxCandidates is the largest candidate circle — the live blocks
	// of the checked block's scope for a same-scope type (issue), of every
	// scope of its tenant otherwise, read once per batch from the block
	// counters — that the guard checks exactly, without the HNSW index: an
	// exact check finds every duplicate whatever the graph and plan cache,
	// and costs a read of the circle's candidates (≈ 0.042 ms and ≈ 4.7
	// buffers each). The index check of a small circle costs more the larger
	// the store (it passes foreign rows until it finds its own), so the
	// circle at which both cost the same moves with the installation:
	// measured ≈ 230 at 224 000 rows and ≈ 400 at 1.12 M; the default is the
	// latter, the target line. A declared resource limit like
	// cluster.centroid_ann_threshold, not a semantic one.
	//
	// It is also the budget of the second candidate source of a block checked
	// through the index (issue #783: the blocks of the same content or a close
	// title, guard/secondsource.go): each of its ten probes examines at most
	// this many rows and keeps at most a tenth of them, so the exact cosine of
	// what it names costs at most about an exact check. 0 sends every block
	// through the index alone.
	ExactMaxCandidates int `key:"guard.exact_max_candidates" env:"CTX_GUARD_EXACT_MAX_CANDIDATES" default:"400" mut:"hot" parse:"strict" tenancy:"global-only"`
	// Verdict names who gives the guard's final verdict (guard.VerdictOff |
	// guard.VerdictLLM). off is the cosine verdict of the batch: a near
	// duplicate above the type's duplicate threshold is archived, one above
	// the review threshold waits for a person. llm takes the verdict away
	// from the cosine: the batch archives nothing and flags every block whose
	// nearest neighbour reaches the review threshold, and the verdict pass
	// (dream.RunGuardVerdicts) has a language model compare it with its
	// nearest candidates and their references — archive, link or keep, no
	// person in the loop (decision 2026-12-16, .project/plan-harrier-
	// 2026-12-16/GUARD-LLM.md). The model is the dream role's chain.
	//
	// global-only: the batch is one process-wide run over every tenant's
	// blocks, and the two modes decide differently what an archive is.
	Verdict string `key:"guard.verdict" env:"CTX_GUARD_VERDICT" default:"off" mut:"hot" tenancy:"global-only"`
	// VerdictBatch is how many waiting blocks one verdict pass takes per
	// tenant (oldest first); each costs up to VerdictCandidates pairs and
	// each pair one model call, a second only when the first archives.
	VerdictBatch int `key:"guard.verdict_batch" env:"CTX_GUARD_VERDICT_BATCH" default:"20" mut:"hot" parse:"strict" tenancy:"global-only"`
	// VerdictCandidates is the most nearest neighbours at or above the
	// type's review threshold one waiting block is compared with: the cost
	// bound per written block at any store size.
	VerdictCandidates int `key:"guard.verdict_candidates" env:"CTX_GUARD_VERDICT_CANDIDATES" default:"3" mut:"hot" parse:"strict" tenancy:"global-only"`
}

// GatewayConsumersConfig is the policy of the consumer and model-key
// administration (design/01 §4.6, §4.9; design/05 §3.2; wave W01-5). The
// manage handler reads it from the _global snapshot per request; it never
// reaches the /v1 door, which is why GatewaySettings does not carry it.
// global-only like the rest of the group: a tenant-overridable value would
// let a tenant-admin grant itself the self-service it is gated by, or lift
// the expiry ceiling of its own keys (classification rule above).
type GatewayConsumersConfig struct {
	// TenantSelfService opens model-consumer-create, model-key-rotate and
	// the granting fields of model-consumer-update (tier tierSelfService) to
	// tenant-admins of their own tenant — only while gateway.enabled is on
	// as well (V-01-c dark launch). Off (default, decision E3): server-admin
	// only. Revoking stays open to tenant-admins either way.
	TenantSelfService bool `key:"gateway.tenant_self_service" env:"CTX_GATEWAY_TENANT_SELF_SERVICE" default:"false" mut:"hot" tenancy:"global-only"`
	// KeyMaxLifetimeApp is the default AND the ceiling of a new key's expiry
	// for kind=app: a mint or rotation without expires_at expires at now +
	// value, one beyond it is refused (400). 0 = no expiry required and no
	// ceiling. Default 365 d (E-01-4).
	KeyMaxLifetimeApp time.Duration `key:"gateway.key_max_lifetime_app" env:"CTX_GATEWAY_KEY_MAX_LIFETIME_APP" default:"31536000" mut:"hot" tenancy:"global-only"`
	// KeyMaxLifetimePeer is the same rule for kind=ctx-peer. Default 0: a
	// peer key never expires unless the mint names an expiry (E-01-4).
	KeyMaxLifetimePeer time.Duration `key:"gateway.key_max_lifetime_peer" env:"CTX_GATEWAY_KEY_MAX_LIFETIME_PEER" default:"0" mut:"hot" tenancy:"global-only"`
	// KeyRotationGrace is the grace of a rotation that names none: how long
	// the predecessor key stays valid beside its successor. At most 7 d
	// (store.MaxRotationGrace, V40). Default 24 h (E-01-10).
	KeyRotationGrace time.Duration `key:"gateway.key_rotation_grace" env:"CTX_GATEWAY_KEY_ROTATION_GRACE" default:"86400" mut:"hot" tenancy:"global-only"`
	// KeyExpiryWarn is the window before a key's expiry in which the
	// consumer reads as "expiring" (design/05 §3.2). 0 = no warning.
	// Default 14 d.
	KeyExpiryWarn time.Duration `key:"gateway.key_expiry_warn" env:"CTX_GATEWAY_KEY_EXPIRY_WARN" default:"1209600" mut:"hot" tenancy:"global-only"`
	// ListMaxLimit caps the page of model-consumer-list and
	// model-key-history, and is the page size when the request names none
	// (precedent audit.max_limit). At least 1 (V40).
	ListMaxLimit int `key:"gateway.consumer_list_max_limit" env:"CTX_GATEWAY_CONSUMER_LIST_MAX_LIMIT" default:"100" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ChainMax caps the key chain model-consumer-get returns (newest first;
	// keys_truncated says more exist). At least 1 (V40).
	ChainMax int `key:"gateway.consumer_chain_max" env:"CTX_GATEWAY_CONSUMER_CHAIN_MAX" default:"50" mut:"hot" parse:"strict" tenancy:"global-only"`
	// AuditTrailMax caps the audit rows model-consumer-get returns. At least
	// 1 (V40).
	AuditTrailMax int `key:"gateway.consumer_audit_trail_max" env:"CTX_GATEWAY_CONSUMER_AUDIT_TRAIL_MAX" default:"20" mut:"hot" parse:"strict" tenancy:"global-only"`
}

// GatewayTenantAliasCeiling is the server admin's ceiling on tenant-alias
// policies (design/02 §3.3 "tenant_alias_ceiling", Finding 8b): a tenant
// alias above it is refused on write (422, W02-04) and clamped with a WARN on
// reload (W02-03). The design's JSON object, one key per dimension.
type GatewayTenantAliasCeiling struct {
	MaxOutputTokens    int           `key:"gateway.tenant_alias_ceiling.max_output_tokens" env:"CTX_GATEWAY_TENANT_ALIAS_CEILING_MAX_OUTPUT_TOKENS" default:"8192" mut:"hot" parse:"strict" tenancy:"global-only"`
	MaxN               int           `key:"gateway.tenant_alias_ceiling.max_n" env:"CTX_GATEWAY_TENANT_ALIAS_CEILING_MAX_N" default:"1" mut:"hot" parse:"strict" tenancy:"global-only"`
	Timeout            time.Duration `key:"gateway.tenant_alias_ceiling.timeout" env:"CTX_GATEWAY_TENANT_ALIAS_CEILING_TIMEOUT" default:"600" mut:"hot" tenancy:"global-only"`
	EmbeddingMaxInputs int           `key:"gateway.tenant_alias_ceiling.embedding_max_inputs" env:"CTX_GATEWAY_TENANT_ALIAS_CEILING_EMBEDDING_MAX_INPUTS" default:"32" mut:"hot" parse:"strict" tenancy:"global-only"`
	RerankMaxDocuments int           `key:"gateway.tenant_alias_ceiling.rerank_max_documents" env:"CTX_GATEWAY_TENANT_ALIAS_CEILING_RERANK_MAX_DOCUMENTS" default:"128" mut:"hot" parse:"strict" tenancy:"global-only"`
	// ToolsMaxCount may be 0: tenant aliases then offer no tools.
	ToolsMaxCount int `key:"gateway.tenant_alias_ceiling.tools_max_count" env:"CTX_GATEWAY_TENANT_ALIAS_CEILING_TOOLS_MAX_COUNT" default:"64" mut:"hot" parse:"strict" tenancy:"global-only"`
}

// Source reports the origin of a registry key in this snapshot:
// "env" | "default" (F2 adds "settings"). Unknown keys return "".
func (c *Config) Source(key string) string {
	return c.sources[key]
}

// RowRefused reports whether a context_settings row on key that this
// generation was built from did not take effect (issue #758): its value was
// not a JSON scalar, did not parse (an unknown sensitivity level, a map of
// another form), or failed validation. Build keeps the generation and the
// key's value is then the next scope's row, the environment's or the
// default, not what the row says. A row a higher scope's row shadows is not
// read and not refused; on a MergeMax key every row is read.
//
// The value of such a key is not the one the settings hold. A caller that
// applies it as a floor sends nothing on it (settings.RefusedRow): the
// generation builds, so the rule "a generation that does not build sends
// nothing" alone would read the row as no floor.
func (c *Config) RowRefused(key string) bool {
	_, ok := c.refused[key]
	return ok
}

// GlobalRowRefused reports whether a refused row on key (RowRefused) was not
// the tenant's: the value at _global is then not known either.
func (c *Config) GlobalRowRefused(key string) bool {
	return c.refused[key]
}

// GlobalSensitivity is the value of the sensitivity key at _global, whatever
// the tenant's row makes of it in this generation: the _global row's, else the
// environment's or the default (MergeMax). Read from the rows this generation
// was built from, so it and the key's own value are of one state of the
// settings. credentials where the _global row did not take effect or the rows
// were not read (RowRefused), and for a key that holds no sensitivity.
func (c *Config) GlobalSensitivity(key string) backends.Sensitivity {
	if level, ok := c.globalSens[key]; ok {
		return level
	}
	e, ok := entryByKey()[key]
	if !ok || e.typ != typSensitivity {
		return backends.SensCredentials
	}
	return reflect.ValueOf(c).Elem().FieldByIndex(e.path).Interface().(backends.Sensitivity)
}

// ChatBackend died with the primary chat tuple in β8 — the last of the five
// tuple accessors, and the one the other four resolved against. It returned a
// backends.Backend built 1:1 from Chat.*; its last caller was the boot-time
// backend seed that β1 removed, which is why the accessor outlived every one of
// its runtime consumers. A synthesis backend is chosen from the pool now
// (role synthesis, backends.Pool), and the row IS the backends.Backend this
// used to assemble.

// DreamBackend died with the dream chat tuple in β6. It resolved Model, NumCtx
// and Think onto Chat.* whenever the dream field was zero (Delta 1), with V1
// rejecting the one divergence that costs VRAM rather than correctness — a
// second runner of the same model on the same host. Both statements are pool
// statements now: the dream dispatch resolves the role-dream chain and nothing
// else (dream/router.go chat, gated by dream.go:141), every row carrying its
// own model_map and num_ctx — and "one runner or two" is a property of the rows
// an operator enables, not of a field pair Validate could compare.

// DreamEmbedBackend died with the dream_embed tuple in β5, EmbedBackend with
// the embed tuple in β7. The first resolved its tuple field by field onto the
// second, with V12 rejecting the one case the fallback could not decide safely
// (an own host but an inherited credential); the second was the query-path
// embedding tuple, 1:1 from Embed.*, and its last caller was the settings-side
// EmbedCacheCoupledChanged that went with it. The pool answers all of it now:
// dream/router.go:130-142 chains role dream-embed when a row carries it and
// falls back to role embed otherwise, a pool row's api_key_ref never travels
// to another row's host, and which model the embed chain would ask is
// Pool.PrimaryModel(RoleEmbed) since α2.

// RerankRRF converts the rerank group to the rrf-stage parameter struct.
func (c *Config) RerankRRF() rrf.RerankConfig {
	return rrf.RerankConfig{
		Enabled:     c.Rerank.Enabled,
		MaxDocs:     c.Rerank.MaxDocs,
		BlendWeight: c.Rerank.BlendWeight,
		Timeout:     c.Rerank.Timeout,
	}
}

// GraphRRF converts the graph group to the rrf-stage parameter struct.
func (c *Config) GraphRRF() rrf.GraphConfig {
	return rrf.GraphConfig{
		Enabled:                c.Graph.Enabled,
		Directed:               c.Graph.Directed,
		HopDepth:               c.Graph.HopDepth,
		SeedCount:              c.Graph.SeedCount,
		SeedScoreFloor:         c.Graph.SeedScoreFloor,
		PerSeedCap:             c.Graph.PerSeedCap,
		MaxInjected:            c.Graph.MaxInjected,
		MinConfidence:          c.Graph.MinConfidence,
		MinConfidenceRecurrent: c.Graph.MinConfidenceRecurrent,
		BoostWeight:            c.Graph.BoostWeight,
		HubDamping:             c.Graph.HubDamping,
		WeightTopical:          c.Graph.WeightTopical,
		WeightFactual:          c.Graph.WeightFactual,
		WeightCausal:           c.Graph.WeightCausal,
		WeightRecurrent:        c.Graph.WeightRecurrent,
		NewPlacementFrac:       c.Graph.NewPlacementFrac,
	}
}

// ClusterRRF converts the cluster ranking group to the rrf-stage parameter
// struct (same converter pattern as GraphRRF — rrf never reads internal/config).
// The zero config is Enabled=false, i.e. the stage does not run and the pipeline
// is byte-identical to pre-C3.
//
// Only the fields the stage actually CONSUMES are mapped. cluster.inject_max
// stays unmapped until C9 wires it (design/03 §4.9): a knob that is visibly
// plumbed but inert is a trap for whoever tunes it.
func (c *Config) ClusterRRF() rrf.ClusterConfig {
	return rrf.ClusterConfig{
		Enabled:     c.Cluster.Enabled,
		SeedCount:   c.Cluster.SeedCount,
		TopClusters: c.Cluster.TopClusters,
		MinShare:    c.Cluster.MinShare,
		BoostWeight: c.Cluster.BoostWeight,
		SizeDamping: c.Cluster.SizeDamping,
		// The ONE field from the global-only ops group: cluster-map freshness
		// protects a SHARED artefact, so it must not be per-tenant widenable
		// (§4.9). The rrf stage sees one struct; the tenancy split lives here.
		MaxStaleness: c.ClusterOps.MaxStaleness,

		// C8: the centroid READ arm. centroid_enabled/weight/top_k are ranking
		// knobs (tenant-overridable); centroid_ef_search steers the shared index
		// and is global-only — same split as MaxStaleness above. The centroid
		// BUILD knobs (centroid_build/timeout/batch/work_mem/ann_threshold) are
		// deliberately absent: they belong to the background arm
		// (overview.CentroidOptions), and a retrieval struct carrying build policy
		// would invite exactly the coupling K5 forbids.
		CentroidEnabled:  c.Cluster.CentroidEnabled,
		CentroidWeight:   c.Cluster.CentroidWeight,
		CentroidTopK:     c.Cluster.CentroidTopK,
		CentroidEFSearch: c.ClusterOps.CentroidEFSearch,

		// C9: the one knob that can change the result SET instead of its order.
		// Default 0 = the stage never injects; arming it follows the eval
		// measurement, never a deploy.
		InjectMax: c.Cluster.InjectMax,
	}
}

// SelectorRRF converts the selector group to the rrf-stage policy struct
// (same converter pattern as RerankRRF/GraphRRF — the rrf package never reads
// internal/config, F1 layering: policy travels as a parameter). The zero
// config produces Enabled=false, i.e. rrf's Ist path: no probe roundtrip,
// Decision{ann, disabled} (design/02 §4.2).
func (c *Config) SelectorRRF() rrf.SelectorPolicy {
	return rrf.SelectorPolicy{
		Enabled:        c.Selector.Enabled,
		ExactMax:       c.Selector.ExactMax,
		GreyMax:        c.Selector.GreyMax,
		GreyScanTuples: c.Selector.GreyScanTuples,
		StatsTTL:       c.Selector.StatsTTL,
		// #694: the one field of the query group. It holds with the selector
		// off as well: the depth belongs to the ann arm, not to the dispatch.
		EfSearch: c.Query.EfSearch,
	}
}

// DreamBackoff converts the dream back-off group to the dream-stage parameter
// struct (same converter pattern as RerankRRF/GraphRRF). Both consumers — the
// scheduler per cycle and the ManageHandler dream-stats per request — derive
// from their snapshot through this one method, so the policy the cycles run
// and the policy /api/manage renders are always the same generation (F1-W6:
// the 6 dream package vars + SetBackoffConfig died in favor of this).
func (c *Config) DreamBackoff() dream.BackoffConfig {
	return dream.BackoffConfig{
		Mode:        c.Dream.Backoff.Mode,
		Factor:      c.Dream.Backoff.Factor,
		Grace:       c.Dream.Backoff.Grace,
		MinHours:    float64(c.Dream.Backoff.MinHours),
		CapHours:    float64(c.Dream.Backoff.CapHours),
		InertOffset: c.Dream.Backoff.InertOffset,
	}
}

// DreamWriteGates is the dream's write gates of this generation, for the
// router the scheduler builds per cycle (dream.Router.Gates). A fresh value
// per call, so no two routers share one.
func (c *Config) DreamWriteGates() *dream.WriteGates {
	g := c.Dream.WriteGates
	return &dream.WriteGates{
		Topical:          g.Topical,
		Factual:          g.Factual,
		Causal:           g.Causal,
		Supersedes:       g.Supersedes,
		Recurrent:        g.Recurrent,
		DecideLink:       g.DecideLink,
		DecideSupersedes: g.DecideSupersedes,
		DecideRecurrent:  g.DecideRecurrent,
	}
}

// GuardSearch is how the guard batch searches (guard.RunGuardBatch, #381).
func (c *Config) GuardSearch() guard.Search {
	return guard.Search{EfSearch: c.Guard.EfSearch, ExactMaxCandidates: c.Guard.ExactMaxCandidates,
		LLMVerdict: c.Guard.Verdict == guard.VerdictLLM}
}

// SynthesisSettings converts the query group's scoring surface to the llm
// synthesis parameter struct (F1-W2 introduced the parameter; F1-W4 moves the
// derivation onto the snapshot — one source instead of the cmd/ctxd bridge
// copy).
func (c *Config) SynthesisSettings() llm.SynthesisSettings {
	return llm.SynthesisSettings{
		ScoreThreshold:           c.Query.ScoreThreshold,
		ConfidentThreshold:       c.Query.ConfidentThreshold,
		RerankConfidentThreshold: c.Rerank.ConfidentThreshold,
		LowConfidenceMaxSources:  c.Query.LowConfidenceMaxSources,
		MaxSourceRunes:           c.Query.MaxSourceRunes,
		PromptVersion:            c.Query.PromptVersion,
		ExternalNumCtxFallback:   c.Pool.ExternalNumCtxFallback,
		OpenRouterWindowTTL:      c.Pool.OpenRouterWindowTTL,
		Devmode:                  c.Tenant.Devmode,
	}
}

// GatewaySettings converts the gateway group to the oai settings snapshot
// (design/02 §3.3): internal/oai may not import config (config-layering), so
// cmd/ctxd hands the gateway a getter over this method. Every gateway.* key
// maps here — pinned by TestGatewayKeysReachSettings.
func (c *Config) GatewaySettings() oai.Settings {
	g := &c.Gateway
	return oai.Settings{
		Enabled:                  g.Enabled,
		MaxRequestBytes:          int64(g.MaxRequestBytes),
		InflightBudget:           int64(g.InflightBudget),
		ScanMaxRequestBytes:      int64(g.ScanMaxRequestBytes),
		MaxResponseBytes:         int64(g.MaxResponseBytes),
		MaxStreamFrameBytes:      int64(g.MaxStreamFrameBytes),
		EmbeddingMaxFloats:       int64(g.EmbeddingMaxFloats),
		StreamCommitGrace:        g.StreamCommitGrace,
		KeepaliveInterval:        g.KeepaliveInterval,
		ClientWriteWindow:        g.ClientWriteWindow,
		StreamRelayBufferBytes:   int64(g.StreamRelayBufferBytes),
		StreamMinDrainRate:       int64(g.StreamMinDrainRate),
		StreamMinDrainWindow:     g.StreamMinDrainWindow,
		RequestTimeout:           g.RequestTimeout,
		RequestDeadline:          g.RequestDeadline,
		DefaultMaxTokens:         g.DefaultMaxTokens,
		MaxOutputTokensCeiling:   g.MaxOutputTokensCeiling,
		RelayUpstream4xxMessages: g.RelayUpstream4xxMessages,
		RetryAfterJitter:         g.RetryAfterJitter,
		BodyLogging:              g.BodyLogging,
		AccessLog:                g.AccessLog,
		Meter: oai.MeterSettings{
			Chat:                   oai.OpLimits{RPM: int64(g.ChatRPMDefault), TPM: int64(g.ChatTPMDefault), DailyTokens: int64(g.ChatDailyTokensDefault)},
			Embed:                  oai.OpLimits{RPM: int64(g.EmbedRPMDefault), TPM: int64(g.EmbedTPMDefault), DailyTokens: int64(g.EmbedDailyTokensDefault)},
			Rerank:                 oai.OpLimits{RPM: int64(g.RerankRPMDefault), TPM: int64(g.RerankTPMDefault), DailyTokens: int64(g.RerankDailyTokensDefault)},
			TPMReserve:             int64(g.TPMReserveDefault),
			XUReserveRatio:         g.XUReserveRatio,
			Concurrency:            int64(g.ConsumerConcurrencyDefault),
			MonthlyTokens:          int64(g.ConsumerMonthlyTokensDefault),
			DailyRequests:          int64(g.ConsumerDailyRequestsDefault),
			TenantEnvelopeFactor:   g.TenantEnvelopeFactor,
			InstanceEnvelopeFactor: g.InstanceEnvelopeFactor,
			AllowExternal:          g.ConsumerAllowExternalDefault,
			MonthlyCostUSD:         g.ConsumerMonthlyCostUSDDefault,
			ConcurrencyCap:         int64(c.Dispatch.ExternalQueuePerConsumer),
			SoftRatio:              g.SoftRatio,
		},
		Auth: oai.AuthSettings{
			FailureLimit:          g.AuthFailureLimit,
			FailureWindow:         g.AuthFailureWindow,
			ProbeRate:             g.AuthProbeRate,
			DBConcurrency:         g.AuthDBConcurrency,
			InflightSweepInterval: g.InflightSweepInterval,
		},
		TenantAliasCeiling: oai.AliasCeiling{
			MaxOutputTokens:    g.TenantAliasCeiling.MaxOutputTokens,
			MaxN:               g.TenantAliasCeiling.MaxN,
			Timeout:            g.TenantAliasCeiling.Timeout,
			EmbeddingMaxInputs: g.TenantAliasCeiling.EmbeddingMaxInputs,
			RerankMaxDocuments: g.TenantAliasCeiling.RerankMaxDocuments,
			ToolsMaxCount:      g.TenantAliasCeiling.ToolsMaxCount,
		},
		ExportableRoles: slices.Clone([]string(g.ExportableRoles)),
	}
}

// dbHostPort is CONTEXT_DB_HOST joined with the port as the DSN's host. The
// value is one host or a comma-separated list, and each host is read by
// itself (second review of PR #553: a bracketed host after a name put the
// whole list in brackets, which pgx refuses). A host in brackets is a host in
// the URL's own spelling — an IPv6 address ("[fd00::5]"), one with its zone
// spelled "%25" ("[fe80::1%25eth0]") — and the only spelling an IPv6 host
// connected with before issue #519: it keeps that reading (the "%25" is the
// zone's percent; the URL escapes it again), with the port after it. A host
// with exactly one colon carries its own port ("h1:5433" in a list, which
// connected before #519) and stays as written, as a bracketed host with a
// port after the bracket does ("[fd00::5]:5433"); an IPv6 address has two colons
// or more. Any other host is the host itself: a name, an IPv4 address, a
// socket directory, or a bare IPv6 address with or without a zone, which
// net.JoinHostPort puts in brackets (a bracketed value it would bracket
// twice).
func dbHostPort(host string, port int) string {
	p := strconv.Itoa(port)
	hosts := strings.Split(host, ",")
	for i, h := range hosts {
		switch {
		case strings.HasPrefix(h, "["):
			h = strings.ReplaceAll(h, "%25", "%")
			if strings.HasSuffix(h, "]") {
				h += ":" + p
			} // else "[fd00::5]:5433": its own port, as written
			hosts[i] = h
		case strings.Count(h, ":") == 1 && !strings.HasPrefix(h, "/"):
			// host:port as written
		default:
			hosts[i] = net.JoinHostPort(h, p)
		}
	}
	return strings.Join(hosts, ",")
}

// DefaultDBConnectTimeout bounds one connection attempt to the database
// (connect_timeout in the DSN, issue #519): the dial, TLS and the startup
// and authentication exchange. Without it a database that accepts and never
// answers held every attempt for good — the pool starts each attempt apart
// from the acquire that asked for it, so a storm of /health requests left up
// to MaxConns (20) attempts open, each holding a pool slot, and the listener's
// connection waited the same way. 10 s is far above a healthy connect (a few
// milliseconds on the container network, a TLS handshake over a WAN included)
// and survives three lost SYNs (1 + 2 + 4 s); after it, pgx ends the attempt
// and the next one starts afresh. Fixed by design; an operator who wants
// another bound sets libpq's PGCONNECT_TIMEOUT (whole seconds, 0 = wait
// without end), which DSN then leaves to pgx.
const DefaultDBConnectTimeout = 10 * time.Second

// DSN returns the PostgreSQL connection string. User and password are
// URL-encoded to handle special characters. It carries connect_timeout
// (DefaultDBConnectTimeout) unless PGCONNECT_TIMEOUT is set: a value in the
// DSN would take precedence over the operator's variable, so the DSN leaves
// it out then, and pgx reads the variable — as it does an empty one, which
// counts as unset.
func (c *Config) DSN() string {
	// Each value goes into its part of the URL with that part's escape
	// (issue #519): the userinfo's (a space is %20 — the query string's "+"
	// read back as a plus), the path's (a "?" in the name no longer cuts the
	// query; the name is read as written, V73), and the host's (dbHostPort).
	// sslmode stays as the operator wrote it.
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.Server.DBUser, c.Server.DBPass),
		Host:   dbHostPort(c.Server.DBHost, c.Server.DBPort),
		Path:   "/" + c.Server.DB,
	}
	dsn := u.String() + "?sslmode=" + c.Server.DBSSL
	if os.Getenv("PGCONNECT_TIMEOUT") == "" {
		dsn += fmt.Sprintf("&connect_timeout=%d", int(DefaultDBConnectTimeout/time.Second))
	}
	return dsn
}

// ArchiveConfig is the call archive (issues #677, #680, migration 204,
// internal/callarchive/record): the wire of ctxd's own model calls (every
// call site that sets a call context: today the non-streamed chat calls of
// its pipelines, the web chat's streams, and the embedding and cross-encoder
// rerank calls) with the prompt builder's inputs
// and the decode options, written
// asynchronously into context_call_archive as test material for local
// development (docs/operations.md, "The call archive").
//
// Every key but cold_dir is settings-only (env:"-"): an env would switch
// recording on or widen it by a compose edit that leaves no audit row. All but
// opt_out are global-only: they bound a process-wide writer and a server-wide
// table.
//
// Recording a tenant needs THREE things — archive.record on, the tenant's id
// in archive.tenants, and no archive.opt_out = true for it. The per-tenant
// switch is a list of tenant ids in a global-only key and not a row in the
// tenant's scope, because the default tenant's configuration scope IS
// _global: a row "on" for it would switch on every tenant without a row of
// its own. Only a server-admin writes archive.tenants (global-only); a
// tenant-admin can only switch its tenant off (archive.opt_out, guard
// GuardTowardOff).
type ArchiveConfig struct {
	// Record is the main switch; off by default, nothing is recorded.
	Record bool `key:"archive.record" env:"-" default:"false" mut:"hot" tenancy:"global-only"`
	// Tenants lists the ids of the tenants a server-admin switched on,
	// comma-separated (V78: each a uuid). Ids, not slugs: a slug comes back
	// with the next tenant of that name, an id never.
	Tenants string `key:"archive.tenants" env:"-" default:"" mut:"hot" tenancy:"global-only"`
	// OptOut stops new rows: at _global for every tenant (the server-admin's
	// value), in a tenant's scope for that tenant. It deletes nothing — the
	// rows written before stay until RetentionDays (with 0 until the budget
	// or manage call-archive-clear removes them). A tenant-admin may write
	// true; false only while the _global value is false (GuardTowardOff) —
	// it can never record more than the server-admin switched on.
	OptOut bool `key:"archive.opt_out" env:"-" default:"false" mut:"hot" guard:"toward-off" tenancy:"tenant-overridable"`
	// Pipelines are the pipelines recorded, comma-separated: by default
	// every pipeline whose call sites set a call context (#677, #680 — the
	// non-streamed chat calls, the web chat's streams, the embeddings, the
	// cross-encoder rerank, and the backend side of the /v1 requests of the
	// consumers that record theirs with the translation of their
	// recordings); a pipeline without a call context records nothing
	// whatever this says.
	Pipelines string `key:"archive.pipelines" env:"-" default:"guard-verdict,dream-eval,dream-recurrence,dream-keywords,dream-temporal,dream-daily-synthesis,query-translate,query-temporal,query-temporal-purpose,query-temporal-topic,query-rerank-judge,query-synthesize,cluster-label,distill-insights,sensitivity-audit,web-chat,query-embed,embed-backfill,dream-keyword-embed,embed-migrate,query-rerank,gateway-chat,gateway-embeddings,gateway-rerank,recording-translate" mut:"hot" tenancy:"global-only"`
	// RetentionDays drops a day's chunk once it is older (0: no time limit,
	// the budget alone bounds the table). With a directory for the archive's
	// files a day goes only when a file has it, for its age as for MaxBytes.
	RetentionDays int `key:"archive.retention_days" env:"-" default:"30" mut:"hot" tenancy:"global-only"`
	// MaxBytes bounds the stored (compressed) bytes of the whole archive,
	// enforced when a row is admitted; 0: no byte limit.
	MaxBytes int `key:"archive.max_bytes" env:"-" default:"8589934592" mut:"hot" tenancy:"global-only"`
	// PipelineShare is the part of max_bytes one pipeline may hold (V78:
	// 0 to 1; 0 is no share of its own): a backlog of one pipeline cannot
	// push the others' history out.
	PipelineShare float64 `key:"archive.pipeline_share" env:"-" default:"0.6" mut:"hot" tenancy:"global-only"`
	// RowsPerMinute bounds the rows one caller (an api key, a consumer, a
	// background pipeline) makes per minute; 0: no limit.
	RowsPerMinute int `key:"archive.rows_per_minute" env:"-" default:"600" mut:"hot" tenancy:"global-only"`
	// MaxSensitivity is the most sensitive call recorded; a call above it
	// writes no row (counted). credentials records every call.
	MaxSensitivity backends.Sensitivity `key:"archive.max_sensitivity" env:"-" default:"personal" mut:"hot" tenancy:"global-only"`
	// Headers is which request and response headers a row keeps (issue
	// #697; V78: one of callarchive's three levels): all of them with their
	// values, the credential-carrying ones included (all, the default — a
	// replay needs the whole call); all of them with the values of the
	// credential-carrying ones left out and named (no-credentials); none.
	// The writer reads it per row; the row stores the level it applied.
	Headers string `key:"archive.headers" env:"-" default:"all" mut:"hot" tenancy:"global-only"`
	// ColdDir is the directory `manage call-archive-offload` packs days into and
	// reads their files in before a day leaves the table (#698,
	// internal/callarchive/cold; V78: one absolute path); empty: the command
	// answers that it is off, and the janitor leaves packed days alone. Env-only, read at the start: it is a
	// property of the container (a mount) and can differ per instance, and
	// nobody is to say over the API where the server writes files with real
	// prompts.
	ColdDir string `key:"archive.cold_dir" env:"CTX_ARCHIVE_COLD_DIR" default:"" mut:"restart" tenancy:"global-only"`
}

// ArchiveTenants is archive.tenants as a set of ids (V78 has checked them).
func (c *Config) ArchiveTenants() map[string]bool {
	return csvSet(c.Archive.Tenants)
}

// ArchivePipelines is archive.pipelines as a set.
func (c *Config) ArchivePipelines() map[string]bool {
	return csvSet(c.Archive.Pipelines)
}

func csvSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out[strings.ToLower(f)] = true
		}
	}
	return out
}
