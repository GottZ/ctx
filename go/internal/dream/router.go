package dream

import (
	"context"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/prompts"
)

// Router resolves the dream pipeline's backend chains from the declarative
// pool (G28/F3-P4): per call-site role + required sensitivity, with the
// scope-sensitivity floor applied and the eject disable-profile exclusion
// applied inside Pool.Chain (092, U01-W5). It replaces the (embedB, chatB)
// tuple parameters of the pre-pool entry points — the trust gate is structural:
// a backend the matrix excludes is not in any chain this type hands out.
type Router struct {
	Pool *backends.Pool
	// Tenant is the egress scope every chain this router resolves is filtered
	// to (04-W6/T38): Pool.Chain(role, …, Tenant) sees only '_global' ∪ this
	// tenant's private backends — never a foreign tenant-private one. The
	// scheduler sets it per iterated tenant (newRouter), sourced EXCLUSIVELY
	// from the authoritative register, never request input. The zero value ""
	// (and any '_'-reserved scope, e.g. the default tenant's '_global') is the
	// fail-closed shared-only view: VisibleTo returns shared backends only
	// (pool.go:266) — byte-identical to the pre-T38 hardcoded "" background
	// path, so a single-tenant ('_global') run is unchanged.
	Tenant string
	// Floor maps a block's stored sensitivity + scope to the effective
	// sensitivity at the gate (config.ScopeFloor.Apply — raise-only).
	// nil = identity.
	Floor func(s backends.Sensitivity, scope string) backends.Sensitivity
	// FloorScopes are the scopes Floor names a level for (the scheduler's
	// tenantRouter: the keys of the folded floor, issue #750). The embed
	// pick that reaches every scope leaves out the blocks of each such scope
	// whose floor lifts above every embed backend (events.backfillClasses),
	// so that a block a tenant's row lifts does not hold the head of the
	// pick. nil = the scopes of the configuration's own floor only.
	FloorScopes []string
	// WindowFallback is pool.external_num_ctx_fallback of the configuration
	// the router is built from: the window a row that declares none counts
	// with in a prompt's budget (promptBudget). 0 = such a row says nothing
	// about the budget.
	WindowFallback int
	// Report feeds attempt outcomes into pool health (llm.PoolReporter).
	Report llm.ReportFunc
	// Admit is the dispatch binding of every chat this router walks (MW3,
	// design/01 §4.6 N1/N8a): the scheduler binds background with an empty
	// principal (structurally background, I-D1/B8), the daily API handler
	// binds interactive + the caller's principal (E-U2 coupling — valid only
	// together with the endpoint's concurrency brake). The zero value fails
	// the acquire loudly — a router without an admitter walks no chain.
	Admit llm.Admission
	// Blocktypes is the block-type registry (WF T4/T5): the daily-report
	// classify hook and (T5) the candidate-search visibility allowlist resolve
	// from SnapshotForTenant per cycle — never from the compiled-in builtin
	// set. Set by scheduler.newRouter and the synthesize handler; nil in tests
	// without classify/retrieval wiring.
	Blocktypes *blocktype.Registry
	// EfSearch is the hnsw.ef_search of the candidate search (query.ef_search,
	// issue #694): its keyword vectors carry the query prefix like a question's
	// and read the same index. 0 = the connection's value.
	EfSearch int
	// TemporalTimeout bounds the dream-temporal Phase-2 LLM review. 0 = the
	// package ValidateTimeout default (legacy behavior). Set from
	// config.Dream.TemporalTimeout by the scheduler (newRouter). It reaches
	// chat() as the defTimeout, i.e. as the DEFAULT of that call: a
	// timeouts.dream entry on the serving row wins (Backend.TimeoutFor in the
	// llm.ChatChainVia walk), because the call resolves under role dream.
	// That row value is itself cut by CycleTimeout below — it bounds ONE
	// call inside a cycle, never the cycle.
	TemporalTimeout time.Duration
	// CycleTimeout bounds the WHOLE dream cycle (seconds) — the enclosing
	// context.WithTimeout in RunDreamCycle. 0 = the package CycleTimeout
	// default (legacy behavior). Set from config.Dream.CycleTimeout by the
	// scheduler (newRouter); resolved via CycleTimeoutFor, which falls back
	// to the constant when unset so a missing value never changes the
	// cycle's deadline.
	// Unlike TemporalTimeout this is NOT a per-call default that a row can
	// outbid: it is the OUTER ceiling. Every call inside the cycle — a
	// timeouts.dream row override included — runs on a descendant of the
	// cycle context, so the row value can only shorten a call. A row value
	// above the remaining cycle budget never takes effect.
	CycleTimeout time.Duration
	// Language is the daily-synthesis report language, read from config
	// Dream.Language by the caller that builds the router (scheduler:
	// per-iteration; synthesize handler: per-request — so the hot key is
	// really hot on both paths). EMPTY = the legacy German report; any other
	// BCP-47-style tag localizes title, tag and system prompt together (see
	// dream/synthesize_report.go). Only the daily-synthesis path reads it;
	// the per-block dream pipeline is language-agnostic.
	Language string
	// JSONMode is the wire policy of the four dream stages that PARSE their
	// answer, read from config Dream.JSONMode by the caller that builds the
	// router (scheduler: per-iteration, so the hot key is hot). Resolved via
	// wantJSONMode: the zero value "" and "strict" send the dialect's
	// JSON-mode marker — legacy behavior, byte-identical for routers built
	// without config wiring — and only "off" sends plain chat, leaving the
	// package's parsers as the sole validator.
	//
	// The daily synthesis does NOT read this field: it goes through chatPlain
	// unconditionally, because its answer is prose stored verbatim. That is
	// why the setting is a per-call parameter below and not a policy of the
	// whole router.
	JSONMode string
	// LinkFloor is the raw confidence assigned to links the LLM named
	// without a strength signal (drift forms with absent confidence — PR
	// #12), read from config Dream.LinkFloorConfidence by the caller that
	// builds the router (scheduler: per-iteration, so the hot key is hot).
	// Applied in EvaluateRelationships via applyLinkFloor; the link then meets
	// the write gate of its type (Gates) like one with a confidence of its
	// own. nil = LinkFloorDefault — routers built without config wiring.
	LinkFloor *float64
	// Gates are the write gates of both paths — config dream.min_confidence_*
	// and dream.decide_min_confidence_*, read by the caller that builds the
	// router (scheduler: per iteration, so the keys are hot). The link
	// evaluation, the decide mapping and the recurrence loop read them
	// through writeGates, never from package state, so two routers built
	// from different generations gate independently. nil = the built-in
	// gates (DefaultWriteGates): a router built without config wiring — every
	// test, the daily synthesis handler, which writes no links — gates
	// exactly as before the keys existed.
	Gates *WriteGates
	// DecideMode is config dream.decide_mode ("off" | "eval" | "all"), read by
	// the caller that builds the router (scheduler: per-iteration, so the hot
	// key is hot). Resolved per classifier via wantDecide (decide_eval.go):
	// the zero value is off, so a router built without config wiring — every
	// test, every caller predating the key — keeps the generating prompts.
	DecideMode string
	// DecideTieOdds is config dream.decide_tie_odds, read by the caller that
	// builds the router (scheduler: per-iteration, so the hot key is hot):
	// in decide mode only the most confident link and the candidates whose
	// odds lie within this factor of it are written (applyTieDistance). The
	// zero value disables the rule — routers without config wiring keep
	// writing every gated link up to the hard cap.
	DecideTieOdds float64
	// CapRetryFactor scales the output cap of ONE retry after a link
	// evaluation was truncated at that cap, read from config
	// Dream.EvalCapRetryFactor by the caller that builds the router
	// (scheduler: per-iteration, so the hot key is hot). Values <= 1 — the
	// zero value of a router built without config wiring included — disable
	// the retry entirely and leave the pre-issue-#26 behaviour byte-identical:
	// one call, the plain parse error, the transient cooldown. Applied in
	// evaluateRelationships, which hands it to llm.Options.NumPredictScale so
	// the scaling lands on the RESOLVED cap inside the chain walk.
	CapRetryFactor float64
	// Devmode is the resolved tenant.devmode of the tenant this router runs
	// for (C6-C), and its ONLY effect is the llmlog body seal of a
	// credentials-class row (llmlog.Entry.Slimmed at each stage's Record).
	//
	// It rides the ROUTER because the router is already the per-tenant object
	// of the background arm: the scheduler builds one per iterated tenant from
	// that tenant's SnapshotForTenant generation (newRouter), and the daily
	// API handler builds one per request from SnapshotForRequest — the same
	// two seams Language and JSONMode use, so the hot key is hot on both
	// trigger paths of one pipeline.
	//
	// Deliberately NOT read from r.Tenant + a config lookup: this package is
	// parameter-pure (depguard forbids importing config), and r.Tenant is the
	// tenant-register key while a settings generation is what actually
	// resolves the flag — a router without config wiring (tests, the daily
	// HTTP router, which leaves Tenant empty) must still seal, and the zero
	// value false does exactly that.
	Devmode bool
}

// TypeSet resolves the tenant's block-type policy set for this router's
// iteration scope. nil registry → nil set (consumers fail loudly, never
// silently builtin).
func (r *Router) TypeSet(ctx context.Context) *blocktype.Set {
	if r.Blocktypes == nil {
		return nil
	}
	return r.Blocktypes.SnapshotForTenant(ctx, r.Tenant)
}

// writeGates resolves the router's write gates: Gates when the caller wired
// them, the built-in gates otherwise (nil router included).
func (r *Router) writeGates() WriteGates {
	if r == nil || r.Gates == nil {
		return DefaultWriteGates()
	}
	return *r.Gates
}

// linkFloor resolves the confidence of a type-only link: LinkFloor when the
// caller wired it, the registry default otherwise.
func (r *Router) linkFloor() float64 {
	if r.LinkFloor == nil {
		return LinkFloorDefault
	}
	return *r.LinkFloor
}

// FloorSens applies the scope floor; identity when none is configured.
// Exported for the scheduler's embed-backfill (the one background consumer
// outside this package).
func (r *Router) FloorSens(s backends.Sensitivity, scope string) backends.Sensitivity {
	if r.Floor == nil {
		return s
	}
	return r.Floor(s, scope)
}

// available reports whether ANY backend currently serves the role — the
// pre-pick cycle-skip check (eject profile, disabled rows, missing role).
// SensPublic is the weakest gate: trust exclusions are per-block and surface
// later at the per-call chains.
//
// It asks the pool the way a probe has to (issue #495): TrustCeilings answers
// what Chain(role, SensPublic, r.Tenant) answers — same gates, held against
// each other by TestTrustCeilingsMatchChain — without the WARN Chain writes
// for every empty chain. The answer "no" is a state the dream loop reports
// once per change (BackendNotice), not once per skipped cycle.
func (r *Router) available(role string) bool {
	// TENANT-DECISION(dream-tenant): the background path passes r.Tenant — the
	// iterated tenant's egress scope (04-W6/T38). The scheduler sets it per
	// tenant via newRouter, sourced EXCLUSIVELY from the authoritative register
	// (never request input). The ceiling is then that of '_global' ∪ this
	// tenant's backends, never of a foreign tenant-private one. The default
	// tenant's '_global' (and the "" zero value) is the fail-closed shared-only
	// view, so a single-tenant run is byte-identical to the pre-T38
	// hardcoded "".
	return r.Pool.TrustCeilings(role).For(r.Tenant) >= backends.SensPublic.Rank()
}

// promptBudget is the rune budget of a prompt of role at required: the
// pipeline's ceiling, lowered to what the largest window of the rows the call
// can walk holds (llm.PromptRows, #745). Every builder of this package holds
// its prompt to it by a pass over the rendered parts, and the call leaves out
// the rows whose window does not hold what was built (chain). A row in
// cooldown counts (AwaitCooled): a link, a verdict or a review stands for
// weeks, and is not made on less because the large row was out for a minute.
func (r *Router) promptBudget(role string, required backends.Sensitivity, ceiling int) int {
	return llm.PromptRows{Pool: r.Pool, Role: role, Required: required, Tenant: r.Tenant,
		WindowFallback: r.WindowFallback, AwaitCooled: true}.Budget(ceiling)
}

// asCaller is opts naming the dream stage's llmlog pipeline as its caller:
// a row's thinking.callers keys a stage on it (llm.Options.ApplyThinking).
// The decide calls name none on purpose — they read the first generated
// token, where a stage that thinks would put a reasoning token — and stay at
// the row's default even when their pipeline has a stage.
func asCaller(opts llm.Options, pipeline string) llm.Options {
	opts.Caller = pipeline
	return opts
}

// chat is the call of the four dream stages that PARSE their answer (eval,
// keywords, recurrence, temporal). Whether it asks the backend for JSON mode
// follows config dream.json_mode via wantJSONMode — strict (the default) is
// the historical wire. See chatMode.
func (r *Router) chat(ctx context.Context, role string, required backends.Sensitivity,
	systemPrompt, userPrompt string, baseOpts llm.Options, defTimeout time.Duration,
) (*llm.ChatResponse, *backends.Backend, []llm.ChainAttempt, error) {
	return r.chatMode(ctx, role, required, systemPrompt, userPrompt, baseOpts, defTimeout, wantJSONMode(r))
}

// chatPlain is the same walk without the JSON-mode marker on the wire — the
// call of a stage whose answer is NOT a JSON document: the daily synthesis
// (synthesize_report.go; prose stored verbatim, a grammar there corrupts the
// report) and the two decide classifiers (decide_eval.go, decide_recurrence.go;
// a single letter read from the logprobs, which a JSON grammar would forbid).
func (r *Router) chatPlain(ctx context.Context, role string, required backends.Sensitivity,
	systemPrompt, userPrompt string, baseOpts llm.Options, defTimeout time.Duration,
) (*llm.ChatResponse, *backends.Backend, []llm.ChainAttempt, error) {
	return r.chatMode(ctx, role, required, systemPrompt, userPrompt, baseOpts, defTimeout, false)
}

// chatSealed is chatPlain with every failed attempt's error sealed
// (llm.SealedChatFunc): the walk's log line, the returned error and the
// llmlog row carry the failover class and HTTP status, never the backend's
// answer, which can quote the prompt. For a stage whose error lands where the
// prompt's blocks must not (the guard verdict: block metadata and the server
// log, review B2 of #635, round 2).
func (r *Router) chatSealed(ctx context.Context, role string, required backends.Sensitivity,
	systemPrompt, userPrompt string, baseOpts llm.Options, defTimeout time.Duration,
) (*llm.ChatResponse, *backends.Backend, []llm.ChainAttempt, error) {
	chain, err := r.chain(role, required, systemPrompt, userPrompt, baseOpts.Variants)
	if err != nil {
		return nil, nil, nil, err
	}
	return llm.ChatChainVia(ctx, llm.SealedChatFunc(func(ctx context.Context, b backends.Backend, sys, usr string, opts llm.Options, timeout time.Duration) (*llm.ChatResponse, error) {
		return dreamChat(ctx, b, sys, usr, opts, timeout, false)
	}), chain, role, systemPrompt, userPrompt, baseOpts, defTimeout, r.Report, r.Admit)
}

// chain resolves the rows a prompt of role at required is walked over: the
// chain in the iterated tenant's view (see available()), without the rows
// whose window does not hold the prompt (llm.HoldingRows, #745).
func (r *Router) chain(role string, required backends.Sensitivity, systemPrompt, userPrompt string, variants *llm.PromptVariants) ([]backends.Backend, error) {
	chain, err := r.Pool.Chain(role, required, r.Tenant)
	if err != nil {
		return nil, err
	}
	return llm.HoldingRows(chain, role, r.WindowFallback, systemPrompt, userPrompt, variants)
}

// chatMode resolves the chain for role at required and walks it through the
// dream chatJSON seam — llm.ChatChainVia owns the attempt loop (Classify
// doctrine, health reporting), dreamChat keeps every wire call mockable by the
// existing test seam. An empty chain returns *ErrNoEligibleBackend for the
// call site's fail semantics (design 03 §2.4 dream/digest rows).
//
// jsonMode travels as a PARAMETER rather than as a router field on purpose:
// the two call classes above are a property of the STAGE, not of the install,
// so no configuration can make them agree. A router field would have to be
// re-set around the synthesis call to express that, which is the kind of
// ambient state F1-W6 removed from this package.
func (r *Router) chatMode(ctx context.Context, role string, required backends.Sensitivity,
	systemPrompt, userPrompt string, baseOpts llm.Options, defTimeout time.Duration, jsonMode bool,
) (*llm.ChatResponse, *backends.Backend, []llm.ChainAttempt, error) {
	chain, err := r.chain(role, required, systemPrompt, userPrompt, baseOpts.Variants)
	if err != nil {
		return nil, nil, nil, err
	}
	return llm.ChatChainVia(ctx, func(ctx context.Context, b backends.Backend, sys, usr string, opts llm.Options, timeout time.Duration) (*llm.ChatResponse, error) {
		return dreamChat(ctx, b, sys, usr, opts, timeout, jsonMode)
	}, chain, role, systemPrompt, userPrompt, baseOpts, defTimeout, r.Report, r.Admit)
}

// EmbedChain resolves the background-embed chain: the dedicated dream-embed
// role when a row visible to the iterated tenant carries it (the bootstrap
// split), the shared embed role otherwise — the pool mirror of the old
// DreamEmbedBackend field-fallback. The split is decided in the same tenant
// view the chain resolves in, so another tenant's dream-embed row cannot flip
// this tenant onto a role it has no backend for (§F-§8). Returns the role the
// chain resolved under so model resolution and llmlog rows use the same key.
// Exported for the scheduler's embed-backfill.
func (r *Router) EmbedChain(required backends.Sensitivity) ([]backends.Backend, string, error) {
	role := r.embedRole()
	chain, err := r.Pool.Chain(role, required, r.Tenant) // iterated tenant, see available()
	return chain, role, err
}

// EmbedCeiling is the highest sensitivity rank EmbedChain resolves for, -1
// when it resolves for none: the same role choice and tenant view, read from
// one pool snapshot without the log line an empty chain writes
// (backends.Pool.TrustCeilings, held against Chain by
// TestTrustCeilingsMatchChain). The scheduler's embed backfill builds its
// pick from it before it reads a block.
func (r *Router) EmbedCeiling() int {
	return r.Pool.TrustCeilings(r.embedRole()).For(r.Tenant)
}

// embedRole is the role of the background-embed chain (EmbedChain).
func (r *Router) embedRole() string {
	if r.Pool.RoleConfiguredFor(backends.RoleDreamEmbed, r.Tenant) {
		return backends.RoleDreamEmbed
	}
	return backends.RoleEmbed
}

// EmbedAdmit is Admit under the embed sequence's name (MW5, design/01 §4.6
// N3 — embedcache does not import llm): the router's class binding carries
// unchanged onto its embed wire calls (scheduler backfill + dream keyword
// embeds = background; the principal is ctx-derived since MW4 and detached
// scheduler ctx resolve to the zero principal). Both types are defined over
// dispatch.Admission, so this is a conversion, not a rebuild.
func (r *Router) EmbedAdmit() embedcache.Admission {
	return embedcache.Admission(r.Admit)
}

// newDreamEntry builds the body-carrying llmlog row the five dream chat
// pipelines share: pipeline name, both prompt bodies, the block ids the row is
// about and the dream schema version (a fresh int16 per row — the column is a
// pointer and must not alias across entries).
//
// blockIDs of nil STAYS nil and persists as a NULL block_ids column, never an
// empty array: the daily-synthesis row is about no block at construction time.
// Duration, error and metadata stay with the caller; applyChainTelemetry adds
// the walk telemetry once the chain has been walked.
//
// prompt is the identity of the body in system (E04-5). It is a PARAMETER and
// not a lookup keyed on the pipeline name because two of the five stages
// choose their body at runtime — the daily report by language — and a table
// keyed on the pipeline would name the wrong one. It is stamped here, at
// construction, so every dream row carries it from its first line: the
// metadata map exists from this point on, and the K9/blank fold at the end of
// applyChainTelemetry is the ONE thing that takes it away again (a row without
// a wire call sent no prompt).
func newDreamEntry(pipeline, system, user string, blockIDs []string, prompt prompts.Identity) *llmlog.Entry {
	dreamVer := int16(Version)
	entry := &llmlog.Entry{
		Pipeline:      pipeline,
		RequestSystem: system,
		RequestUser:   user,
		BlockIDs:      blockIDs,
		DreamVersion:  &dreamVer,
	}
	entry.StampPrompt(prompt)
	return entry
}

// applyChainTelemetry stamps the chained-call provenance onto a dream llmlog
// entry: the answering backend (name/trust/locality + role-resolved model),
// the required sensitivity, the attempt count and the full chain in
// metadata. Body slim for credentials-class rows happens at Record time via
// Entry.Slimmed — telemetry is never slimmed.
//
// resp carries the PROVIDER's side of the same walk (T04-12): cost_usd,
// metadata.provider_request_id and — on a models-fallback — the model that
// actually answered. It arrives here so the five pipelines share the one
// funnel instead of five copies of the same three assignments; nil is the
// ordinary error path and llm.ApplyProviderTelemetry guards it.
//
// Since MW11 this is ALSO the ONE dispatch-outcome funnel of the five dream
// chat pipelines (design/05 §4.4b: one place, five pipelines — a Router
// method because the class binding lives on r.Admit): queue_wait_ms/
// dispatch_class/dispatch_abort plus the WAIT-FREE duration derive from the
// walk's attempts (llm.ApplyDispatchOutcome — it overwrites the caller's
// chain-walk span, which contained every lease wait, §4.4a). A walk that a
// NEVER-ADMITTED acquire ended folds the entry per the §4.3 doctrine instead
// of persisting a wire-shaped error row through the site's deferred Record
// (the MW3 gap): background queue_full/acquire_expired becomes the uniform
// K9 rejection line, everything else becomes no row at all.
func (r *Router) applyChainTelemetry(entry *llmlog.Entry, role string, required backends.Sensitivity,
	served *backends.Backend, resp *llm.ChatResponse, attempts []llm.ChainAttempt, err error,
) {
	entry.RequiredSensitivity = string(required)
	entry.Attempt = len(attempts)
	if len(attempts) > 0 {
		if entry.Metadata == nil {
			entry.Metadata = map[string]any{}
		}
		entry.Metadata["chain"] = attempts
	}
	llm.StampServedChat(entry, role, served)
	// AFTER the pool's stamp, BEFORE the fold — the exact order ChainCall.Do
	// walks. The provider's models-fallback pick must overwrite the model this
	// pool resolved, not the other way round.
	llm.ApplyProviderTelemetry(entry, resp)
	// LAST on purpose: the K9/blank fold replaces the entry wholesale — the
	// provenance stamped above only survives on rows that reached the wire.
	llm.ApplyDispatchOutcome(entry, attempts, err, r.Admit.Class)
}
