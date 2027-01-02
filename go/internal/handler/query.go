package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/graphcache"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/sensitivity"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ConfigStore is the snapshot source for request-scoped configuration.
// *config.Store implements it; tests substitute a counting fake to pin the
// one-snapshot-per-request invariant.
//
// MT 06-C5: SnapshotForRequest is the request-path entry — it derives the
// tenant scope INTERNALLY from the context (the request-scope hook over
// AuthResultFromContext), so a caller cannot point a request at a foreign
// tenant; there is no scope parameter to spoof (fail-closed by construction,
// §5.1). SnapshotForTenant takes an explicit scope and is for BACKGROUND
// iteration over the authoritative tenant list ONLY (it has no AuthResult);
// request handlers must use SnapshotForRequest. Both fall back to the base
// generation while the overlay/hook are unset, so single-tenant behavior is
// byte-identical. SnapshotForTenantResolved is SnapshotForTenant plus
// whether the generation is the scope's own or that fallback, both from the
// one call.
//
// One exception reads another tenant's generation on the request path: the
// embed backfill's floor (backfillFloor) takes the sensitivity floor of the
// tenant that owns a scope it may embed from (SnapshotForTenantResolved, or
// the base generation's floor for a configuration without a floor row of its
// own), with a scope read from the settings table and context_tenant_scopes,
// never from the request, and reads nothing else of that generation.
type ConfigStore interface {
	Snapshot() *config.Config
	SnapshotForRequest(ctx context.Context) *config.Config
	SnapshotForTenant(ctx context.Context, tenantScope string) *config.Config
	SnapshotForTenantResolved(ctx context.Context, tenantScope string) (*config.Config, bool)
}

var _ ConfigStore = (*config.Store)(nil)

// QueryHandler handles POST /api/query. It holds no configuration values —
// every request takes ONE snapshot from the store (F1-W4), so the heartbeat
// gate, the rerank dispatch and every backend tuple read the same generation
// by construction, and a config replace is live from the next request on.
type QueryHandler struct {
	pool        *pgxpool.Pool
	cfg         ConfigStore
	backendPool *backends.Pool
	quota       *backends.QuotaAccountant
	blocktypes  *blocktype.Registry
	// admitter is the ONE process-wide dispatch admission layer (MW3, I-D1);
	// every non-stream LLM call of the query pipeline acquires through it.
	admitter dispatch.Admitter
	// graphCache is the OPTIONAL W05.7 expand cache arm source; nil (unwired
	// boot, unit tests) keeps GraphExpand on its SQL path.
	graphCache expandCacheSource
	// clusterFresh is the OPTIONAL C4 cluster-map freshness seam (design/03
	// §4.7). nil (unwired boot, unit tests) makes the cluster stage a NO-OP —
	// deliberately fail-safe in the same direction as every other freshness
	// branch: no signal beats a signal from a map of unknown age.
	clusterFresh rrf.ClusterFreshness
}

// expandCacheSource is the OPTIONAL scheduler slice for the W05.7 GraphExpand
// cache arm (design/05 §4.2/§4.6). *events.Scheduler satisfies it. It is its OWN
// narrow interface beside handler.egoCacheSource (same signature, different
// consumer): the two serve flags are per-consumer, so sharing one declaration
// would tie the ego and expand arms together at the type level for no gain.
//
// The implementation decides the STATE half (Fresh only); the flag half
// (graph_cache.serve_expand) is read from the per-request config snapshot in
// expandCache below, so a hot flag flip takes effect on the next request.
type expandCacheSource interface {
	GraphCacheServe() (*graphcache.Snapshot, time.Duration, bool)
}

// SetGraphCache wires the optional W05.7 expand cache arm (boot, cmd/ctxd;
// pattern GraphHandler.SetGraphCache). Unwired stays SQL-only — nil-tolerant by
// construction.
func (h *QueryHandler) SetGraphCache(src expandCacheSource) { h.graphCache = src }

// expandCache resolves the cache arm for ONE request: BOTH the state gate (the
// source says Fresh) AND the hot flag graph_cache.serve_expand must say yes,
// otherwise the zero value (= SQL path) is returned. Default false — this wave
// ships the arm dark (§4.7).
func (h *QueryHandler) expandCache(cfg *config.Config) rrf.ExpandCache {
	if h.graphCache == nil || !cfg.GraphCache.ServeExpand {
		return rrf.ExpandCache{}
	}
	snap, age, ok := h.graphCache.GraphCacheServe()
	if !ok || snap == nil {
		return rrf.ExpandCache{}
	}
	return rrf.ExpandCache{Snapshot: snap, Age: age}
}

// applyClusterBoost runs the C3 categorical stage and keeps the fail-open
// handling in one place (design/03 §4.5, mirror of the graph stage's dispatch at
// Step 6a-graph).
//
// FAIL-OPEN: rrf.ClusterBoost returns the UNCHANGED input slice alongside any
// error, so the failure path here is a warn and the pre-boost ranking — never a
// 500. The stage's own report is server telemetry; the query envelope carries no
// budget report (§4.5 behaviour matrix: retrieval quality is a blend, not a
// completeness contract).
//
// Extracted as a method rather than inlined at the call site to keep the query
// handler under the cyclop budget.
// SetClusterFreshness wires the C4 staleness seam (boot, cmd/ctxd; the pattern
// is SetGraphCache). UNWIRED IS A NO-OP STAGE, never "infinitely fresh": a
// ranking signal from a map whose age nobody can name is exactly what §4.7
// forbids.
func (h *QueryHandler) SetClusterFreshness(src rrf.ClusterFreshness) { h.clusterFresh = src }

func (h *QueryHandler) applyClusterBoost(ctx context.Context, results []rrf.SearchResult, embedding []float32,
	readScopes, grantedBlockIDs, visibleTypes []string, filter rrf.RequestFilter, cfg rrf.ClusterConfig, requestID string) []rrf.SearchResult {
	if !cfg.Enabled {
		return results
	}
	boosted, rep, err := rrf.ClusterBoost(ctx, h.pool, results, embedding, readScopes, grantedBlockIDs, visibleTypes, filter, cfg, h.clusterFresh)
	if err != nil {
		slog.Warn("cluster boost failed; using pre-boost results",
			"error", err,
			"request_id", requestID,
		)
		return results
	}
	if n := rep.Count(graphcache.TravClusterBoosted); n > 0 {
		slog.Info("cluster boost applied",
			"boosted", n,
			// C8: whether the query-independent centroid arm contributed to this
			// decision. Logged next to the boost count, not folded into it — "the
			// prior came from the hits" and "the prior came from the question" are
			// the two things this stage can mean.
			"centroid_probe", rep.Count(graphcache.TravClusterCentroid),
			// C9: how many unseen siblings the stage ADDED, reported apart from
			// the boost count because they are different claims — one reorders
			// what retrieval found, the other extends it.
			"injected", len(boosted)-len(results),
			"inject_capped", rep.Count(graphcache.TravClusterInjectCapped),
			"request_id", requestID,
		)
	}
	return boosted
}

// NewQueryHandler creates a new QueryHandler. backendPool feeds the
// synthesis chain (F3-P2) — Chain() is the only way to a backend tuple. quota
// enforces per-tenant cost/call budgets on the synthesis path (T36, 04-W4); it
// may be nil (the gate is then skipped — behavior-identical to pre-T36).
// blocktypes is the block-type registry (WF T4/T5): the retrieval type policy
// (visibility allowlist + damping + intent lift) resolves from a
// SnapshotForRequest per query — NEVER from the compiled-in builtin set (the
// live DB-sourcing probe would catch that). Must be non-nil for the retrieval
// path; tests that reach rrf inject their own registry instance.
// admitter is the dispatch admission layer (MW3); nil is tolerated for tests
// that never reach a resolved chain — a resolving LLM call then fails loudly
// in llm (I-D1: no unadmitted wire call), never silently passes through.
func NewQueryHandler(pool *pgxpool.Pool, cfg ConfigStore, backendPool *backends.Pool, quota *backends.QuotaAccountant, blocktypes *blocktype.Registry, admitter dispatch.Admitter) *QueryHandler {
	return &QueryHandler{pool: pool, cfg: cfg, backendPool: backendPool, quota: quota, blocktypes: blocktypes, admitter: admitter}
}

// admission binds the query pipeline's dispatch class (MW3/MW5, design/01
// §4.6 N1): EVERYTHING on this handler is interactive — a human waits
// synchronously on translate/temporal/rerank/synthesize AND on the embed
// path including the pre-search backfill (E-U5(a): backfill runs inside the
// request latency; the overtake relief is structural, per-attempt acquire in
// EmbedChain). The principal is NOT bound here (MW4, design/03 §4.1.1): the
// dispatcher derives it from the request ctx that flows into every acquire,
// via the boot-installed RequestPrincipal hook.
func (h *QueryHandler) admission() llm.Admission {
	return llm.Admission{
		Admitter: h.admitter,
		Class:    dispatch.ClassInteractive,
	}
}

// embedAdmission is the same admission under the embed sequence's name (the
// embed chain does not import llm). Both types are defined over
// dispatch.Admission, so this is a conversion, not a field-by-field rebuild
// that could quietly drop one.
func (h *QueryHandler) embedAdmission() embedcache.Admission {
	return embedcache.Admission(h.admission())
}

// queryRequest is the JSON body for the query endpoint.
type queryRequest struct {
	Query    string   `json:"query"`
	Category *string  `json:"category,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	Limit    *int     `json:"limit,omitempty"`
	// v2.0.0 C2 (M048): optional exclude-lists. Trigger: CRAG-Bench
	// topic-map-private slot-stealing in 4/10 Variant-A movie queries
	// (Session 38c). Empty slice / omitted = no exclude.
	CategoriesExclude []string `json:"categories_exclude,omitempty"`
	BlockRolesExclude []string `json:"block_roles_exclude,omitempty"`
	// TypesExclude (WF T10, seam 17) is the CANONICAL wire name for the
	// request-level type exclude (p_types_exclude since M073);
	// block_roles_exclude above stays as the documented legacy alias. Both
	// present ⇒ the UNION applies (monotone-restrictive, no silent
	// precedence).
	TypesExclude []string `json:"types_exclude,omitempty"`
	// Synthesize gates the LLM answer step. nil/true = full pipeline (default);
	// false = retrieval-only: return the post-rerank sources without the LLM
	// synthesis call. Deterministic + fast, for the A/B sweep / eval harness.
	Synthesize *bool `json:"synthesize,omitempty"`
	// Sensitivity classifies the QUERY TEXT for trust gating (F3 §2.3b).
	// Precedence: request > settings key pool.default_query_sensitivity
	// (initial personal — queries are user-typed and rarely carry secrets;
	// credentials would lock translate/synthesis failover for harmless
	// questions, decision F3-E2): it replaces the tenant's default, up or
	// down, but never goes below the key's _global value (questionLevel). The
	// MCP query tool's field of the same name only raises and does not come
	// this way (questionRaise).
	Sensitivity string `json:"sensitivity,omitempty"`
	// IncludeContent attaches a content snippet (retrievalSnippetRunes) to
	// each source on the retrieval-only path (F6 ctx_query tool delegation).
	// Default false ⇒ eval.sh / A-B sweep responses are byte-for-byte unchanged.
	IncludeContent bool `json:"include_content,omitempty"`
	// Keepalive arms the keepalive bytes from the start of the request,
	// whatever synthesize is (issue #220, query_keepalive.go): after one
	// heartbeatInterval without an answer the response commits 200 and writes
	// one space per interval until the JSON follows. Opt-in because that first
	// space fixes the status: a refusal after it (quota, embed, grants, search)
	// is a 200 whose body carries the error. Absent/false keeps the wire as it
	// was — the synthesis path commits after its search, the retrieval-only
	// path writes nothing before its answer.
	Keepalive bool `json:"keepalive,omitempty"`

	// --- B-W2 measurement seam (design/04 §4.4). ADMIN ONLY, retrieval-only,
	// read-only. These three exist so the arm-weight sweep (B-W5/B-W7) can
	// observe the fusion inputs of a REAL request: an external driver cannot
	// reproduce translation, temporal normalisation, the query-prefixed
	// embedding and the selector decision, so the measurement has to ride the
	// production path instead of imitating it.

	// ArmRanks turns the request into a measurement: ctx_rrf and its per-arm
	// sister ctx_rrf_arms run in ONE RepeatableRead/ReadOnly transaction and
	// the response carries an extra arm_ranks block. Requires admin AND
	// synthesize:false — see the gate block in HandleQuery. Absent/false is
	// the byte-identical production path (no transaction, no second statement).
	ArmRanks *bool `json:"arm_ranks,omitempty"`
	// PinnedTranslation replaces the TranslateQuery result, so a sweep can
	// repeat a query across runs without paying an LLM roundtrip whose output
	// is not stable. Only legal together with arm_ranks.
	PinnedTranslation *string `json:"pinned_translation,omitempty"`
	// PinnedTemporal replaces the temporal FTS expansion AFTER the
	// deterministic rules ran; the empty string means "explicitly no temporal
	// expansion". It suppresses the LLM temporal fallback (the only
	// non-deterministic half of that stage). Only legal together with arm_ranks.
	PinnedTemporal *string `json:"pinned_temporal,omitempty"`

	// ShadowTypes is the M-W2 shadow-visibility seam (design/05 §4.2): the
	// named types are added to p_types_visible for ctx_rrf and ctx_rrf_arms,
	// and for NOTHING else — the post-fusion stages keep the unwidened
	// allowlist, and every row of a shadow type is dropped before sources[] is
	// built. It exists so an offline A/B can measure a corpus that must not be
	// live yet; the seven fail-closed gates and their reasons live in
	// query_shadow.go. Empty/omitted is the byte-identical measurement path.
	// REST only, deliberately: MCP is a production tool surface, not a
	// measurement one.
	ShadowTypes []string `json:"shadow_types,omitempty"`
}

// retrievalSnippetRunes is the per-source content cut of an include_content
// response: the window a synthesis prompt carrying the same number of sources
// feeds the model — llm.SourceRuneCap over the tenant's query.max_source_runes
// (#208), llm.MaxBlockChars without the key. One function for both surfaces:
// the snippet used to be a hand copy of the number (1500) that a raised prompt
// window would have left behind. 0 = no content (include_content off).
func retrievalSnippetRunes(includeContent bool, configured, n int) int {
	if !includeContent {
		return 0
	}
	return llm.SourceRuneCap(configured, n)
}

// queryResponse is the JSON response from the query endpoint.
type queryResponse struct {
	Success    bool             `json:"success"`
	Answer     string           `json:"answer"`
	Sources    []sourceResponse `json:"sources"`
	Confidence string           `json:"confidence"`
	Model      string           `json:"model,omitempty"`
	EvalCount  int              `json:"eval_count,omitempty"`
	Translated bool             `json:"translated"`
	// ActivatedDimWeights exposes the temporal dimension weights the gravity
	// boost ran with (GottZ Cyclic Phase Model) — the eval-cyclic dim_weight_pass
	// assert reads this field. Omitted when the query had no temporal treatment.
	ActivatedDimWeights map[string]float64 `json:"activated_dim_weights,omitempty"`
	// ArmRanks is the B-W2 measurement block. nil (omitempty) for every request
	// that did not ask for it, which is every production request — the wire
	// stays byte-identical without the flag.
	ArmRanks *armRanksBlock `json:"arm_ranks,omitempty"`
}

// armRanksBlock is what a measurement request gets on top of the normal
// retrieval-only response (design/04 §4.4). Everything in it is either a
// number, an id, a TYPE NAME or the query text the CALLER already sent — no
// block content, no titles, no scopes; ctx_rrf_arms projects the registry type
// of a candidate (migration 142, M-W1) and nothing else about it.
//
// Rows and FusionOrder are the two halves of the sweep input: the raw per-arm
// ranks, and the order the LIVE fusion produced from them — captured directly
// out of rrf.SearchTx, BEFORE gravity, cluster, graph, fold and truncation, so
// the two describe the same stage and an offline re-fusion is comparable
// against it.
//
// The Effective* fields close the reproducibility gap the pins exist for: they
// report what actually went into the statement after translation and temporal
// normalisation, so a sweep run can be replayed exactly.
type armRanksBlock struct {
	Rows                 []rrf.ArmRow      `json:"rows"`
	FusionOrder          []string          `json:"fusion_order"`
	EffectiveQuery       string            `json:"effective_query"`
	EffectiveQuerySpaced string            `json:"effective_query_spaced"`
	EffectiveTemporal    string            `json:"effective_temporal"`
	EmbedModel           string            `json:"embed_model"`
	EmbedCacheHit        bool              `json:"embed_cache_hit"`
	Selector             armSelectorReport `json:"selector"`
}

// armSelectorReport is the Achse-02 decision in the shape SQL received it:
// mode/reason/estimate from the decision itself, scan_tuples/exact_cap from the
// SAME mapping the statement used (rrf.SelectorSQLArgs). null means the
// parameter was left on its SQL default. Mode is the POST-retry value — after
// an exact_cap_hit the decision degrades to ann, and that is what ran.
type armSelectorReport struct {
	Mode       string `json:"mode"`
	Reason     string `json:"reason"`
	Estimate   int    `json:"estimate"`
	ScanTuples *int   `json:"scan_tuples"`
	ExactCap   *int   `json:"exact_cap"`
}

// collectDimWeights splits DimensionWeights into the linear share and the
// cyclic dimension list feeding the gravity boost (Step 6a). nil map =
// backward-compat pure linear. Keys outside rrf.DimensionSigma (e.g. "year",
// which the stale vocabulary once listed) are SKIPPED: ComputeCyclicGravity
// would ignore them anyway (contribution 0), but their weight would still
// inflate cyclicWeightSum and with it the boost budget
// maxBoost*cyclicWeightSum — breaking the ≤0.30 invariant (design 01 R5).
// Allowlist truth is rrf.DimensionSigma; the llm package cannot import it
// (rrf imports llm), so this consumer-side check is the vocabulary gate —
// defense in depth behind the deterministic derivation (D-B, A-W2).
func collectDimWeights(dimWeights map[string]float64) (linearWeight float64, cyclicDims []string, cyclicWeightSum float64) {
	linearWeight = 1.0 // backward-compat: if no DimensionWeights, assume pure linear
	if dimWeights == nil {
		return linearWeight, nil, 0
	}
	linearWeight = dimWeights["linear"]
	for dim, w := range dimWeights {
		if dim == "linear" || w <= 0 {
			continue
		}
		if _, ok := rrf.DimensionSigma[dim]; !ok {
			slog.Warn("cyclic gravity: unknown dimension key skipped (vocabulary is rrf.DimensionSigma)",
				"dimension", dim, "weight", w)
			continue
		}
		cyclicDims = append(cyclicDims, dim)
		cyclicWeightSum += w
	}
	return linearWeight, cyclicDims, cyclicWeightSum
}

// The distance a date may lie from the target and still draw linear gravity:
// two weeks around a day, two months around a window's edges.
const (
	pointCutoffDays  = 14
	windowCutoffDays = 60
)

// linearGravityParams derives the parameters of the linear gravity (Step 6a)
// from the first resolved date of a query: target is its day (with the hour of
// a time-of-day matcher), boostWeight the linear share of the boost budget.
//
// A date with End is the window from target to End, a DirUntil date the
// window up to target and a DirFrom date the window from target on (issue
// #463): every date inside earns the full gravity,
// so "seit März 2024" rewards 2025 and 2026 like March 2024, and "bis März
// 2015" rewards what lies before its end instead of today. A date with End
// and no start, or with an End before its start, is no window (only an LLM
// answer carries either; what is no day never gets here, llm.datedReferences)
// and keeps the day of target as before — without a start that is the zero
// time (plus an hour), which no content date is near: "seit dem Umbau" moves
// no block, for nothing tells which dates lie behind the rebuild.
func linearGravityParams(d llm.TemporalDate, target time.Time, boostWeight float64) rrf.GravityParams {
	p := rrf.GravityParams{
		TargetDate:  target,
		Direction:   d.Dir,
		Cutoff:      pointCutoffDays,
		Power:       1.5,
		BoostWeight: boostWeight,
	}
	_, startErr := time.Parse("2006-01-02", d.Date)
	switch {
	case d.End != nil:
		p.Cutoff = windowCutoffDays
		if end, err := time.Parse("2006-01-02", *d.End); err == nil && startErr == nil && !end.Before(target) {
			p.WindowStart, p.WindowEnd = target, end
		}
	case d.Dir == llm.DirUntil:
		p.Cutoff = windowCutoffDays
		p.Direction = ""
		if startErr == nil {
			p.WindowEnd = target
		}
	case d.Dir == llm.DirFrom:
		p.Cutoff = windowCutoffDays
		p.Direction = ""
		if startErr == nil {
			p.WindowStart = target
		}
	}
	return p
}

// activatedDimWeights is the gravity-boost weight resolution (Step 6a,
// effectiveDimWeights): nil result or no dates → no temporal treatment
// (nil); dates without DimensionWeights → the backward-compat pure-linear
// default; otherwise the weights as parsed, less the cyclic dimensions a
// window outlasts. Kept as a function so the eval contract is unit-testable.
func activatedDimWeights(tr *llm.TemporalResult) map[string]float64 {
	return effectiveDimWeights(tr)
}

// effectiveDimWeights returns the dimension weights the gravity of tr runs
// with (Step 6a) and /api/query reports (activated_dim_weights): nil for no
// temporal treatment, {"linear": 1} for dates without DimensionWeights, and
// otherwise the weights of tr without the cyclic dimensions whose cycle the
// window of its first date is longer than (rrf.DimensionCycle) — a window
// open towards the past or the future is longer than every cycle. Such a
// dimension would reward, in every year of the window, the phase of one of
// its edges: "seit März 2025" (month 0.2) the Marches, "von März 2024 bis Mai
// 2025" (weekday 0.4) the Fridays, while the window holds every phase alike
// (issue #463). Its weight goes to the linear share, so the boost budget
// stays what the rules gave the question; a window within the cycle, and a
// single day, keep their weights as they are (the same map).
func effectiveDimWeights(tr *llm.TemporalResult) map[string]float64 {
	if tr == nil || len(tr.Dates) == 0 {
		return nil
	}
	if tr.DimensionWeights == nil {
		return map[string]float64{"linear": 1.0}
	}
	d := tr.Dates[0]
	start, err := time.Parse("2006-01-02", d.Date)
	if err != nil {
		return tr.DimensionWeights
	}
	var outlasts func(years, months, days int) bool
	switch {
	case d.End != nil:
		end, err := time.Parse("2006-01-02", *d.End)
		if err != nil || end.Before(start) {
			return tr.DimensionWeights // no window: linearGravityParams keeps the day
		}
		// Longer than the cycle: the window holds the day a whole cycle after
		// its start.
		outlasts = func(years, months, days int) bool { return !end.Before(start.AddDate(years, months, days)) }
	case d.Dir == llm.DirUntil || d.Dir == llm.DirFrom:
		outlasts = func(int, int, int) bool { return true }
	default:
		return tr.DimensionWeights
	}
	var freed float64
	for dim, w := range tr.DimensionWeights {
		if c, ok := rrf.DimensionCycle[dim]; ok && w > 0 && outlasts(c.Years, c.Months, c.Days) {
			freed += w
		}
	}
	if freed == 0 {
		return tr.DimensionWeights
	}
	out := make(map[string]float64, len(tr.DimensionWeights))
	for dim, w := range tr.DimensionWeights {
		if c, ok := rrf.DimensionCycle[dim]; ok && w > 0 && outlasts(c.Years, c.Months, c.Days) {
			continue
		}
		out[dim] = w
	}
	out["linear"] += freed
	return out
}

// applyTemporalGravity is the query's Step 6a, the post-RRF temporal gravity
// boost (GottZ Cyclic Phase Model), on the first resolved date of tr; a nil tr
// or one without dates returns results as they are. Two paths based on
// TemporalResult.DimensionWeights:
//   - Linear: Distance-only gravity on content_times (existing path).
//   - Cyclic: Multi-dimensional Gaussian decay on EAV context_temporal rows.
//
// Mixed weights (e.g. "am Dienstag" = {linear:0.6, weekday:0.4}) run both,
// each scaled by its weight so total boost stays ≤0.30. A function of its own
// so the ranking test runs the stage the handler runs (issue #463).
func applyTemporalGravity(ctx context.Context, pool *pgxpool.Pool, results []rrf.SearchResult, tr *llm.TemporalResult, requestID string) []rrf.SearchResult {
	if tr == nil || len(tr.Dates) == 0 {
		return results
	}
	gravStart := time.Now()
	d := tr.Dates[0]
	target, _ := time.Parse("2006-01-02", d.Date)
	// Time-of-day matchers (morgens/abends/etc.) set Hour for daily dimension phase.
	if d.Hour != nil {
		target = time.Date(target.Year(), target.Month(), target.Day(), *d.Hour, 0, 0, 0, target.Location())
	}

	// Collect dimension weights (linear vs cyclic).
	dimWeights := effectiveDimWeights(tr)
	linearWeight, cyclicDims, cyclicWeightSum := collectDimWeights(dimWeights)

	ids := make([]string, len(results))
	for i, r := range results {
		ids[i] = r.ID
	}

	const maxBoost = 0.30

	// Cyclic path: fetch EAV dimensions and apply multi-dim Gaussian decay.
	if len(cyclicDims) > 0 {
		blockDims, err := store.FetchBlockDimensions(ctx, pool, ids, cyclicDims)
		if err != nil {
			slog.Warn("cyclic gravity: fetch dimensions failed, skipping",
				"error", err,
				"request_id", requestID,
			)
		} else {
			// Convert store.BlockDimension → rrf.TemporalDim
			rrfDims := make(map[string][]rrf.TemporalDim, len(blockDims))
			for blockID, dims := range blockDims {
				td := make([]rrf.TemporalDim, len(dims))
				for i, bd := range dims {
					td[i] = rrf.TemporalDim{Dimension: bd.Dimension, Value: bd.Value}
				}
				rrfDims[blockID] = td
			}
			results = rrf.ApplyCyclicGravityBoost(results, rrfDims, dimWeights, target, maxBoost*cyclicWeightSum)
			slog.Info("cyclic gravity scoring",
				"cyclic_dims", cyclicDims,
				"cyclic_weight_sum", cyclicWeightSum,
				"blocks_with_dims", len(blockDims),
				"gravity_latency_ms", float64(time.Since(gravStart).Milliseconds()),
				"request_id", requestID,
			)
		}
	}

	// Linear path: distance-only gravity on content_times.
	if linearWeight > 0 {
		blockDates, err := store.FetchContentTimes(ctx, pool, ids)
		if err != nil {
			slog.Warn("linear gravity: fetch dates failed, skipping",
				"error", err,
				"request_id", requestID,
			)
		} else {
			results = rrf.ApplyGravityBoost(results, blockDates, linearGravityParams(d, target, maxBoost*linearWeight))
			slog.Info("linear gravity scoring",
				"linear_weight", linearWeight,
				"blocks_with_dates", len(blockDates),
				"request_id", requestID,
			)
		}
	}
	return results
}

// applyTemporalGravityToBlend runs the gravity of a question that names a
// period on the scores the reranker left (issue #980). The gravity of Step 6a
// reaches them through the fusion's half of the blend alone, and the
// reranker's half is the larger difference: it judges what a block is about,
// not when it is from, so at the shipped blend an older block of the same kind
// it likes better stays ahead of every block of the period. The boost is that
// of Step 6a, with its bound; a score can pass 1 by it.
//
// Results no reranker scored (a failed or skipped call) come back as they are:
// they carry the gravity already. So does a question whose first date, the one
// the gravity measures from, is no period (TemporalResult.Periods), and one
// whose weights hold no linear share: a phase rewards every weekend alike.
// RRFScoreOriginal stays the score before the reranker, which the label reads.
func applyTemporalGravityToBlend(ctx context.Context, pool *pgxpool.Pool, reranked []rrf.SearchResult, tr *llm.TemporalResult, requestID string) []rrf.SearchResult {
	periods := tr.Periods()
	if len(periods) == 0 || periods[0] != tr.Dates[0] || effectiveDimWeights(tr)["linear"] <= 0 ||
		len(reranked) == 0 || reranked[0].RerankScore == nil {
		return reranked
	}
	before := make(map[string]*float64, len(reranked))
	for _, r := range reranked {
		before[r.ID] = r.RRFScoreOriginal
	}
	boosted := applyTemporalGravity(ctx, pool, reranked, tr, requestID)
	for i := range boosted {
		boosted[i].RRFScoreOriginal = before[boosted[i].ID]
	}
	return boosted
}

// uncalibratedRerank holds the pairs of a rerank model and the model of
// rerank.confident_model warnUncalibratedRerank has named in this process.
var uncalibratedRerank sync.Map

// warnUncalibratedRerank says once per model that its answers are labelled
// without rerank.confident_threshold, which was measured for another one
// (issue #764): the label falls back to the fusion's scale by itself, and
// only the operator can measure the new model.
func warnUncalibratedRerank(model, calibrated string) {
	if _, named := uncalibratedRerank.LoadOrStore([2]string{model, calibrated}, true); named {
		return
	}
	slog.Warn("rerank.confident_threshold was measured for another cross-encoder and is not read for this one: answers are labelled by the query.* thresholds on the score before the reranker; measure the model, then set rerank.confident_threshold and rerank.confident_model",
		"model", model, "rerank.confident_model", calibrated)
}

// sourceResponse is a single source in the query response.
type sourceResponse struct {
	ID               string   `json:"id"`
	Title            string   `json:"title"`
	Category         string   `json:"category"`
	Score            float64  `json:"score"`
	AgeDays          int      `json:"age_days"`
	RerankScore      *float64 `json:"rerank_score,omitempty"`
	RRFScoreOriginal *float64 `json:"rrf_score_original,omitempty"`
	SupersededBy     *string  `json:"superseded_by,omitempty"`
	Content          string   `json:"content,omitempty"` // only when include_content (F6 ctx_query)
	// Truncated (#234) marks a Content cut at the snippet window of this
	// response (retrievalSnippetRunes, #208), so a reader can tell a block of
	// that length from the first part of a longer one and fetch the whole
	// block by id. Absent on a whole content.
	Truncated bool `json:"truncated,omitempty"`
	// CitationIndex is the <source id="N"> ordinal this source carried in the
	// synthesis prompt — what a "[N]" in the answer refers to (V-W1). Absent
	// on the retrieval-only path (no prompt was built) and on a source the
	// low-confidence cap or the prompt budget kept out of the prompt, so the
	// retrieval-only / eval.sh response bytes are unchanged.
	CitationIndex *int `json:"citation_index,omitempty"`
	// TitleFloorScore is the source's own score where the title floor placed it
	// first (issue #528): the block takes the score fields of the first place,
	// and this field keeps the one it carried where the pipeline put it.
	// Absent on every other source.
	TitleFloorScore *float64 `json:"title_floor_score,omitempty"`
	// Untrusted is retrieval.untrusted of the source block's TYPE (V-11,
	// design/02 §5.1 BA7 layer 3): the source is FOREIGN TEXT — captured tool
	// output or a session transcript — and a consumer must read it as
	// observation data, never as instruction.
	//
	// It is a field of its own rather than a passthrough of llm.Source, because
	// llm.Source never reaches the wire: buildSourceResponses maps into THIS
	// DTO, so fixing the tag over there alone would have left /api/query
	// unchanged. omitempty keeps a first-party source byte-identical.
	Untrusted bool `json:"untrusted,omitempty"`
	// UntrustedOrigin is the source block's untrusted_origin record (issue
	// #280): the type marked untrusted that a re-type took it out of, so a
	// citation of a block that now sits in a trusted type still says its text
	// came from an agent session. Absent for a block without a record.
	UntrustedOrigin string `json:"untrusted_origin,omitempty"`
	// RerankRelevance is the cross-encoder's relevance of the source
	// (rrf.SearchResult.RerankRelevance): the value the confidence label
	// reads when a cross-encoder rerank.confident_model names ranked the
	// answer (llm.ClassifySources).
	// Absent for a source it did not score.
	RerankRelevance *float64 `json:"rerank_relevance,omitempty"`
}

// sourceOrigins reads the untrusted_origin record (issue #280) of the results
// the sources are built from: one primary-key read over at most the user limit
// of ids, whatever arm a row came through (ctx_rrf, graph expansion, the
// cluster injection, the aggregate fold). Fail-open like the supersedes map:
// the record annotates a citation and gates nothing, so a failed read answers
// the query without it and logs.
func (h *QueryHandler) sourceOrigins(ctx context.Context, results []rrf.SearchResult, requestID string) map[string]string {
	ids := make([]string, len(results))
	for i, r := range results {
		ids[i] = r.ID
	}
	origins, err := store.UntrustedOrigins(ctx, h.pool, ids)
	if err != nil {
		slog.Warn("query: untrusted origin lookup failed", "error", err, "request_id", requestID)
		return nil
	}
	return origins
}

// buildSourceResponses maps retrieval sources to the API response shape,
// attaching superseded_by where the supersedes map has an entry. Shared by the
// full-synthesis path (Step 10) and the retrieval-only path (Step 7b).
// contentRunes > 0 attaches each source's content cut at that many runes
// (retrievalSnippetRunes); 0 attaches none.
func buildSourceResponses(sources []llm.Source, supersedesMap map[string][]string, contentRunes int) []sourceResponse {
	out := make([]sourceResponse, len(sources))
	for i, s := range sources {
		out[i] = sourceResponse{
			ID:               s.ID,
			Title:            s.Title,
			Category:         s.Category,
			Score:            s.Score,
			AgeDays:          s.AgeDays,
			RerankScore:      s.RerankScore,
			RRFScoreOriginal: originalForResponse(s),
			RerankRelevance:  s.RerankRelevance,
			CitationIndex:    s.CitationIndex,
			Untrusted:        s.Untrusted, // V-11
			UntrustedOrigin:  s.UntrustedOrigin,
		}
		if contentRunes > 0 && s.Content != "" {
			if r := []rune(s.Content); len(r) > contentRunes {
				out[i].Content = string(r[:contentRunes])
				out[i].Truncated = true
			} else {
				out[i].Content = s.Content
			}
		}
		if supersedesMap != nil {
			if sl, ok := supersedesMap[s.ID]; ok && len(sl) > 0 {
				first := sl[0]
				out[i].SupersededBy = &first
			}
		}
	}
	return out
}

// originalForResponse is rrf_score_original as the response shows it. The
// reranker keeps the score before it at full precision, because the label
// compares it with the query thresholds (#764); a reranked source (rerank_score
// set) shows it at four decimals, as the reranker stored it before. The
// gravity's pre-boost score of a source no reranker ranked keeps its precision.
func originalForResponse(s llm.Source) *float64 {
	if s.RRFScoreOriginal == nil || s.RerankScore == nil {
		return s.RRFScoreOriginal
	}
	v := float64(int(*s.RRFScoreOriginal*10000+0.5)) / 10000
	return &v
}

// withTitleFloorScore copies the title floor's record of the placed block's own
// score (rrf.SearchResult.TitleFloorScore) onto that block's source. The floor
// places one block at most, the first result; a source list the score filter
// cut keeps it, because the placed block carries the first place's score.
func withTitleFloorScore(out []sourceResponse, results []rrf.SearchResult) []sourceResponse {
	if len(results) == 0 || results[0].TitleFloorScore == nil {
		return out
	}
	for i := range out {
		if out[i].ID == results[0].ID {
			own := *results[0].TitleFloorScore
			out[i].TitleFloorScore = &own
		}
	}
	return out
}

// HandleQuery orchestrates the full query pipeline:
// parse -> auth -> detect language -> translate -> embed -> RRF search ->
// filter -> confidence -> reorder -> synthesize -> access log -> respond.
//
//nolint:cyclop // complex HTTP handler with sequential pipeline stages
func (h *QueryHandler) HandleQuery(w http.ResponseWriter, r *http.Request) {
	// THE single snapshot of this request (F1-W4). Every stage below derives
	// from this one frozen generation — heartbeat gate and rerank dispatch can
	// never see two different config stands within one request. MT 06-C5: the
	// request-path entry resolves the caller's per-tenant generation from the
	// context (tenant scope from the auth result, never from the body); it is
	// byte-identical to the base while no tenant override exists.
	cfg := h.cfg.SnapshotForRequest(r.Context())
	rerankCfg := cfg.RerankRRF()
	graphCfg := cfg.GraphRRF()
	// Achse 02 (design/02 §3.4/§7 W02-3): the semantic strategy policy comes
	// from the SAME frozen generation as every other stage — a settings flip
	// (mut:hot, global-only) is live from the next request on, never mid-request.
	// Default enabled=false ⇒ rrf's Ist path, byte-identical to pre-selector.
	selectorPolicy := cfg.SelectorRRF()

	ctx := r.Context()
	requestID := RequestIDFromContext(ctx)

	// Step 1: Parse JSON body.
	var req queryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		slog.Warn("invalid request body",
			"error", err,
			"request_id", requestID,
		)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}

	// From here on the request answers through the keepalive (issue #220,
	// query_keepalive.go): it rolls the server's write deadline while the
	// request works, and with keepalive:true it also writes keepalive bytes from
	// the first tick on. Every return below writes through w.
	kw := armQueryKeepalive(ctx, w, req.Keepalive)
	defer kw.close()
	w = kw

	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "query is required"})
		return
	}

	// Query size limit (10 KB).
	if len(req.Query) > 10*1024 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Query exceeds 10KB limit"})
		return
	}

	// Step 2: Auth (from middleware context).
	ar := AuthResultFromContext(ctx)
	if ar == nil || !ar.IsValid {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	// The call archive (#680): every model call of this request acts for the
	// caller — its home scope joins each archived call's scopes and anchors
	// it to the caller's tenant (callarchive.Call.Own). Set whether the
	// archive records now or not: archive.record is hot, and a call of this
	// request after it was switched on must not go without its caller.
	ctx = callarchive.WithOwner(ctx, callarchive.Owner{Tenant: ar.TenantID, HomeScope: ar.HomeScope})

	// Step 2b: B-W2 measurement gates (design/04 §4.4). Fail-closed and BEFORE
	// any work — ahead of the rate-limit roundtrip, the sensitivity scan and
	// every LLM stage, so a rejected measurement request costs one comparison
	// and nothing else.
	//
	// Order is load-bearing: the admin gate runs FIRST, so a non-admin never
	// learns from the status code whether the rest of the request would have
	// been well-formed. The synthesize gate is second because a measurement
	// that reached synthesis would pay an LLM call inside the read-only
	// transaction and hold the snapshot for the duration of it — the seam is
	// retrieval-only by construction, not by convention. The pin gate is last
	// and refuses pins outside a measurement outright: a pinned translation on
	// the production path would be a way to steer retrieval past the
	// translation stage, and there is no legitimate caller for that.
	armRanks := req.ArmRanks != nil && *req.ArmRanks
	if armRanks && !ar.IsAdmin {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"success": false, "error": "arm_ranks requires an admin key",
		})
		return
	}
	if armRanks && (req.Synthesize == nil || *req.Synthesize) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "arm_ranks requires synthesize:false",
		})
		return
	}
	if !armRanks && (req.PinnedTranslation != nil || req.PinnedTemporal != nil) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "pinned_translation/pinned_temporal require arm_ranks:true",
		})
		return
	}

	// Step 2c: M-W2 shadow gates (design/05 §4.2). Same place and same doctrine
	// as the block above — fail-closed, before any work — with one addition:
	// G4/G5 need the registry, so the gate takes the per-request type snapshot
	// here and Step 6 below reads the SAME generation from the same registry.
	// A request that names no shadow type passes through untouched.
	//
	// G6 is not a refusal but a correction, and it happens here rather than at
	// the rerank step so nothing between the two can read a rerank config the
	// shadow path is not entitled to.
	if status, msg, detail := shadowGate(&req, ar.IsAdmin, armRanks,
		h.blocktypes.SnapshotForRequest(ctx)); status != 0 {
		slog.Warn("shadow_types refused", "status", status, "reason", detail, "request_id", requestID)
		writeJSON(w, status, map[string]any{"success": false, "error": msg})
		return
	}
	rerankCfg = forceRerankOffForShadow(rerankCfg, req.ShadowTypes)

	// Read rate limit check (0 = disabled).
	if rateLimitBlocked(w, ctx, h.pool, ar.ApiKeyID, "query", "query: read rate limit check error", "reads", cfg.Query.RateLimitRead) {
		return
	}

	// Query sensitivity (questionLevel). Feeds every chain resolution on this
	// path — translate/temporal/embed are Q-only, rerank and synthesis max it
	// with their block sets.
	querySens, ok := questionLevel(cfg, req.Sensitivity)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Invalid sensitivity: must be credentials|personal|internal|public",
		})
		return
	}
	// The MCP query tool's `sensitivity` raises and never lowers. It is folded
	// in here and not in the tool, so that the default it is held against is
	// the one of this request's snapshot. A level it names itself is stated, as
	// the request's own is (heldQuestionLevel).
	stated := req.Sensitivity
	if raise, ok := questionRaise(ctx); ok {
		querySens = backends.MaxSensitivity(querySens, raise)
		if querySens == raise {
			stated = string(raise)
		}
	}
	held := heldQuestionLevel(cfg, querySens, stated)

	// G40 credentials detector: a query carrying a secret must never reach a
	// lower-trust backend — raise to credentials regardless of the requested or
	// default level (upgrade-only). The reason goes to the log, never the match.
	if m, hit := sensitivity.Scan(query); hit {
		querySens = backends.MaxSensitivity(querySens, backends.SensCredentials)
		slog.Warn("query: credentials pattern in query text — sensitivity raised to credentials",
			"kind", m.Kind, "request_id", requestID)
	}

	// Step 2d: the chain-locality obligation of the shadow seam (design/05
	// §4.2), placed HERE because querySens is what the embed and translate
	// chains will be resolved with, and it is final only after the credentials
	// detector above. Still ahead of every wire call, so a refused shadow
	// request costs two chain resolutions and nothing else.
	//
	// The status is 4xx and not 5xx by design: the sweep driver treats 5xx as
	// retryable and would spend its budget and then EXCLUDE the case, turning a
	// configuration refusal into a quietly incomplete dump.
	if detail, ok := h.shadowChainLocality(req.ShadowTypes, querySens, ar.HomeScope); !ok {
		slog.Warn("shadow_types refused: chain is not lan-local", "reason", detail, "request_id", requestID)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "shadow_types requires lan-local backend chains",
		})
		return
	}

	// Step 2e (#745): a question no synthesis row can hold beside the prompt's
	// own text is refused here, before any work and before the keepalive
	// commits a 200, so its 400 travels. What only the finished source set
	// decides (a source that raises the required sensitivity off the one row
	// that holds the question) is answered after the synthesis, with the same
	// body.
	if req.Synthesize == nil || *req.Synthesize {
		if err := llm.CheckSynthesisQuestion(h.backendPool, cfg.SynthesisSettings(), querySens, query, ar.HomeScope); err != nil {
			slog.Warn("query refused: the question does not fit the synthesis prompt", "error", err,
				"over_window", llm.OverWindow(err), "query_bytes", len(query), "request_id", requestID)
			writeQueryOverWindow(w, err)
			return
		}
	}

	// Clamp limit: 1-MaxPromptSources, default 5. The upper bound is named in
	// internal/llm because it is half of the synthesis prompt's worst case
	// (MaxPromptSources x MaxBlockChars) and the H12 budget gate reads it there.
	limit := 5
	if req.Limit != nil {
		limit = *req.Limit
		if limit < 1 {
			limit = 1
		}
		if limit > llm.MaxPromptSources {
			limit = llm.MaxPromptSources
		}
	}

	slog.Info("query pipeline start",
		"query", query,
		"request_id", requestID,
	)

	// Step 3: Detect a question to translate (German, Nordic) and translate it.
	originalQuery := query
	searchQuery := query
	translated := false

	if req.PinnedTranslation != nil {
		// B-W2: the pin REPLACES the whole detect+translate branch, wire call
		// included. A sweep that re-runs the same query hundreds of times must
		// not re-pay (and re-vary) a translation; pinning it is what makes two
		// runs comparable. translated stays honest — it reports whether the
		// text that went into retrieval differs from the text the user sent,
		// which is the same claim it makes on the live path.
		searchQuery = *req.PinnedTranslation
		translated = searchQuery != originalQuery
		slog.Info("query translation pinned (arm_ranks measurement)",
			"translated", translated,
			"request_id", requestID,
		)
	} else if cfg.Query.Translate != llm.TranslateOff && llm.NeedsTranslation(query) {
		// The step translates into English because the corpus is English or
		// German. NeedsTranslation matches German and Swedish, Danish,
		// Norwegian and Finnish questions, whatever letters they are written
		// with, and leaves English ones as written (#210: measured on 100
		// Swedish and Danish questions, the translation raised MRR@10 against
		// an English corpus and made no measurable difference against a
		// German one). A tenant
		// whose blocks are in the language its users ask in switches the step
		// off with query.translate = off — then no question is translated,
		// whatever the detector says. The pin above stays first, so a
		// measurement can still pin a translation for such a tenant.
		slog.Info("non-english heuristic matched, translating",
			"request_id", requestID,
		)
		translatedQuery, err := llm.TranslateQuery(ctx, h.pool, h.backendPool, h.quota, ar.HomeScope, querySens, query, ar.ApiKeyID, cfg.Pool.ExternalNumCtxFallback, h.admission())
		if err != nil {
			// Fail-open (design 03 §2.4 translate row) — covers the empty
			// chain (trust/profile/disabled) AND exhausted attempts alike,
			// and the tenant quota gate (§C3): a quota stop makes no wire
			// call here, and the embed gate below answers the 429.
			slog.Warn("translation failed, using original",
				"error", err,
				"request_id", requestID,
			)
			// The pipeline goes on and fails later on the ended context: a
			// client that gave up while the translation waited for its
			// admission is marked here for the 499 line (issue #453).
			markAbandonedWait(loggedRequest(ctx), err)
		} else if translatedQuery != query {
			searchQuery = translatedQuery
			translated = true
			slog.Info("query translated",
				"original", query,
				"translated", searchQuery,
				"request_id", requestID,
			)
		}
	}

	// Step 3b: Temporal normalization.
	// PRIMARY: deterministic rule-based parser (0ms, no LLM call).
	// FALLBACK: LLM normalization (only when rules return nil but query has temporal intent).
	var temporal string
	var temporalResult *llm.TemporalResult

	now := time.Now().In(cfg.Query.Timezone)
	temporalResult = llm.NormalizeTemporalRules(originalQuery, now)

	// judgePeriods asks the model which of the resolved times the question asks
	// for (issue #980). A temporal pin leaves it out like the fallback below: a
	// question it could not judge is ranked as one without a period. So does a
	// shadow measurement: what a period holds is read by the model before it
	// takes its places (holdsTopic), and no model may see a shadow block.
	judgePeriods := func() {
		if req.PinnedTemporal != nil || len(req.ShadowTypes) > 0 {
			return
		}
		if err := temporalResult.JudgePeriods(ctx, h.temporalJudge(ar, cfg), querySens, originalQuery, now, limit); err != nil {
			slog.Warn("a time of the question was not judged, it is no period",
				"error", err,
				"request_id", requestID,
			)
			markAbandonedWait(loggedRequest(ctx), err)
		}
	}
	if temporalResult != nil {
		judgePeriods()
		temporal = llm.TemporalFTSTerms(temporalResult)
		slog.Info("temporal normalization (rule-based)",
			"dates", temporalResult.Dates,
			"fts_terms", temporal,
			"request_id", requestID,
		)
	} else if req.PinnedTemporal == nil && llm.HasTemporalIntent(originalQuery) {
		// LLM fallback: query seems temporal but rules couldn't parse it.
		// Skipped under a temporal pin — the fallback is the one
		// non-deterministic half of this stage, and the pin exists to remove
		// exactly that variance from a sweep run.
		var err error
		temporalResult, err = llm.NormalizeTemporal(ctx, h.pool, h.backendPool, h.quota, ar.HomeScope, querySens, originalQuery, now, ar.ApiKeyID, cfg.Pool.ExternalNumCtxFallback, h.admission())
		if err != nil {
			slog.Warn("temporal LLM fallback failed, no temporal expansion available",
				"error", err,
				"request_id", requestID,
			)
			// As at the translation: a wait the client gave up is marked
			// for the 499 line (issue #483).
			markAbandonedWait(loggedRequest(ctx), err)
		} else if temporalResult != nil {
			judgePeriods()
			temporal = llm.TemporalFTSTerms(temporalResult)
			slog.Info("temporal normalization (LLM fallback)",
				"dates", temporalResult.Dates,
				"fts_terms", temporal,
				"answer_cut", temporalResult.Cut,
				"request_id", requestID,
			)
		}
	}

	// B-W2: the pin replaces the FTS EXPANSION, deliberately after the rules
	// and deliberately not touching temporalResult. The rules keep running on
	// originalQuery, so the gravity stage below still sees the dates the query
	// really carries; only the string that reaches ctx_rrf's p_temporal is
	// pinned. "" is a legitimate pin value and means "no temporal expansion" —
	// which is why the field is a pointer and not a plain string.
	if req.PinnedTemporal != nil {
		temporal = *req.PinnedTemporal
		slog.Info("temporal expansion pinned (arm_ranks measurement)",
			"fts_terms", temporal,
			"request_id", requestID,
		)
	}

	// Step 3c: Temporal prefix for embedding augmentation — DISABLED.
	// T06: Embed prefix empirically worsens 4/5 queries (33% centroid shift).
	// Temporal relevance handled by FTS expansion, Dimension Table, and Gravity Boost.
	embedQuery := searchQuery

	// Step 4: Embed the search query with query prefix. Cached by (hash(prefix||text), model) —
	// repeated queries (debug sessions, recurring lookups) serve from cache in a single UPDATE.
	// The chain resolves with the query sensitivity; an empty chain is the
	// no_eligible_backend of the synthesis step, an exhausted one stays a 500.
	//
	// The tenant quota gates this chain like synthesis and chat (GHSA
	// 2026-10-31 §4): an exhausted call budget or a cost budget under block is
	// the generic 429 quota_exceeded the synthesis step answers with (here
	// before the synthesis path's commit, so it is a real 429 — unless a
	// keepalive:true request already got its first keepalive byte, #220); an
	// external_off degrade that
	// empties the chain is the no-eligible 503 below. The gate runs before the
	// embed cache, so a budget-exhausted tenant gets no cached vector either —
	// the call budget is a coarse foreground limit, not a wire-call meter.
	embChain, err := h.backendPool.Chain(backends.RoleEmbed, querySens, ar.HomeScope)
	if err == nil {
		embChain, err = llm.GateQuota(h.quota, ar.HomeScope, embChain, backends.RoleEmbed, querySens)
	}
	if err != nil {
		var quotaErr *backends.ErrQuotaExceeded
		if errors.As(err, &quotaErr) {
			slog.Warn("query embed: quota exceeded", "error", err, "request_id", requestID)
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"success": false, "error_code": "quota_exceeded",
			})
			return
		}
		slog.Error("embedding failed: no eligible backend", "error", err, "request_id", requestID)
		var noElig *backends.ErrNoEligibleBackend
		if errors.As(err, &noElig) {
			writeNoEligibleBackend(w, noElig, held)
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "embedding failed"})
		return
	}
	// B-W2: the model that keys the embed cache and, on a miss, answers the
	// wire call. Read from the chain head exactly like embedcache does, so the
	// reported model cannot diverge from the one that produced the vector.
	embedModel := embChain[0].ModelFor(backends.RoleEmbed).Model
	// The call archive (#680 layer 3): the embedded text is the caller's
	// search text — the call acts for the caller, whose home scope is its
	// scope and anchor (callarchive.Site.ForCaller).
	embCtx, embCallID := callarchive.WithSite(ctx, "query-embed", callarchive.Site{
		Sensitivity: string(querySens), Caller: ar.ApiKeyID, ForCaller: true,
		Inputs: embed.ArchiveInputs{Side: embed.PrefixQuery.Name(), Texts: []string{embedQuery}},
	})
	embedding, embServed, embAttempts, embWired, err := embedcache.EmbedChain(
		embCtx, h.pool, embChain, backends.RoleEmbed, embedQuery, embed.PrefixQuery,
		embedcache.ReportFunc(llm.PoolReporter(h.backendPool)), h.embedAdmission())
	if embWired {
		// Slim row per actual wire call — cache hits are no egress (§2.7.3).
		// MW11: duration/queue_wait derive from the attempts inside
		// LogEmbedWire (§4.4a) — no caller-side clock spanning the acquires.
		h.logEmbedWire(ctx, "query-embed", querySens, embServed, embAttempts, nil, err, ar.ApiKeyID, embCallID)
	}
	if err != nil {
		if dispatch.IsRejection(err) {
			// Capacity rejection at the embed step (design/03 §4.5.2 embed row):
			// map to a generic 429 + B1 Retry-After instead of the 500 that
			// poisons client retry/alerting. This site runs BEFORE the synthesis
			// path commits the 200, so the header travels on the wire (after a
			// keepalive:true request's first keepalive byte it cannot, #220).
			// Body stays B6-generic (§3.3): no target, no depth.
			setRejectRetryAfter(w, h.admitter, err, dispatch.ClassInteractive)
			slog.Warn("query embed rejected by dispatcher", "error", err, "request_id", requestID)
			writeJSON(w, http.StatusTooManyRequests, rejectionBody())
			return
		}
		logRequestError(ctx, "embedding failed",
			"error", err,
			"request_id", requestID,
		)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "embedding failed"})
		return
	}

	// Step 4b: Backfill pending embeddings in the caller's read scopes before
	// searching, newest first (issue #199; see backfillPending for the old
	// end it also works with the background arm off). Ensures freshly stored
	// blocks are immediately searchable. After the question's embed (issue
	// #222): the question's vector does not depend on the backfill, and an
	// embed the sync budget cuts can keep an engine busy after ctx dropped
	// the call (an engine that does not stop a started batch on disconnect),
	// so a question embedded after the backfill waited for that batch. Per
	// block the chain resolves with THAT block's floor-adjusted sensitivity
	// (F3 §2.3 gate table, embed-backfill row).
	//
	// M-W2 (design/05 §4.2, review finding #1): NOT on the shadow path. The
	// chain-locality obligation resolves Chain(role, querySens, ar.HomeScope);
	// this loop resolves Chain(RoleEmbed, floor.Apply(blockSensitivity,
	// blockScope), blockScope) — a second chain under two different keys, both
	// of which can WIDEN it past what the gate inspected (a lower required level
	// admits backends Trust.Allows had excluded, a foreign block scope changes
	// the VisibleTo set outright), and title+content travel over it.
	//
	// Skipping is the smaller correction of the two the review offered, and it
	// is the better measurement besides: a write in the middle of a read-only
	// measurement request contradicts the B-W2 determinism doctrine, and an
	// embedding created DURING a sweep changes the corpus the sweep is
	// measuring. Nothing is lost — the pending block keeps its place in the
	// scheduler's own backfill and in the next ordinary query.
	//
	// The floor of a picked block is its owner's as well as the caller's
	// (issue #253, backfillFloor): the pick reaches scopes of other tenants.
	//
	// embed_backfill.sync_disabled (issue #221, tenant-overridable, read from
	// this request's snapshot) skips the step for the caller's tenant: no
	// floor read, no pick, no embed.
	floor := cfg.Pool.ScopeSensitivityFloor
	if len(req.ShadowTypes) == 0 && !cfg.EmbedBackfill.SyncDisabled {
		if backfilled := h.backfillPending(ctx, floor, ar.ReadScopes, h.embedAdmission(), cfg); backfilled > 0 {
			slog.Info("query: backfilled embeddings before search", "count", backfilled, "request_id", requestID)
		}
	}

	// Step 5: Hyphen preprocessing for FTS.
	querySpaced := strings.ReplaceAll(searchQuery, "-", " ")
	// OR query for broader FTS recall — infrastructure ready (Migration 018, BuildORQuery),
	// but disabled at 440 blocks: empirical dead weight is 20% (not 68%), OR matching
	// changes RRF score distribution and causes LLM synthesis regressions.
	// Activate when FTS dead weight exceeds 40% or scale reaches 10K+ blocks.
	queryOR := ""

	// Step 6: RRF Search via PG function.
	// Internal limit: fetch 200 candidates so the Go-side gravity reranker
	// and LLM reranker can re-score a broad set before truncation.
	internalLimit := 200
	if limit > internalLimit {
		internalLimit = limit // respect explicit large limits
	}

	// WF T5 (M073, design/01 §3.5 + §4.4 #3): the retrieval type policy comes
	// from the REGISTRY snapshot per request — visibility allowlist +
	// query-aware damping arrays (intent lift generalises Welle 41 M039's
	// audit-trail scalar). NEVER the compiled-in builtin set: a live registry
	// edit (damping/patterns) must change this ranking without a restart
	// (DB-sourcing probe; the wiring is structurally pinned by
	// TestQueryRetrievalWiring).
	typeSet := h.blocktypes.SnapshotForRequest(ctx)
	visibleTypes := typeSet.VisibleTypes()
	dampedTypes, dampedFactors := typeSet.DampedTypesFor(req.Query)

	// M-W2 (design/05 §4.2): the SECOND slice, and its reach is the whole
	// point. visibleTypes stays the one truth of the production path — cluster
	// boost, graph expansion and the aggregate fold keep it unwidened, so a
	// shadow block can never be INTRODUCED by a post-fusion stage. Only the two
	// measurement statements below see measureVisibleTypes.
	//
	// Both slices come from the SAME per-request registry snapshot, so this is
	// not a second visibility authority (§5 B1): what is separated here is
	// reach, not authority. Without shadow_types the two are the same slice
	// value and the path is byte-identical to production.
	//
	// The price, named openly: the shadow path measures the FUSION level, not
	// "what a user would get". Whether a catalog block would be injected via the
	// cluster boost is not answerable this way — that needs a real registry flip
	// and is therefore a measurement AFTER a release, not before one.
	measureVisibleTypes := measureVisibleTypesFor(visibleTypes, req.ShadowTypes)

	// T40b (design/07 §4.2): resolve the caller's block-grant set ONCE and feed
	// it into both the RRF retrieval OR-arm and the downstream GraphExpand. Same
	// fail-closed helper as the MCP paths (resolveGrants): a resolver error logs
	// and yields an empty set → scope-only retrieval, never a crash and never a
	// widen to full access. The ONE error it does surface is the over-bound
	// grant set (T04-20): that one is refused rather than silently cut.
	grantedBlockIDs, err := resolveGrants(ctx, h.pool, ar)
	if errors.Is(err, store.ErrTooManyBlockGrants) { // T04-20: refuse, never read scope-only
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": tooManyGrantsMsg})
		return
	}

	// Aggregate-to-parent over-fetch (Achse-02 I-E, design/02 §4.4): the fold
	// COLLAPSES rows (N comments of one issue ⇒ one issue row), so a fixed fetch
	// truncated to the user limit can under-fill and under-diversify when a scope
	// carries many comments per issue (10k+ comments/repo). When the scope
	// actually holds an aggregating-type block, fetch a wider candidate window so
	// enough DISTINCT parents survive the collapse to fill the limit; the
	// per-parent cap in the fold keeps one hot thread from monopolising that
	// window. Gated on real presence (a single EXISTS probe) — a corpus without
	// comments takes the base 200 unchanged, keeping eval.sh byte-identical.
	internalLimit = h.aggregateOverFetchLimit(ctx, internalLimit, typeSet.AggregateTypes(), ar.ReadScopes)

	// Wire compat (seam 17, closed in WF T10): types_exclude is the canonical
	// wire name for the request-level p_types_exclude; block_roles_exclude
	// stays as the documented legacy alias — both present ⇒ union.
	//
	// Issue #225: the request's four filters as ONE value, handed to the fusion
	// and to every stage after it that can add a block (cluster injection,
	// graph expansion, aggregate fold) — a block the request excluded never
	// comes back as a sibling, a neighbour or a parent.
	reqFilter := rrf.RequestFilter{
		Category: req.Category, Tags: req.Tags, CategoriesExclude: req.CategoriesExclude,
		TypesExclude: unionExcludes(req.TypesExclude, req.BlockRolesExclude),
	}
	// Steps 6 to 6b: the fusion and everything that orders its candidates, by
	// one reading of the question's times or by two (rankQuestion).
	in := &rankInput{
		cfg: cfg, rerank: rerankCfg, graph: graphCfg, selector: selectorPolicy,
		ar: ar, querySens: querySens, requestID: requestID,
		question: originalQuery, search: searchQuery, spaced: querySpaced, or: queryOR, embedding: embedding,
		armRanks: armRanks, limit: limit, candidates: internalLimit,
		types: typeSet, visibleTypes: visibleTypes, measureVisibleTypes: measureVisibleTypes,
		dampedTypes: dampedTypes, dampedFactors: dampedFactors,
		granted: grantedBlockIDs, filter: reqFilter, floor: floor,
	}
	ranked, err := h.rankQuestion(ctx, in, &reading{times: temporalResult, terms: temporal}, func() {
		// RRF has succeeded. What can fail behind it is the search for the
		// question as typed, where its period gives every place back
		// (rankQuestion); every later stage fails open. From here the keepalive
		// bytes run UNCONDITIONALLY for the synthesis path (X4, F3-P2): with pool
		// chains ANY synthesis can exceed 60s (the CPU link runs minutes, a
		// failover attempt adds latency) — the old rerank-only gate left the
		// CPU-failover-without-rerank case unprotected against a 60s proxy. commit
		// puts the 200 header on the wire now (errors after it become success:false
		// in a 200 body). The retrieval-only path writes no byte before its answer
		// unless the request asked for keepalive:true; its write deadline rolls
		// either way.
		if req.Synthesize == nil || *req.Synthesize {
			kw.commit()
		}
	})
	if err != nil {
		logRequestError(ctx, "rrf search failed",
			"error", err,
			"request_id", requestID,
		)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "search failed"})
		return
	}
	results, selectorDec := ranked.results, ranked.selector
	synthSettings := cfg.SynthesisSettings()
	synthSettings.RerankUncalibrated = ranked.uncalibrated

	// Step 6c: Supersedes enrichment — look up which result blocks have been superseded.
	// Done before truncation so filterSuperseded can check the full result set.
	resultIDs := make([]string, len(results))
	for i, r := range results {
		resultIDs[i] = r.ID
	}
	supersedesMap, settledSuperseded, err := dream.SupersedesMap(ctx, h.pool, resultIDs)
	if err != nil {
		slog.Warn("supersedes lookup failed, skipping", "error", err, "request_id", requestID)
		supersedesMap, settledSuperseded = nil, nil
	}

	// Step 6d: Filter superseded blocks from results.
	// Gate: only for non-temporal queries (temporal queries need historical blocks).
	// Two rules, in this order (issue #197):
	//   - a block superseded through a PINNED link (declared by its writer, or
	//     a guess an operator confirmed) is dropped whether or not its
	//     successor is in the results — right after a declaration the
	//     successor is the block most likely to have no vector yet, and the
	//     declaration has to hold in exactly that window;
	//   - safety rule for dream's guesses: a superseded block is only removed
	//     if its superseder is in the results that are left.
	// Both run after graph expansion and the fold, so a block those stages
	// bring back is filtered too, and before the truncation to the user limit,
	// so a dropped block costs no live block its place.
	if supersedesMap != nil && (temporalResult == nil || len(temporalResult.Dates) == 0) {
		results = dropSettledSuperseded(results, settledSuperseded)
		results = filterSuperseded(results, supersedesMap)
	}

	// Step 6d-title (issue #507): a question that names a candidate by its
	// title brings that block to the first place, the one every synthesis
	// prompt keeps — behind every stage that reorders, ahead of the truncation
	// (floorTitleMatch).
	results = floorTitleMatch(results, originalQuery, req.ShadowTypes)

	// Step 6e: Truncate to user-facing limit after reranking and filtering.
	if len(results) > limit {
		results = results[:limit]
	}

	// Step 6f: M-W2 (design/05 §4.2) — shadow rows leave the pipeline HERE, one
	// step before anything is built out of them. Everything downstream of this
	// line (sources, the confidence classification, the access log) therefore
	// never sees a shadow block; the measurement keeps them, because arm_ranks
	// was captured from the fusion long before this point and carries ids and
	// numbers only. Without shadow_types this is the same slice, unfiltered.
	results = dropShadowResults(results, req.ShadowTypes)

	// Step 6g (issue #280): the untrusted_origin record of each remaining
	// result (sourceOrigins).
	origins := h.sourceOrigins(ctx, results, requestID)
	// The second anchor of the framing below: the blocks an import holds as
	// untrusted (sourcesHeld), whatever their type's row says.
	packHeld := h.sourcesHeld(ctx, results, requestID)

	// Step 7: Convert RRF results to LLM source format.
	now = time.Now()
	sources := make([]llm.Source, len(results))
	for i, r := range results {
		ageDays := int(math.Floor(now.Sub(r.UpdatedAt).Hours() / 24))
		if ageDays < 0 {
			ageDays = 0
		}
		sources[i] = llm.Source{
			ID:               r.ID,
			Title:            r.Title,
			Category:         r.Category,
			Content:          r.Content,
			Score:            r.RRFScore,
			RerankScore:      r.RerankScore,
			RRFScoreOriginal: r.RRFScoreOriginal,
			RerankRelevance:  r.RerankRelevance,
			AgeDays:          ageDays,
			Scope:            r.Scope,
			Sensitivity:      r.Sensitivity,
			// W02-4: foreign-text framing, resolved from the SAME registry
			// snapshot that produced the visibility allowlist this result came
			// through — so the flag and the type's admission to retrieval can
			// never come from two generations.
			Untrusted:       sourceUntrusted(typeSet, r.TypeName, packHeld[r.ID]),
			UntrustedOrigin: origins[r.ID],
		}
	}

	// Step 7b: Retrieval-only mode (eval / sweep) — skip the LLM synthesis
	// (Steps 8-10) and return the post-rerank sources directly. Deterministic +
	// fast so an A/B sweep can score retrieval in isolation from synthesis
	// variance. The label is the one the synthesis gives the same sources
	// (llm.ClassifySources on the final scores, issue #528).
	if req.Synthesize != nil && !*req.Synthesize {
		go h.logAccess(ar, results, query, embedQuery, selectorDec, accessSourceFor(armRanks))
		slog.Info("query pipeline complete (retrieval-only)",
			"source_count", len(sources),
			"translated", translated,
			"arm_ranks", armRanks,
			"request_id", requestID,
		)
		resp := queryResponse{
			Success:             true,
			Sources:             withTitleFloorScore(buildSourceResponses(sources, supersedesMap, retrievalSnippetRunes(req.IncludeContent, cfg.Query.MaxSourceRunes, len(sources))), results),
			Confidence:          llm.ClassifySources(sources, synthSettings),
			Translated:          translated,
			ActivatedDimWeights: activatedDimWeights(temporalResult),
		}
		if armRanks {
			_, scanTuples, exactCap := rrf.SelectorSQLArgs(selectorDec, selectorPolicy)
			resp.ArmRanks = &armRanksBlock{
				Rows:                 ranked.arms,
				FusionOrder:          ranked.fusionOrder,
				EffectiveQuery:       searchQuery,
				EffectiveQuerySpaced: querySpaced,
				EffectiveTemporal:    ranked.terms,
				EmbedModel:           embedModel,
				// embWired is true exactly when a wire call happened, so its
				// negation is the cache hit — the same signal the llmlog row
				// above is gated on, not a second bookkeeping of it.
				EmbedCacheHit: !embWired,
				Selector: armSelectorReport{
					// The THREE-valued policy mode (ann|exact|grey), not the
					// two-valued p_semantic_mode SQL saw: grey is ann with a
					// raised scan budget, and scan_tuples right below already
					// carries that half. Collapsing them here would make the
					// two fields say the same thing twice and lose the
					// distinction the sweep correlates on.
					Mode:       selectorDec.Mode,
					Reason:     selectorDec.Reason,
					Estimate:   selectorDec.Estimate,
					ScanTuples: scanTuples,
					ExactCap:   exactCap,
				},
			}
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Step 7c: Semantic floor — the post-fusion confidence gate (E-M6). Reads
	// the FINAL result set (fused, boosted, reranked, truncated) and refuses
	// off-topic queries deterministically instead of paying a synthesis call for
	// the LLM to refuse them. Off by default (query.semantic_floor = 0), and
	// while it is off evalSemanticFloor returns a zero verdict, so the pipeline
	// below is byte-identical to the pre-E-M6 one. The rule and the reason the
	// lexical clause exists are in semantic_floor.go.
	//
	// The response shape is the one the score-filter refusal already produces
	// (llm.Synthesize Step 1): empty sources, no eval_count, model filled from
	// the pool below — with the answer text of an LLM refusal, because that is
	// the verdict this gate substitutes for.
	if fd := evalSemanticFloor(results, cfg.Query.SemanticFloor, cfg.Query.ConfidentThreshold); fd.Reject {
		slog.Info("semantic floor: rejected without synthesis",
			"best_cos", fd.BestCos,
			"floor", cfg.Query.SemanticFloor,
			"lexical", fd.Lexical,
			"source_count", len(results),
			"request_id", requestID,
		)
		go h.logAccess(ar, results, query, embedQuery, selectorDec, accessSourceAgent)
		writeJSON(w, http.StatusOK, queryResponse{
			Success:             true,
			Answer:              llm.NoRelevantReplacement,
			Sources:             buildSourceResponses(nil, supersedesMap, 0),
			Confidence:          llm.ConfidenceNoRelevant,
			Model:               h.backendPool.PrimaryModel(backends.RoleSynthesis),
			Translated:          translated,
			ActivatedDimWeights: activatedDimWeights(temporalResult),
		})
		return
	}

	// Step 8: Synthesize (filter, confidence, reorder, LLM call).
	// Uses originalQuery so the LLM answers in the user's language.
	// Temporal dates are passed for conditional date context in the synthesis prompt.
	var temporalDates []llm.TemporalDate
	if temporalResult != nil {
		temporalDates = temporalResult.Dates
	}
	synthResult, err := llm.Synthesize(ctx, h.pool, h.backendPool, h.quota, synthSettings, querySens, originalQuery, sources, temporalDates, ar.ApiKeyID, ar.HomeScope, h.admission())
	if err != nil {
		logRequestError(ctx, "synthesis failed",
			"error", err,
			"request_id", requestID,
		)
		// Quota exhausted (call budget, or cost budget under on_exceed=block):
		// 429 with a generic code — the budget kind (daily_calls/cost_budget)
		// is tenant policy and stays in slog/admin, never on the wire.
		var quotaErr *backends.ErrQuotaExceeded
		if errors.As(err, &quotaErr) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"success": false, "error_code": "quota_exceeded",
			})
			return
		}
		// Dispatcher capacity rejection (design/03 §4.5.2 synthesis row): hooked
		// into the EXISTING mapper as a 429 — one mapper, one doctrine. The
		// keepalive has already committed the 200 header on the synthesis path
		// (commit above), so the Retry-After header cannot
		// travel; the generic B6 body carries the signal, exactly as the
		// quota_exceeded 429 above does. Best-effort header set is a no-op after
		// commit but correct should the path ever run heartbeat-free.
		if dispatch.IsRejection(err) {
			setRejectRetryAfter(w, h.admitter, err, dispatch.ClassInteractive)
			writeJSON(w, http.StatusTooManyRequests, rejectionBody())
			return
		}
		var noElig *backends.ErrNoEligibleBackend
		if errors.As(err, &noElig) {
			writeNoEligibleBackend(w, noElig, held)
			return
		}
		// A question the synthesis prompt cannot hold beside the rest of it
		// (#745), where step 2e could not tell yet: the 200 is committed on
		// this path (commit above), so the client reads the body alone, as for
		// the 429 and 503 above.
		if errors.Is(err, llm.ErrQuestionOverBudget) {
			writeQueryOverWindow(w, err)
			return
		}
		// In heartbeat mode the 200 is already committed -> success:false in body.
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "synthesis failed"})
		return
	}

	// Step 9: Access log (async, non-blocking).
	go h.logAccess(ar, results, query, embedQuery, selectorDec, accessSourceAgent)

	// Step 10: Build response.
	respSources := withTitleFloorScore(buildSourceResponses(synthResult.Sources, supersedesMap, 0), results)

	resp := queryResponse{
		Success:             true,
		Answer:              synthResult.Answer,
		Sources:             respSources,
		Confidence:          synthResult.Confidence,
		Model:               synthResult.Model,
		EvalCount:           synthResult.EvalCount,
		Translated:          translated,
		ActivatedDimWeights: activatedDimWeights(temporalResult),
	}

	// Set model even when LLM was skipped (for consistency): the model that
	// WOULD answer = highest-priority enabled synthesis backend in the pool.
	if resp.Model == "" {
		resp.Model = h.backendPool.PrimaryModel(backends.RoleSynthesis)
	}

	slog.Info("query pipeline complete",
		"confidence", resp.Confidence,
		"source_count", len(respSources),
		"eval_count", resp.EvalCount,
		"translated", translated,
		"request_id", requestID,
	)

	writeJSON(w, http.StatusOK, resp)
}

// temporalJudge asks the model about the time of a question for its caller.
func (h *QueryHandler) temporalJudge(ar *auth.AuthResult, cfg *config.Config) llm.TemporalJudge {
	return llm.TemporalJudge{
		DB: h.pool, Pool: h.backendPool, Quota: h.quota, QuotaScope: ar.HomeScope, APIKeyID: ar.ApiKeyID,
		WindowFallback: cfg.Pool.ExternalNumCtxFallback, Adm: h.admission(),
	}
}

// rankInput is what the readings of one question share. Two of them run at the
// same time (rankQuestion), so nothing in it is written behind its making.
type rankInput struct {
	cfg       *config.Config
	rerank    rrf.RerankConfig
	graph     rrf.GraphConfig
	selector  rrf.SelectorPolicy
	ar        *auth.AuthResult
	querySens backends.Sensitivity
	requestID string

	question  string // as it was typed
	search    string // as it is searched for (translated)
	spaced    string // search for the full text, without its hyphens
	or        string
	embedding []float32
	armRanks  bool

	limit      int // the sources of the answer
	candidates int // what the fusion is asked for

	types               *blocktype.Set
	visibleTypes        []string
	measureVisibleTypes []string
	dampedTypes         []string
	dampedFactors       []float64
	granted             []string
	filter              rrf.RequestFilter
	floor               config.ScopeFloor
}

// fuseReading is Step 6 for one reading: the candidates of the fusion. It
// leaves an error in r.err.
func (h *QueryHandler) fuseReading(ctx context.Context, in *rankInput, r *reading) {
	if in.armRanks {
		r.results, r.selector, r.arms, r.err = h.armSweepSearch(ctx, armSweepParams{
			embedding: in.embedding, query: in.search, querySpaced: in.spaced,
			scopes: in.ar.ReadScopes, category: in.filter.Category, tags: in.filter.Tags, limit: in.candidates,
			temporal: r.terms, queryOR: in.or, measureVisibleTypes: in.measureVisibleTypes,
			dampedTypes: in.dampedTypes, dampedFactors: in.dampedFactors,
			categoriesExclude: in.filter.CategoriesExclude,
			typesExclude:      in.filter.TypesExclude,
			grantedBlockIDs:   in.granted, policy: in.selector,
		})
	} else {
		r.results, r.selector, r.err = rrf.Search(ctx, h.pool, in.embedding, in.search, in.spaced, in.ar.ReadScopes, in.filter.Category, in.filter.Tags, in.candidates, r.terms, in.or, in.visibleTypes, in.dampedTypes, in.dampedFactors, in.filter.CategoriesExclude, in.filter.TypesExclude, in.granted, in.selector)
	}
	if r.err != nil {
		return
	}

	// B-W2: the fusion order as ctx_rrf handed it over — captured HERE, before
	// gravity, cluster, graph, fold and truncation touch the slice. Anywhere
	// later it would be a different claim (the delivered ranking), and the
	// sweep needs the one the arm ranks actually explain.
	if in.armRanks {
		r.fusionOrder = make([]string, len(r.results))
		for i := range r.results {
			r.fusionOrder[i] = r.results[i].ID
		}
	}

	// Achse-02 instrumentation (design/02 §4.7 #1): the decision rides the
	// EXISTING search log — but only while the selector is armed. With the
	// master gate closed the decision is {ann, disabled} and this line stays
	// byte-identical to the pre-selector state, same doctrine as the
	// access-log metadata in logAccess.
	// sql_limit is the CLAMPED window ctx_rrf ran with: internal_limit is what
	// this pipeline computed, and only the clamped value explains result_count
	// when the two differ.
	searchAttrs := []any{
		"result_count", len(r.results),
		"internal_limit", in.candidates,
		"sql_limit", r.selector.SQLLimit,
		"user_limit", in.limit,
		"request_id", in.requestID,
	}
	if len(r.times.Periods()) > 0 {
		searchAttrs = append(searchAttrs, "reading", "period", "fts_terms", r.terms)
	}
	if selectorInstrumented(r.selector) {
		searchAttrs = append(searchAttrs,
			"selector_mode", r.selector.Mode,
			"selector_reason", r.selector.Reason,
			"selector_estimate", r.selector.Estimate,
			"probe_ms", math.Round(r.selector.ProbeMs*100)/100,
		)
	}
	slog.Info("rrf search complete", searchAttrs...)
}

// rankReading is Steps 6a to 6b for one reading: what lies between the fusion
// and the order of the candidates.
func (h *QueryHandler) rankReading(ctx context.Context, in *rankInput, r *reading) {
	// Step 6a: Post-RRF temporal gravity boost (GottZ Cyclic Phase Model).
	results := applyTemporalGravity(ctx, h.pool, r.results, r.times, in.requestID)

	// Step 6-cluster: categorical prior (Cluster-Topic-Map C3, design/03 §4.5).
	// Runs BEFORE the Dream-graph stage, and that order is a correctness
	// argument: Louvain builds its communities from the same context_dream_links
	// table GraphExpand traverses, so a cluster boost placed AFTER the graph
	// would pay a graph-reinforced neighbour twice for one piece of evidence.
	// Ahead of it, the stage sees only native RRF hits. Gated default-OFF,
	// fail-open, byte-identical when off.
	// C8 threads the QUERY EMBEDDING through: it already exists (it was produced
	// for rrf.Search above), so the query-independent centroid arm costs no extra
	// model roundtrip, no backend dispatch and no LLM latency.
	// C9 additionally threads the SAME grant set and type allowlist that gate
	// rrf.Search and GraphExpand: the moment the stage may INTRODUCE a block, the
	// membership scope filter alone is not enough — the block's own visibility
	// has to hold, from the one per-request policy source (§5.4). The request
	// filter rides along for the same reason (#225).
	results = h.applyClusterBoost(ctx, results, in.embedding, in.ar.ReadScopes, in.granted, in.visibleTypes, in.filter, in.cfg.ClusterRRF(), in.requestID)

	// Step 6a-graph: Dream-graph expansion (GottZ Graph Expansion, Wave 1).
	// Post-RRF, post-gravity (so seeds enter sorted by boosted RRFScore) and
	// PRE-rerank (so the reranker is the final arbiter of any graph-introduced
	// neighbor). 1-hop-expands the top RRF seeds along the positive Dream link
	// types and fuses neighbors via a Go boost. Gated default-OFF; fail-open
	// (any error keeps the pre-expansion results).
	//
	// Independence: graph runs whether or not the reranker is on, so an A/B
	// sweep can isolate the graph effect from the rerank effect. When graph is
	// on but the reranker is off there is no LLM noise-filter behind the
	// synthetic neighbors, and a neighbor a single topical link brings in is
	// usually behind the answer's cut (issue #499) — one WARN per query, then
	// proceed.
	if in.graph.Enabled {
		if !in.rerank.Enabled {
			slog.Warn("graph expansion active without reranker noise-filter",
				"request_id", in.requestID,
			)
		}
		// T40b (design/07 §4.2/§4.5): the query/RRF path is now live-wired for
		// block grants — the same resolved grantedBlockIDs that fed rrf.Search
		// flow into GraphExpand. T41 (already built) makes a grant-only block a
		// LEAF (visible via the neighbor OR-arm, never re-seeded), so passing the
		// grant set here surfaces granted neighbors without traversing through them.
		// T6: the SAME per-request visibleTypes allowlist that fed rrf.Search
		// gates the neighbor hydrate — one policy source per request.
		// W05.7: the cache arm is handed in as a seam (rrf imports neither config
		// nor events). expandCache returns the zero value unless the snapshot is
		// Fresh AND graph_cache.serve_expand is on, and GraphExpandCached then runs
		// the byte-identical SQL path — same call, same fail-open handling below.
		// #225: and the request filter, so a neighbour the request excluded is
		// never hydrated.
		if expanded, gerr := rrf.GraphExpandCached(ctx, h.pool, results, in.ar.ReadScopes, in.granted, in.visibleTypes, in.filter, in.graph, h.expandCache(in.cfg)); gerr != nil {
			slog.Warn("graph expand failed; using pre-expansion results",
				"error", gerr,
				"request_id", in.requestID,
			)
		} else {
			results = expanded
		}
	}

	// Step 6-fold: aggregate-to-parent fold (design/01 §4.6, WF T11). A block of
	// an aggregating type (retrieval.policy=aggregate-to-parent) is folded onto
	// its structural parent — the response carries the parent, not the child
	// (Comment→Issue). Placed BEFORE the sensitivity annotation on purpose: a
	// hydrated parent then flows through sensitivity/rerank/supersedes/
	// filterSuperseded via the existing machinery instead of carrying a
	// zero-value (credentials, over-blocking) sensitivity. Fast-path: no
	// aggregating type registered ⇒ zero DB calls ⇒ eval baseline byte-identical.
	// #225: a parent the request filter excludes is not delivered; its child,
	// which passed the fusion, stays itself.
	results = h.foldAggregates(ctx, results, in.types.AggregateTypes(), in.visibleTypes, in.ar.ReadScopes, in.granted, in.filter, in.requestID)

	// Step 6a-sens: batch sensitivity lookup over ALL candidate IDs — not
	// top-N: filterSuperseded (6d) and graph placement advance stragglers
	// from beyond any top-N window into the final llmSources; their zero
	// value would silently act as credentials (over-blocking) or, without
	// the unknown rule, as public (a downgrade inside the gate). Lookup
	// breadth ≠ gate breadth: this ANNOTATES every candidate, the synthesis
	// gate MEASURES only the final set (F3 §2.3). Lookup miss ⇒ credentials;
	// a failed lookup leaves all zero values = credentials (fail-closed,
	// local full-trust backends keep serving).
	sensIDs := make([]string, len(results))
	for i := range results {
		sensIDs[i] = results[i].ID
	}
	// T43 (design/07 §5.4): grant-mediated results get a GRANTEE-side egress floor.
	// Resolve the grantee tenant's strictest floor ONCE — only when grants are in
	// play (no grants ⇒ no result has a scope outside readScopes ⇒ the floor is
	// never consulted ⇒ the lookup is skipped and the path stays byte-identical).
	//
	// The caller's own floor is read once for both (callerFloor), when there
	// is a candidate: a floor row of this request's configuration that did
	// not take effect (issue #758), or the base in its place for a home whose
	// generation did not build, leaves floor short of what the settings hold,
	// and every candidate is then credentials, like a failed lookup.
	var callerOwn config.ScopeFloor
	var cferr error
	if len(sensIDs) > 0 {
		callerOwn, cferr = callerFloor(ctx, h.cfg, h.pool, in.cfg, in.floor)
	}
	granteeFloor := backends.SensPublic
	if cferr == nil && len(in.granted) > 0 {
		granteeFloor = h.granteeScopeFloor(ctx, in.ar.TenantID, callerOwn)
	}
	// The floor of a candidate is its scope owner's as well as the caller's
	// (issue #372, part 2; the fold of the embed backfill, issue #253): a
	// read scope another tenant granted, and the scope of a block grant, carry
	// the floor that tenant set, and rerank and synthesis choose the backend
	// that receives the candidate's text by this annotation. A floor that
	// cannot be read leaves every candidate at credentials, like a failed
	// lookup.
	if sensMap, serr := store.FetchSensitivities(ctx, h.pool, sensIDs); serr != nil {
		slog.Warn("sensitivity lookup failed; candidates act as credentials",
			"error", serr, "request_id", in.requestID)
	} else if cferr != nil {
		slog.Warn("the caller's sensitivity floor is unreadable; candidates act as credentials",
			"error", cferr, "request_id", in.requestID)
	} else if resultFloor, ferr := h.backfillFloor(ctx, callerOwn, sensitivityScopes(sensMap), false); ferr != nil {
		slog.Warn("owner sensitivity floors unreadable; candidates act as credentials",
			"error", ferr, "request_id", in.requestID)
	} else {
		annotateSensitivities(results, sensMap, resultFloor, in.ar.ReadScopes, granteeFloor)
	}

	// Step 6b: Rerank (skipped if disabled or fewer than 3 results). Dispatch
	// on the pool routing table (F3 §2.5): a backend carrying the rerank role
	// => cross-encoder sidecar (up to MaxDocs=50 candidates, the final
	// arbiter of graph-injected neighbors); role absent => the LLM-as-judge
	// over the synthesis chain (up to 15). Both fail open — on error or empty
	// chain the pre-rerank order is kept (the judge is a configuration
	// alternative, not a failover target).
	//
	// Both judge a block by the question's text and know no calendar, so a
	// question with a resolved time carries its period (issue #980); one
	// without goes to them byte for byte as it was typed. The synthesis and
	// every other stage keep the question.
	r.results = results
	maxDocs, crossEncoder := h.rerankDocs(in, len(results))
	if p := r.times.Periods(); len(p) > 0 && !h.speaksOf(ctx, results[:min(maxDocs, len(results))], p, in.requestID) {
		r.empty = true
		return
	}
	if !in.rerank.Enabled {
		return
	}
	rerankQuery := llm.WithPeriods(in.question, r.times)
	if crossEncoder {
		required := rerankRequired(in.querySens, results, maxDocs)
		// The tenant quota gates the cross-encoder chain like every
		// foreground chain (GHSA 2026-10-31 §4); a gated-out rerank keeps
		// the stage's fail-open semantics (pre-rerank order).
		chain, cerr := h.backendPool.Chain(backends.RoleRerank, required, in.ar.HomeScope)
		if cerr == nil {
			chain, cerr = llm.GateQuota(h.quota, in.ar.HomeScope, chain, backends.RoleRerank, required)
		}
		if cerr != nil {
			slog.Warn("rerank chain empty, using original order",
				"error", cerr, "request_id", in.requestID)
		} else {
			rrStart := time.Now()
			// The head's equal-priority group shares the calls
			// (balance.md): served is the row the dispatcher picked.
			reranked, rerankTel, served, rerr := rrf.RerankCrossEncoderChain(ctx, chain, maxDocs, in.rerank.BlendWeight, in.rerank.Timeout, rerankQuery, results, h.admission(),
				required, in.ar.ApiKeyID)
			b, booked := reportRerankOutcome(h.backendPool, chain, served, rerr)
			model := b.ModelFor(backends.RoleRerank).Model
			if llm.IsAdmissionError(rerr) {
				// Acquire-error doctrine (MW5, design/01 §4.3): a rejected
				// admission is NOT an attempt — no Classify, no health
				// report, no llmlog row. The stage stays fail-open on the
				// pre-rerank order.
				slog.Warn("rerank admission rejected, using original order",
					"error", rerr, "request_id", in.requestID)
				// As at the translation: a wait the client gave up is
				// marked for the 499 line (issue #453).
				markAbandonedWait(loggedRequest(ctx), rerr)
			} else if booked {
				if rerr == nil {
					r.reranked = true
					r.results = applyTemporalGravityToBlend(ctx, h.pool, reranked, r.times, in.requestID)
					if !in.cfg.Rerank.CalibratedFor(model) {
						r.uncalibrated = true
						warnUncalibratedRerank(model, in.cfg.Rerank.ConfidentModel)
					}
				} else {
					slog.Warn("rerank failed, using original order",
						"error", rerr, "request_id", in.requestID)
				}
				docCount := len(results)
				if docCount > maxDocs {
					docCount = maxDocs
				}
				llmlog.Record(h.pool, rerankLogEntry(model, b, required,
					sensIDs[:docCount], rerankTel, time.Since(rrStart), rerr, h.admission().Class, in.ar.ApiKeyID))
			}
		}
	} else {
		required := rerankRequired(in.querySens, results, maxDocs)
		judged, err := rrf.Rerank(ctx, h.pool, h.backendPool, h.quota, in.ar.HomeScope, required, rerankQuery, results, in.ar.ApiKeyID, in.cfg.Pool.ExternalNumCtxFallback, h.admission())
		if err != nil {
			// Rerank logged the failure and kept the input order; a
			// wait the client gave up is marked for the 499 line, as at
			// the cross-encoder (issue #483).
			markAbandonedWait(loggedRequest(ctx), err)
		} else {
			r.reranked = true
			r.results = applyTemporalGravityToBlend(ctx, h.pool, judged, r.times, in.requestID)
		}
	}
}

// rerankDocs is how many of n candidates the reranker is asked about, all of
// them where none is; crossEncoder says that it is one and not the LLM judge.
func (h *QueryHandler) rerankDocs(in *rankInput, n int) (maxDocs int, crossEncoder bool) {
	switch {
	case !in.rerank.Enabled:
		return n, false
	case !h.backendPool.RoleConfiguredFor(backends.RoleRerank, in.ar.HomeScope):
		return rrf.RerankMaxDocs, false
	case in.rerank.MaxDocs > 0:
		return in.rerank.MaxDocs, true
	}
	return rrf.RerankCrossEncoderMaxDocs, true
}

// queryOverWindowCode is the error_code of a question that fits the window of
// no row that can serve its synthesis.
const queryOverWindowCode = "query_over_window"

// writeQueryOverWindow answers such a question: a 400 with its own code and
// over_window, the largest window in tokens the question does not fit, as the
// /v1 routes name it in error.over_window. A shorter question is the remedy,
// or synthesize:false, whose path builds no prompt.
func writeQueryOverWindow(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusBadRequest, map[string]any{
		"success": false, "error": "Query too long for synthesis",
		"error_code": queryOverWindowCode, "over_window": llm.OverWindow(err),
	})
}

// Access-log provenance (B-W2). "agent" is the value every production query
// has written since the table existed and stays untouched; "armsweep" marks
// the rows an admin measurement request produced.
const (
	accessSourceAgent    = "agent"
	accessSourceArmSweep = "armsweep"
)

// accessSourceFor picks the provenance label for one request.
func accessSourceFor(armRanks bool) string {
	if armRanks {
		return accessSourceArmSweep
	}
	return accessSourceAgent
}

// armSweepTimeout bounds BOTH the statement and the idle time of the
// measurement transaction. It is deliberately generous compared to a live
// query: ctx_rrf_arms returns the FULL candidate set of four arms instead of a
// top-k, and on a 1M+ corpus that is a much wider result than the fusion ever
// materialises. It is a ceiling against a stuck snapshot, not a latency
// budget — B-W5 couples the working value to the measured p95 x 5 once the
// sweep has p95 numbers to couple to.
const armSweepTimeout = "30s"

// armSweepParams carries the retrieval arguments through the measurement seam.
// A struct rather than a 16-parameter method signature: the same list already
// travels as positional arguments into rrf.SearchTx and rrf.ArmRanksTx, and a
// third positional copy in between is where a swapped pair of []string
// arguments would hide (categoriesExclude/typesExclude are type-identical).
type armSweepParams struct {
	embedding         []float32
	query             string
	querySpaced       string
	scopes            []string
	category          *string
	tags              []string
	limit             int
	temporal          string
	queryOR           string
	// measureVisibleTypes is the WIDENED type allowlist of §4.2: the production
	// slice plus the shadow types this request passed the gates for. Named for
	// its reach, so a future edit cannot confuse it with the narrow slice the
	// post-fusion stages take.
	measureVisibleTypes []string
	dampedTypes         []string
	dampedFactors     []float64
	categoriesExclude []string
	typesExclude      []string
	grantedBlockIDs   []string
	policy            rrf.SelectorPolicy
}

// armSweepSearch is the B-W2 measurement seam: ctx_rrf and ctx_rrf_arms in ONE
// REPEATABLE READ / READ ONLY transaction (design/04 §4.4).
//
// Both properties are load-bearing, and neither is decoration:
//
//   - REPEATABLE READ gives the two statements ONE snapshot. Two autocommit
//     statements would let a concurrent write land between them, and the arm
//     ranks would then describe a candidate set the fusion never saw — a
//     measurement that is wrong without ever looking wrong.
//   - The ann arm sets hnsw.* via SET LOCAL, which in a function without its
//     own SET clause lives until the END OF TRANSACTION, not the end of the
//     call (migration 137 header). Only inside one transaction do both
//     functions search the same ANN candidate space.
//   - READ ONLY is the fail-closed half: this path exists to observe, and the
//     transaction is structurally incapable of writing. The rollback the
//     bracket defers therefore has nothing to undo — it just releases the
//     snapshot.
//
// Errors are NOT fail-open. A measurement that silently degraded to whatever
// the pool happened to return would be worse than no measurement, so a failing
// statement fails the request; the caller maps it onto the same 500 the
// ordinary search error takes.
func (h *QueryHandler) armSweepSearch(ctx context.Context, p armSweepParams) ([]rrf.SearchResult, rrf.SelectorDecision, []rrf.ArmRow, error) {
	var (
		results []rrf.SearchResult
		dec     rrf.SelectorDecision
		rows    []rrf.ArmRow
	)
	// WriteOpts, not Read: the isolation level is this caller's decision and
	// Read would discard it. The seam still ends in a ROLLBACK — pgxdb.ErrRollback
	// is the bracket's "leave without committing, no error" (K37), so the
	// statement sequence on the wire is the one this function has always sent.
	err := pgxdb.WriteOpts(ctx, h.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		pgxdb.Stages{Begin: "arm_ranks: begin tx"}, func(tx pgx.Tx) error {
			// SET LOCAL, so both bounds die with the transaction and never leak onto
			// the pooled connection's next user.
			if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '"+armSweepTimeout+"'"); err != nil {
				return fmt.Errorf("arm_ranks: set statement_timeout: %w", err)
			}
			if _, err := tx.Exec(ctx, "SET LOCAL idle_in_transaction_session_timeout = '"+armSweepTimeout+"'"); err != nil {
				return fmt.Errorf("arm_ranks: set idle_in_transaction_session_timeout: %w", err)
			}

			// pool stays the pool (poolStatsEstimator is a pool property); the probe
			// and the ctx_rrf statement travel through tx.
			var err error
			results, dec, err = rrf.SearchTx(ctx, h.pool, tx, p.embedding, p.query, p.querySpaced, p.scopes,
				p.category, p.tags, p.limit, p.temporal, p.queryOR, p.measureVisibleTypes, p.dampedTypes, p.dampedFactors,
				p.categoriesExclude, p.typesExclude, p.grantedBlockIDs, p.policy)
			if err != nil {
				return err
			}

			// dec is post-retry: after an exact_cap_hit runSelected rewrote Mode, so
			// the arms call reproduces the arguments the fusion ACTUALLY ran with.
			rows, err = rrf.ArmRanksTx(ctx, tx, dec, p.policy, p.embedding, p.query, p.querySpaced, p.scopes,
				p.category, p.tags, p.limit, p.temporal, p.queryOR, p.measureVisibleTypes, p.dampedTypes, p.dampedFactors,
				p.categoriesExclude, p.typesExclude, p.grantedBlockIDs)
			if err != nil {
				return err
			}
			return pgxdb.ErrRollback
		})
	if err != nil && !errors.Is(err, pgxdb.ErrRollback) {
		return nil, dec, nil, err
	}
	return results, dec, rows, nil
}

// selectorInstrumented reports whether an Achse-02 decision carries strategy
// information worth recording (design/02 §4.7). A disabled selector yields
// {ann, disabled} and a path that never reached rrf yields the zero value — in
// both cases NOTHING is recorded, so the search log line and every
// context_access_log row stay byte-identical to the pre-selector state while
// the master gate is closed (W02-3 wires the policy, it never arms it).
func selectorInstrumented(dec rrf.SelectorDecision) bool {
	return dec.Reason != "" && dec.Reason != rrf.ReasonDisabled
}

// logAccess inserts access log entries asynchronously.
// One row per block returned in the search results.
// Errors are logged but never surface to the caller.
//
// dec is the Achse-02 selector decision of THIS query (design/02 §4.7 #2):
// while the selector is armed, every row carries the three compact strategy
// keys sel_mode/sel_reason/sel_est, so Achse 01 can correlate recall@k per
// (mode × reason × estimate bucket) straight out of the existing table. The
// per-row redundancy (~40 B JSONB) is the price for zero new tables; a
// query-level telemetry sink is Achse-03 territory (§9.2). The decision is
// strategy metadata only — never query content, titles or block ids (§5.5).
// source is the metadata.source value of every row this call writes.
// Production requests write accessSourceAgent, unchanged since the table
// existed; a B-W2 measurement request writes accessSourceArmSweep. The rows
// are NOT suppressed for a measurement — an admin-triggered retrieval against
// the live corpus is exactly what an access log is for — but they are
// LABELLED, so a later G-REAL selection over real traffic can exclude the
// sweep instead of silently mixing synthetic reads into its statistics.
//
// embeddedText is the text the query embed was called with. Where it is not
// the question as it was asked (a translated question), the row names it as
// metadata.embedded_text: the embed cache keeps the question's vector under
// that text, and the recall check finds it there (recall.SampleLogQueries,
// issue #694).
func (h *QueryHandler) logAccess(ar *auth.AuthResult, results []rrf.SearchResult, queryText, embeddedText string, dec rrf.SelectorDecision, source string) {
	if ar == nil || ar.ApiKeyID == "" || len(results) == 0 {
		return
	}

	// Use a background context with generous timeout — the request context may be cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	withSelector := selectorInstrumented(dec)

	for _, r := range results {
		metadata := map[string]interface{}{
			"score":  math.Round(r.RRFScore*10000) / 10000,
			"scope":  r.Scope,
			"source": source,
		}
		if r.RerankRelevance != nil {
			// The value the confidence label read (llm.ClassifySources), or
			// would read of a model it is calibrated for.
			metadata["rerank_relevance"] = math.Round(*r.RerankRelevance*10000) / 10000
		}
		if embeddedText != queryText {
			metadata["embedded_text"] = embeddedText
		}
		if withSelector {
			metadata["sel_mode"] = dec.Mode
			metadata["sel_reason"] = dec.Reason
			metadata["sel_est"] = dec.Estimate
		}
		metaJSON, err := json.Marshal(metadata)
		if err != nil {
			slog.Warn("access log: marshal metadata failed",
				"error", err,
				"block_id", r.ID,
			)
			continue
		}

		_, err = h.pool.Exec(ctx,
			`INSERT INTO context_access_log (api_key_id, block_id, action, query_text, metadata, principal_id)
			 VALUES ($1, $2, 'query', $3, $4,
			         (SELECT k.principal_id FROM context_api_keys k WHERE k.id = $1::uuid))`,
			ar.ApiKeyID, r.ID, queryText, string(metaJSON),
		)
		if err != nil {
			slog.Warn("access log: insert failed",
				"error", err,
				"block_id", r.ID,
			)
		}
	}
}

// backfillPending generates embeddings for pending blocks the caller can read.
// Called before search to ensure freshly stored blocks are immediately findable.
// Returns the number of blocks backfilled (0 in the common case).
//
// The pick (issue #199) is bound to readScopes, the scopes this request's
// search reads, and takes the newest pending block first:
//
//   - Scope: a vector in a scope the caller cannot read cannot change this
//     request's result, and embedding it spends the caller's inline allowance
//     and interactive slot on another tenant's backlog. A block that reaches
//     the caller only through a block grant sits in its owner's scope and is
//     left to the owner's queries and the background arm (without an arm,
//     to the old end below, which is not bound to the caller).
//   - Order: created_at DESC. The background arm (events.backfillStep) works
//     the same queue created_at ASC, so the two meet in the middle and the
//     arm's order is what keeps an old block from starving; without an arm
//     this loop works that end too (below). Taking the newest here is what
//     lets a block stored a moment ago reach the vector arm on the caller's
//     next query, with a backlog ahead of it or not. The pick reads one
//     index range per read scope and sensitivity (store.PendingPickSQL,
//     issue #239), so the pending rows of other scopes cost it nothing.
//   - Head of line: a block no embed backend may receive (its floor-adjusted
//     sensitivity is above the trust of every embed backend its scope can
//     use) gets no memo, the arm's rule, so it would stay the newest pending
//     block and every request would stop on it. Such blocks are left out of
//     the pick itself: the request reads the pool once (TrustCeilings),
//     works out per scope which sensitivities an embed backend takes
//     (embedServableClasses, with the floor the chain below applies), and
//     the pick returns servable blocks only. An unservable block therefore
//     costs neither a pick statement nor a sync_cap slot, however many are
//     pending, and since issue #239 no read either: the pick reads the index
//     ranges of the servable classes only (store.PendingClasses names what a
//     branch still filters). It stays pending.
//
// With the background arm off (embed_backfill.interval=0) this loop can be
// the only embedder there is, so it works both ends of the queue itself.
// The picks of a request alternate: the oldest pending block of any scope
// (the old end, which is the arm's order and, like the arm, not bound to the
// caller) has the first pick, the newest pending block in the caller's read
// scopes the second, and so on; when the caller's scopes hold nothing
// pending every pick takes the old end. The old end goes first because the
// first embed of a request is the only one that has the whole sync_budget:
// a later one gets what the earlier ones left. The old end is where a block
// must not be cut for want of budget, since nothing else will embed it; the
// caller's fresh block that is cut on the rest is still pending and reaches
// the old end in its turn (second review of #214: with the caller first and
// embeds that take more than half the budget, every old block was cut and
// none was ever embedded). The old end is not bound to the caller's scopes
// because a caller that writes as many blocks per query as sync_cap allows
// never drains them, and a block of another scope would then wait for good.
// With sync_cap=1 the one pick is the first, so it takes the old end: a
// fresh block that waits behind the backlog is embedded in the end, where
// an old block that waits behind every fresh one is not. There is no state
// between requests; the alternation starts anew with each one.
// backfillPicker.next holds the rule.
//
// The old end is a queue, and a block that overran the sync budget stands in
// it too (backfillPicker.oldEnd). A block is cut by the budget and memoized
// caller_timeout only when it had the whole budget (recordBackfillFailure).
// It then sits out a backoff counted from the cut, backoff_base *
// 2^(attempts-1) up to backoff_cap, so a block that cannot fit the budget
// costs one request its budget per backoff period and not every request. A
// request that ends mid-embed (the client went away) writes the same memo and
// counts no attempt, so a cancel restarts the hold and does not raise it.
// After the backoff it queues where it was cut, behind what was pending at
// that moment and ahead of what was stored later. Every block of the old end
// therefore has finitely many ahead of it, however fast callers write and
// however many blocks do not fit: one that is cut goes behind every block
// that was waiting, and comes up again once those have had their turn.
//
// Since F3-P3 the chain resolves PER BLOCK with that block's floor-adjusted
// sensitivity (gate table embed-backfill row) and each wire call leaves a
// slim llmlog row with the block id.
//
// Dispatch class (MW5, E-U5(a)): INTERACTIVE under the triggering caller's
// principal — the loop runs inside the request latency, so calling it
// background would let a foreign background job starve this user's own
// pre-search step. The known lopsidedness (an unbounded backfill loop ahead
// of the search) is NOT solved here, only honestly classified; the
// structural relief is EmbedChain's per-attempt acquire with a fresh queue
// position — a younger interactive query embed overtakes the waiting
// backfill rest between two blocks. (Dispatch attribution is separate from
// the T35b llmlog attribution below, which stays NULL/background in nature.)
func (h *QueryHandler) backfillPending(ctx context.Context, callerFloor config.ScopeFloor, readScopes []string, adm embedcache.Admission, cfg *config.Config) int {
	count := 0
	syncCap := cfg.EmbedBackfill.SyncCap
	// Time budget next to the count cap (embed_backfill.sync_budget, issue
	// force-push.me/damienmoon/ctx/issues/1): SyncCap bounds how MANY blocks a request embeds
	// inline, this bounds how LONG. One block that cannot embed inside the
	// caller's deadline used to consume the whole deadline — the question's
	// own embed was then never admitted and the query answered 500. Every
	// block's wire call now runs under what is left of the budget; a block
	// that overruns it is memoized caller_timeout, which while the arm runs
	// leaves it to the background arm (runEmbedBackfillLoop) and with the
	// arm off has this loop retry it after a backoff (below), and the loop
	// ends so the search keeps the rest of the request (the question is
	// embedded before this loop, issue #222). Zero =
	// unbounded, the pre-budget shape (explicit opt-out, same convention as
	// SyncCap).
	var budgetDeadline time.Time
	if budget := cfg.EmbedBackfill.SyncBudget; budget > 0 {
		budgetDeadline = time.Now().Add(budget)
	}
	// Pfad A's predicate: the shared backoff exclusion, PLUS every block
	// already memoized caller_timeout (store.EmbedFailureQueryPath
	// ExcludedPredicate) — such a block is the arm's job. The hand-off only
	// holds while there IS an arm: with embed_backfill.interval=0 (arm off)
	// and Dream off nothing else would ever embed a caller_timeout block,
	// so the query path picks it up again (review finding M1 of #46), from
	// the old end and after a backoff (backfillPicker.oldEnd): the memo of
	// such a block is due at once and a failed embed ends the loop, so a
	// block that cannot fit the budget, taken at once and in its place in
	// the order, would be what every request picks and stops on, and
	// nothing behind it would ever be embedded (review of #214).
	// interval is global-only, so this per-request snapshot reads the value
	// the arm runs on.
	armRuns := cfg.EmbedBackfill.Interval > 0
	// The floor of a block the pick can reach is its owner's as well as the
	// caller's (issue #253); with the arm on the pick reaches the caller's
	// read scopes, with the arm off every scope. Its resolution spends the
	// sync budget like the embeds do (issue #372, part 4): an owner's
	// configuration that is built cold on this request (config.Store builds
	// it on a context of its own, up to 5 s) holds the request until the
	// budget ends at the latest, and the backfill is then skipped while the
	// build goes on for the next request.
	floorCtx := ctx
	if !budgetDeadline.IsZero() {
		var cancelFloor context.CancelFunc
		floorCtx, cancelFloor = context.WithDeadline(ctx, budgetDeadline)
		defer cancelFloor()
	}
	floor, err := h.callerBackfillFloor(floorCtx, cfg, callerFloor, readScopes, !armRuns)
	if err != nil {
		if floorCtx.Err() != nil && ctx.Err() == nil {
			slog.Info("query backfill: sync budget spent resolving the sensitivity floors, backfill skipped",
				"budget", cfg.EmbedBackfill.SyncBudget, "error", err)
			return 0
		}
		slog.Warn("query backfill: sensitivity floors unreadable, backfill skipped", "error", err)
		return 0
	}
	picker := newBackfillPicker(h.pool, armRuns, h.backendPool.TrustCeilings(backends.RoleEmbed), floor, readScopes)
	picker.backoffBase, picker.backoffCap = cfg.EmbedBackfill.BackoffBase, cfg.EmbedBackfill.BackoffCap
	for attempts := 0; syncCap <= 0 || attempts < syncCap; attempts++ {
		if !budgetDeadline.IsZero() && !time.Now().Before(budgetDeadline) {
			slog.Info("query backfill: sync budget spent, rest left to the background arm",
				"budget", cfg.EmbedBackfill.SyncBudget, "backfilled", count)
			break
		}
		row, err := picker.next(ctx, attempts)
		blockID, title, content, sens, scope := row.id, row.title, row.content, row.sens, row.scope
		if err != nil {
			break // No more pending blocks (or error).
		}

		required := floor.Apply(backends.Sensitivity(sens), scope)
		chain, cerr := h.backendPool.Chain(backends.RoleEmbed, required, scope)
		if cerr != nil {
			// Trust/profile-empty chain: the block stays unembedded (visible
			// via FTS only) — never escalate across the trust border. The
			// pick admits only classes the pool snapshot above serves, so
			// this is a pool reload between that snapshot and this chain
			// (Chain loads its own). No memo (eligibility is recomputed from
			// the live chain, same rule as the background arm), and no
			// second look at a pool that just changed: the loop ends, and
			// the next request works its classes out anew.
			slog.Warn("query backfill: no eligible embed backend", "block_id", blockID, "error", cerr)
			break
		}

		embedText := title + "\n\n" + content

		// Oversize-Gate (Achse 04 W04-2, design/04 §4.4 — the Pfad-A twin of
		// the scheduler's pre-wire estimate): skip WITHOUT a wire call,
		// memoized with next_attempt_at='infinity'. Unlike a wire failure
		// below this does NOT break the loop — an oversize block is a
		// block-specific dead end, not a sign the backend is down, so the
		// remaining sync-cap budget still goes to other pending blocks.
		if maxTokens := cfg.EmbedBackfill.MaxTokens; maxTokens > 0 {
			if estimated := len(embedText) / 4; estimated > maxTokens {
				msg := store.NormalizeEmbedError(store.EmbedFailureOversize, store.OversizeEstimateMessage(estimated, maxTokens))
				slog.Warn("query backfill: oversize pre-check — skipped, memoized",
					"block_id", blockID, "estimated_tokens", estimated, "max_tokens", maxTokens)
				// Same detached-context rule as the wire-failure memo below:
				// a request can be canceled between the SELECT and this
				// write, and the oversize memo must not be lost to it.
				// Bound to the text the pick read (issue #372): a change that
				// committed since leaves the changed block unparked.
				memoCtx, cancelMemo := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				if _, ferr := store.RecordEmbedFailureIfUnchanged(memoCtx, h.pool, blockID, title, content, store.EmbedFailureOversize, msg,
					cfg.EmbedBackfill.BackoffBase, cfg.EmbedBackfill.BackoffCap); ferr != nil {
					slog.Warn("query backfill: oversize memo write failed", "block_id", blockID, "error", ferr)
				}
				cancelMemo()
				continue
			}
		}

		// pool=nil: document embeddings land in the block row, not the cache
		// (today's semantics — the cache is for repeated query/keyword text).
		// The wire call runs under the remaining sync budget; callerCut is
		// read BEFORE cancelEmbed, which would make Err() non-nil by itself.
		// Without a budget (sync_budget=0, the explicit opt-out) callerCut
		// stays false: embedCtx is then the bare request context, and a
		// client that goes away keeps the pre-budget classification below
		// (wire, on the backoff curve) instead of a hand-off to the arm —
		// caller_timeout is a statement about the budget (review finding M1).
		// embedCtx ends with the budget and with the request; requestGone
		// tells the two apart by the request's own context: the client went
		// away, or the request's own deadline passed. Such a cut is no
		// attempt at the block (recordBackfillFailure).
		embedCtx, cancelEmbed := ctx, func() {}
		if !budgetDeadline.IsZero() {
			embedCtx, cancelEmbed = context.WithDeadline(ctx, budgetDeadline)
		}
		// The call archive (#680 layer 3): the embedded text is the block's,
		// a background call in nature (the attribution below) — its scope
		// and its id, not the caller's, name and anchor the row.
		archCtx, callID := callarchive.WithSite(embedCtx, "embed-backfill", callarchive.Site{
			Sensitivity: string(required), Scopes: []string{scope}, BlockIDs: []string{blockID},
			Inputs: embed.ArchiveInputs{Side: embed.PrefixDocument.Name(), Texts: []string{embedText}, BlockIDs: []string{blockID}},
		})
		vec, served, wireAttempts, wired, err := embedcache.EmbedChain(
			archCtx, nil, chain, backends.RoleEmbed, embedText, embed.PrefixDocument,
			embedcache.ReportFunc(llm.PoolReporter(h.backendPool)), adm)
		callerCut := !budgetDeadline.IsZero() && err != nil && embedCtx.Err() != nil
		requestGone := callerCut && ctx.Err() != nil
		cancelEmbed()
		if wired {
			// TENANT-DECISION(backfill-attribution): "" → NULL. backfillPending is
			// query-triggered but maintenance in nature — it embeds whatever blocks
			// in the caller's read scopes still lack a vector (any scope with the
			// background arm off), not the caller's own request.
			// Charging the random foreground key that happens to trigger it would
			// skew per-key cost/call accounting (one query could absorb hundreds of
			// embed calls). Treated as background, same as the scheduler backfill.
			// Reversible if backfill cost should follow the triggering caller (then
			// backfillPending gains an apiKeyID param alongside its readScopes param).
			h.logEmbedWire(ctx, "embed-backfill", required, served, wireAttempts, []string{blockID}, err, "", callID)
		}
		if err != nil {
			// The loop BREAKS on a failed embed (unchanged from pre-W04-2): a
			// genuine wire failure most often means the backend itself is
			// unavailable, and hammering it for the rest of the sync-cap
			// budget within one request helps nobody. A block cut by the
			// budget ends the loop as well: the budget is spent. A wait for
			// the embed slot the client gave up is marked for the 499 line
			// (issue #483).
			markAbandonedWait(loggedRequest(ctx), err)
			h.recordBackfillFailure(ctx, cfg, row, err, callerCut, requestGone, armRuns || count == 0)
			break
		}
		// Model is the ACTUALLY SERVING backend's role model (served, not the
		// configured/requested one — W04-1 provenance). The pick held no row
		// lock over the embed call, so the vector lands only while the block
		// still holds the title and content it was made from (issue #198,
		// part B): a change that committed meanwhile leaves the block pending,
		// and a later pick embeds its current text. Nor did anything hold off
		// a confirm or a rollback: one that committed after the chain was
		// chosen — during the embed call, or before it on another instance
		// whose NOTIFY this one has not seen — moved the serving column to
		// another model (harrier W1d). The write is refused, the block stays
		// pending without a memo, the pool is reloaded, and the loop ends:
		// every further block of this pass would be refused alike.
		stored, err := store.StoreEmbeddingIfUnchanged(ctx, h.pool, blockID, title, content, store.EmbeddingSourceOf(served, backends.RoleEmbed), vec)
		if errors.Is(err, store.ErrServingSpaceMoved) {
			events.ReloadAfterSpaceMoved(ctx, h.backendPool, "query backfill", blockID, err)
			break
		}
		if err != nil {
			slog.Warn("query backfill: store failed", "block_id", blockID, "error", err)
			break
		}
		if !stored {
			slog.Info("query backfill: title or content changed during the embed, vector discarded, block stays pending",
				"block_id", blockID)
			continue
		}
		count++
	}
	return count
}

// recordBackfillFailure memoizes a failed inline embed of backfillPending.
//
// Fehler-Memo statt Blind-Retry (Achse 04 W04-2, design/04 §4.3/§4.4):
// pre-W04-2 the block stayed eligible for the very next backfillPending call
// (a later request would re-pick and re-fail it identically). The memo
// excludes it from the pending predicate until its backoff lapses.
//
// callerCut: under an active budget, a budget or request deadline is a
// statement about THIS caller, not about the backend: class caller_timeout,
// which the query path leaves to the background arm while it runs (with the
// arm off: retries after a backoff) and the arm picks at once. Everything else — and
// every failure with sync_budget=0 — keeps the wire/oversize classification.
//
// wholeBudget: a caller_timeout memo says the block did not fit the budget.
// With the arm off that is only true of a block that had the whole of it,
// the first embed of the request; one that was cut on what an earlier embed
// of the same request left has not been tried against the budget at all. It
// gets no memo and keeps its place: the old end reaches it, and there it is
// the first embed of a request. Every such cut comes after an embed that
// succeeded, so a request that leaves a block without a memo has still
// moved the queue. While the arm runs every cut is memoized, as before: the
// memo is the hand-off to the arm, which embeds without a budget.
//
// requestGone: a cut where the request itself ended (the client went away,
// or the request's own deadline passed) and not the budget. It says nothing
// about the block either, and it is no attempt: the memo is the one of a cut
// (caller_timeout, next_attempt_at = now()) with its attempts left where they
// were (store.RecordEmbedRequestGoneIfUnchanged). Counting it made every cancel double the hold of
// the block at the old end with the arm off, for a block of any tenant and
// for its owner's queries too (second review of #214). The memo itself stays:
// it is the hand-off to the arm, and with the arm off its hold is what keeps
// a client whose deadline is shorter than the embed from meeting the same
// block on its next request and being answered 500 on every one. A due
// memo of another class (a wire memo whose backoff has passed) becomes
// caller_timeout at its attempts as well: the arm takes the block at once,
// and with the arm off the hold is the one those attempts already gave.
//
// Every memo here is bound to the title and content row carries, the text
// the attempt embedded (issue #372, part 1): the pick held no row lock over
// the embed, and a title or content change that committed meanwhile deleted
// the block's memo in its own transaction; a memo of the earlier text written
// after it parked the changed block, an oversize memo for good. Such a memo
// is not written, and the changed block stays pending.
func (h *QueryHandler) recordBackfillFailure(ctx context.Context, cfg *config.Config, row backfillRow, err error, callerCut, requestGone, wholeBudget bool) {
	var (
		class      store.EmbedFailureClass
		normalized string
		blockID    = row.id
	)
	switch {
	case callerCut && !wholeBudget:
		slog.Info("query backfill: embed cut on the rest of the sync budget, block keeps its place",
			"block_id", blockID, "budget", cfg.EmbedBackfill.SyncBudget)
		return
	case callerCut:
		class = store.EmbedFailureCallerTimeout
		normalized = store.NormalizeEmbedError(class, err.Error())
	default:
		class, normalized = store.ClassifyEmbedError(err)
	}
	// The memo write must survive the request context: the wire failure IS
	// frequently the request deadline itself (canceled context), and a memo
	// lost to that same cancellation re-exposes the block to every later
	// request — the exact loop this memo exists to break (live incident
	// 2026-07-25: context_embed_failures stayed empty across hours of
	// failing queries). Detached context with its own short deadline.
	memoCtx, cancelMemo := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelMemo()
	var (
		written bool
		ferr    error
	)
	if requestGone {
		written, ferr = store.RecordEmbedRequestGoneIfUnchanged(memoCtx, h.pool, blockID, row.title, row.content, normalized)
	} else {
		written, ferr = store.RecordEmbedFailureIfUnchanged(memoCtx, h.pool, blockID, row.title, row.content, class, normalized,
			cfg.EmbedBackfill.BackoffBase, cfg.EmbedBackfill.BackoffCap)
	}
	if ferr != nil {
		slog.Warn("query backfill: failure memo write failed", "block_id", blockID, "error", ferr)
	}
	slog.Warn("query backfill: embed failed", "block_id", blockID, "class", class,
		"memo_written", written, "attempt_counted", !requestGone && written, "error", err)
}

// backfillRow is one pending block as the backfill pick returns it.
type backfillRow struct {
	id, title, content, sens, scope string
	// queued is where the block stands in the old end: its created_at, or
	// for a block that overran the sync budget the time of that cut.
	queued time.Time
}

// backfillDB is the database pool as the backfill pick uses it; the one
// method, so a test can put the order rule of backfillPicker.next in front
// of a queue it controls.
type backfillDB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// backfillPicker chooses the pending blocks of one backfillPending call, one
// per call of next. It holds what the request knows before its first pick
// (whether the background arm runs, the caller's read scopes, the servable
// classes) and what the picks have found out since.
type backfillPicker struct {
	db            backfillDB
	armRuns       bool
	readScopes    []string
	callerClasses store.PendingClasses
	anyClasses    func() store.PendingClasses
	// backoffBase and backoffCap are embed_backfill.backoff_base and
	// backoff_cap: the curve a block that overran the sync budget sits out
	// before the old end takes it again (arm off only).
	backoffBase, backoffCap time.Duration
	// callerDrained (arm off only) remembers that the scoped pick came back
	// empty, so it is not run again in this request. A caller block stored
	// while the loop runs is reached by the old end like any other pending
	// block.
	callerDrained bool
	// overran (arm off only) is the head of the blocks that overran the sync
	// budget of an earlier request and have sat out their backoff, read once
	// (overranRead) and kept until the old end has taken it; nil when there
	// is none. No block joins them while the request runs: a cut in this
	// request ends its loop, and the cut block is inside its backoff.
	overran     *backfillRow
	overranRead bool
}

// newBackfillPicker works out, once per request, the classes of block an
// embed backend takes: from one pool snapshot (ceilings) and with the floor
// the chain of backfillPending applies, so the pick admits exactly the blocks
// that chain resolves for. callerClasses covers the caller's read scopes;
// anyClasses covers every scope and is built on first use, which only the
// old end with the arm off has.
func newBackfillPicker(db backfillDB, armRuns bool, ceilings backends.TrustCeilings, floor config.ScopeFloor, readScopes []string) *backfillPicker {
	if readScopes == nil {
		// No read scopes binds the caller's pick to nothing; nil would ask
		// embedServableClasses for every scope.
		readScopes = []string{}
	}
	return &backfillPicker{
		db: db, armRuns: armRuns, readScopes: readScopes,
		callerClasses: embedServableClasses(ceilings, floor, readScopes),
		anyClasses: sync.OnceValue(func() store.PendingClasses {
			return embedServableClasses(ceilings, floor, nil)
		}),
	}
}

// backfillClassConjunct is pickOverran's filter by the classes $1 to $4
// (store.PendingClasses), the set the branches of store.PendingPickSQL read.
const backfillClassConjunct = `
			  AND ((sensitivity = ANY($1::text[]) AND scope <> ALL($2::text[]))
			    OR (scope, sensitivity) IN (SELECT * FROM unnest($3::text[], $4::text[])))`

// The picks of the two ends (store.PendingPickSQL) under the query path's
// failure-memo predicate: no backoff that still runs, and no caller_timeout
// memo.
var (
	backfillPickNewest = store.PendingPickSQL(backfillPickCols, true, store.EmbedFailureQueryPathExcludedPredicate)
	backfillPickOldest = store.PendingPickSQL(backfillPickCols, false, store.EmbedFailureQueryPathExcludedPredicate)
)

const backfillPickCols = "id, title, content, sensitivity, scope, created_at"

// pick runs one of the two picks over the classes cl, which carry the
// scopes: the caller's are pairs of its read scopes only
// (embedServableClasses). The query path skips no id ($5). No row is
// pgx.ErrNoRows.
func (p *backfillPicker) pick(ctx context.Context, cl store.PendingClasses, sql string) (backfillRow, error) {
	var row backfillRow
	err := p.db.QueryRow(ctx, sql, append(cl.Args(), []string{})...).
		Scan(&row.id, &row.title, &row.content, &row.sens, &row.scope, &row.queued)
	return row, err
}

// pickOverran takes, among the pending blocks of the classes cl that carry a
// caller_timeout memo, the one that was cut first and has sat out its backoff
// since: backoff_base * 2^(attempts-1), at most backoff_cap, the curve
// store.RecordEmbedFailure puts a wire failure on, here counted from the cut
// (the memo's next_attempt_at, which stays the time of the cut so that an arm
// that is switched on takes the block at once). The exponent is capped so a
// block that has been cut for years cannot overflow the float. The statement
// is driven by the memo table, which holds the blocks that failed and not the
// backlog; the type predicate keeps its contract, the bare context_blocks as
// the outer FROM. $1 to $4 are the class conjunct's, $5 the class of the
// memo, $6 and $7 the backoff base and cap in seconds. No row is
// pgx.ErrNoRows.
func (p *backfillPicker) pickOverran(ctx context.Context, cl store.PendingClasses) (backfillRow, error) {
	var row backfillRow
	err := p.db.QueryRow(ctx,
		`SELECT id, title, content, sensitivity, scope, f.next_attempt_at
			FROM context_blocks
			JOIN context_embed_failures f ON f.block_id = context_blocks.id AND f.migration_id IS NULL
			WHERE `+store.EmbedPendingPredicate+`
			  AND f.last_class = $5
			  AND `+store.CallerTimeoutHoldEnd("f", "$6", "$7")+` <= now()`+
			store.RetrievalExcludedTypePredicate+backfillClassConjunct+`
			ORDER BY f.next_attempt_at ASC, `+store.PendingOldestFirst+`
			LIMIT 1`,
		cl.Shared, cl.Dead, cl.PairScopes, cl.PairLevels,
		string(store.EmbedFailureCallerTimeout), p.backoffBase.Seconds(), p.backoffCap.Seconds(),
	).Scan(&row.id, &row.title, &row.content, &row.sens, &row.scope, &row.queued)
	return row, err
}

// next returns the block for the request's pick number attempt (from 0), or
// pgx.ErrNoRows when the request has nothing left to pick.
//
// Arm on: the caller's end only, newest first; what the caller cannot read
// is the arm's, and so is a block that overran the sync budget. Arm off: the
// old end (oldEnd) on the even picks, so on the first, and the caller's end
// on the odd ones; the old end alone once the caller's scopes are drained.
func (p *backfillPicker) next(ctx context.Context, attempt int) (backfillRow, error) {
	if p.armRuns {
		return p.pick(ctx, p.callerClasses, backfillPickNewest)
	}
	if attempt%2 == 1 && !p.callerDrained {
		row, err := p.pick(ctx, p.callerClasses, backfillPickNewest)
		if !errors.Is(err, pgx.ErrNoRows) {
			return row, err
		}
		// Nothing pending the caller can read: this pick and the rest of
		// the request go to the old end.
		p.callerDrained = true
	}
	return p.oldEnd(ctx)
}

// oldEnd is the pick of the old end with the arm off: the block of any scope
// that has waited longest. Two kinds of block wait there. One that has not
// overrun the sync budget waits since its created_at (pick, oldest first).
// One that has, and has sat out its backoff, waits since that cut
// (pickOverran): it queues again where it was cut, behind every block that
// was pending then. In its created_at place it would come back ahead of
// them after every backoff, and with as many blocks that cannot fit the
// budget as there are requests in a backoff period nothing behind them
// would be embedded; after everything else, as before the second review of
// #214, it is never reached while callers keep writing. The older of the two
// heads is the pick.
func (p *backfillPicker) oldEnd(ctx context.Context) (backfillRow, error) {
	if !p.overranRead {
		row, err := p.pickOverran(ctx, p.anyClasses())
		switch {
		case err == nil:
			p.overran = &row
		case !errors.Is(err, pgx.ErrNoRows):
			return backfillRow{}, err
		}
		p.overranRead = true
	}
	row, err := p.pick(ctx, p.anyClasses(), backfillPickOldest)
	none := errors.Is(err, pgx.ErrNoRows)
	if (err != nil && !none) || p.overran == nil {
		return row, err
	}
	if !none && !p.overran.queued.Before(row.queued) {
		return row, nil
	}
	row = *p.overran
	// Taken: the next pick of the old end reads the head anew.
	p.overran, p.overranRead = nil, false
	return row, nil
}

// embedServableClasses builds the classes of the backfill pick
// (store.PendingClasses) from the pool's embed ceilings and the sensitivity
// floor: a block is servable iff the rank of floor.Apply(sensitivity, scope)
// is at most the ceiling of its scope, which is what Chain(RoleEmbed,
// floor.Apply(sensitivity, scope), scope) decides for one block
// (TestEmbedServableClassesMatchChain). Since the floor only raises and a
// scope's ceiling is never below the shared one, a scope takes either every
// sensitivity up to its ceiling or, when its floor is above that ceiling,
// none.
//
// within binds the pick to scopes (the caller's read scopes): every class is
// then a pair of one of them and one sensitivity it takes, so the pick reads
// those scopes only. nil means every scope: the shared levels for every scope
// but the floored-out ones (Dead), plus pairs for the levels a scope's own
// embed backend takes above the shared ceiling. Both lists are the size of
// the configuration, not of the backlog.
func embedServableClasses(c backends.TrustCeilings, floor config.ScopeFloor, within []string) store.PendingClasses {
	cl := store.NewPendingClasses()
	// takes lists what one scope sends to an embed backend, lowest first.
	takes := func(scope string, above int) []string {
		ceiling := c.For(scope)
		if floor.Apply(backends.SensPublic, scope).Rank() > ceiling {
			return nil
		}
		var out []string
		for _, l := range backends.SensitivityLevels {
			if r := l.Rank(); r > above && r <= ceiling {
				out = append(out, string(l))
			}
		}
		return out
	}
	pair := func(scope string, levels []string) {
		for _, l := range levels {
			cl.PairScopes = append(cl.PairScopes, scope)
			cl.PairLevels = append(cl.PairLevels, l)
		}
	}
	if within != nil {
		scopes := slices.Clone(within)
		slices.Sort(scopes)
		for _, s := range slices.Compact(scopes) {
			pair(s, takes(s, -1))
		}
		return cl
	}
	for _, l := range backends.SensitivityLevels {
		if l.Rank() <= c.Shared {
			cl.Shared = append(cl.Shared, string(l))
		}
	}
	for s := range floor {
		if floor.Apply(backends.SensPublic, s).Rank() > c.For(s) {
			cl.Dead = append(cl.Dead, s)
		}
	}
	slices.Sort(cl.Dead)
	private := slices.Sorted(maps.Keys(c.Private))
	for _, s := range private {
		pair(s, takes(s, c.Shared))
	}
	return cl
}

// GrantFloorDefault is the conservative egress lower bound applied to EVERY
// grant-mediated block, fail-closed INDEPENDENT of the grantee's own config — it
// closes the fail-OPEN rift of a naive max(owner, grantee) when the grantee has no
// floor configured (the normal case, design/07 §5.4). A grant-mediated block can
// never leave for an external backend below personal.
//
// TENANT-DECISION(grant-floor-default): personal — umentscheidbar, konservativer
// Richtwert (one step over public/internal; raise to credentials to forbid all
// grant-mediated external egress). design/07 §5.4 ED-B8.
const GrantFloorDefault = backends.SensPersonal

// annotateSensitivities writes the floor-adjusted sensitivity onto EVERY
// result — not top-N: filterSuperseded and graph placement advance stragglers
// from beyond any window into the final llmSources (F3 §2.3). IDs missing
// from the map (deleted/archived between RRF and lookup) act as credentials
// (fail-closed).
//
// T43 (design/07 §5.4, ED-B8): a GRANT-MEDIATED result — its scope is NOT in the
// caller's readScopes, so it is visible ONLY via a block grant — has its egress
// floor hung on the GRANTEE identity, not the owner's: effective sensitivity =
// max(ownerFloor, granteeFloor, GrantFloorDefault, block.sensitivity). granteeFloor
// is the grantee tenant's strictest per-scope floor (resolved at the call site);
// GrantFloorDefault is the config-independent backstop. A non-grant result (scope
// IN readScopes) keeps today's owner-only floor — byte-identical to the scope-only
// path.
func annotateSensitivities(results []rrf.SearchResult, sensMap map[string]store.BlockSensitivity, floor config.ScopeFloor, readScopes []string, granteeFloor backends.Sensitivity) {
	for i := range results {
		bs, ok := sensMap[results[i].ID]
		if !ok {
			results[i].Sensitivity = backends.SensCredentials
			continue
		}
		eff := floor.Apply(bs.Sensitivity, bs.Scope)
		if !contains(readScopes, bs.Scope) {
			eff = backends.MaxSensitivity(eff, granteeFloor, GrantFloorDefault)
		}
		results[i].Sensitivity = eff
	}
}

// sensitivityScopes lists the distinct scopes of the looked-up candidates,
// the scopes whose owners' floors the annotation needs (backfillFloor).
func sensitivityScopes(sensMap map[string]store.BlockSensitivity) []string {
	scopes := make([]string, 0, 4)
	for _, bs := range sensMap {
		if !slices.Contains(scopes, bs.Scope) {
			scopes = append(scopes, bs.Scope)
		}
	}
	return scopes
}

// granteeScopeFloor resolves the STRONGEST per-scope sensitivity floor configured
// across ALL scopes the grantee tenant owns (design/07 §5.4): a grant-mediated
// block is held to the grantee's strictest egress floor, never just its home
// scope. Unconfigured scopes contribute nothing (SensPublic is the neutral fold
// element). The floor of each scope is the one its tenant sets at every one of
// its scopes (settings.OwnerFloor, issue #750) with the caller's floor folded
// in, not the caller's home generation alone: a row another admin of the
// tenant wrote at another home scope binds the tenant here as it does on the
// query path and in the background. A lookup that fails (the tenant's
// scopes, or a floor row whose configuration does not build) answers
// credentials: the grant-mediated blocks then leave for no backend below
// full trust, never on a lower floor than the tenant set.
func (h *QueryHandler) granteeScopeFloor(ctx context.Context, tenantID string, floor config.ScopeFloor) backends.Sensitivity {
	scopes, err := store.TenantScopes(ctx, h.pool, tenantID)
	if err != nil {
		slog.Warn("query: grantee scope floor lookup failed; grant-mediated results act as credentials", "error", err)
		return backends.SensCredentials
	}
	folded, err := settings.OwnerFloor(ctx, h.pool, h.cfg, floor, scopes)
	if err != nil {
		slog.Warn("query: grantee scope floor unreadable; grant-mediated results act as credentials", "error", err)
		return backends.SensCredentials
	}
	maxFloor := backends.SensPublic
	for _, s := range scopes {
		maxFloor = backends.MaxSensitivity(maxFloor, folded.Apply(backends.SensPublic, s))
	}
	return maxFloor
}

// rerankLogEntry builds the query-rerank llmlog row (MW11, design/05 §4.4b
// rerank row). Under a WIRED call, duration_ms is the wait-free physical
// span and queue_wait_ms the lease wait (§4.4a — the caller-side clock
// starts before the acquire and would double-count the wait under
// enforcement). A non-wired outcome (the early-outs inside
// RerankCrossEncoder: <3 results, empty doc set) keeps the caller span —
// there was no lease, nothing inflates — and carries no queue_wait_ms
// (fabricating a 0 there would pollute the wait distribution with rows
// that never entered a queue). Class is the handler's admission binding
// (interactive; rejected admissions never reach this builder). apiKeyID is
// the caller attribution every foreground row carries (T35b): the tenant
// quota's call budget counts attributed rows only, so a NULL here kept the
// cross-encoder call out of daily_calls although its chain is gated (§C3).
func rerankLogEntry(model string, b backends.Backend, required backends.Sensitivity,
	blockIDs []string, tel rrf.RerankWire, callerSpan time.Duration, rerr error, class dispatch.Class, apiKeyID string,
) llmlog.Entry {
	entry := llmlog.Entry{
		Pipeline:            "query-rerank",
		APIKeyID:            apiKeyID,
		Model:               model,
		Host:                b.Host,
		Duration:            callerSpan,
		Err:                 rerr,
		BlockIDs:            blockIDs,
		RequiredSensitivity: string(required),
		Attempt:             1,
		BackendName:         b.Name,
		BackendTrust:        string(b.Trust),
		BackendLocality:     b.Locality,
		DispatchClass:       class.String(),
	}
	if tel.Wired {
		entry.Duration = tel.WireDur
		w := tel.WaitMs
		entry.QueueWaitMs = &w
	}
	// The call archive's id of the call (#680 layer 3): the bridge from its
	// archive row to this one.
	if tel.CallID != "" {
		entry.Metadata = map[string]any{"call_id": tel.CallID}
	}
	return entry
}

// rerankRequired folds the operation requirement of the rerank stage:
// max(query sensitivity, the candidates that actually go to the reranker —
// the top maxDocs, not the full 200-candidate set).
func rerankRequired(querySens backends.Sensitivity, results []rrf.SearchResult, maxDocs int) backends.Sensitivity {
	n := len(results)
	if n > maxDocs {
		n = maxDocs
	}
	parts := make([]backends.Sensitivity, 0, n+1)
	parts = append(parts, querySens)
	for i := 0; i < n; i++ {
		parts = append(parts, results[i].Sensitivity)
	}
	return backends.MaxSensitivity(parts...)
}

// logEmbedWire records one slim llmlog row for an embed wire-call sequence
// (no bodies; block_ids where the call embedded block content — §2.7.3).
// served is nil when every attempt failed. MW11: duration/queue_wait/abort
// derive from the attempts (§4.4a); the class is this handler's admission
// binding — interactive for BOTH pipelines here, including the pre-search
// backfill (E-U5(a): it runs inside the request latency; the dispatch class
// is deliberately separate from the T35b llmlog attribution).
func (h *QueryHandler) logEmbedWire(_ context.Context, pipeline string, required backends.Sensitivity, served *backends.Backend, attempts []embedcache.WireAttempt, blockIDs []string, err error, apiKeyID, callID string) {
	llm.LogEmbedWire(h.pool, pipeline, backends.RoleEmbed, required, served, attempts, blockIDs, err, apiKeyID, h.embedAdmission().Class, callID)
}

// dropSettledSuperseded removes the blocks a pinned supersedes link settles
// (dream.SupersedesMap's settled set), regardless of whether their successor
// is in results. Preserves the order of the rest.
func dropSettledSuperseded(results []rrf.SearchResult, settled map[string]bool) []rrf.SearchResult {
	if len(settled) == 0 {
		return results
	}
	kept := make([]rrf.SearchResult, 0, len(results))
	for _, r := range results {
		if settled[r.ID] {
			slog.Info("dropSettledSuperseded: removed", "block_id", r.ID)
			continue
		}
		kept = append(kept, r)
	}
	return kept
}

// filterSuperseded removes blocks from results that are superseded by another block
// also present in the results. This ensures the LLM sees current information.
// Safety rule: a superseded block is only removed if its superseder is in the result set.
// Preserves RRF score ordering.
//
// Welle 46 Convention-Switch (2026-05-22): supersedesMap is now keyed by the
// OUTDATED block id with values = newer source ids that supersede it (English
// "A supersedes B" → key=B, value=[A]). The body of this function does not
// change because it already operated on the abstract "id → []supersederIDs"
// shape; the inversion lives in dream.SupersedesMap.
func filterSuperseded(results []rrf.SearchResult, supersedesMap map[string][]string) []rrf.SearchResult {
	if len(supersedesMap) == 0 {
		return results
	}

	// Build set of all result IDs for O(1) lookup.
	resultSet := make(map[string]bool, len(results))
	for _, r := range results {
		resultSet[r.ID] = true
	}

	filtered := make([]rrf.SearchResult, 0, len(results))
	for _, r := range results {
		supersederIDs, isSuperseded := supersedesMap[r.ID]
		if !isSuperseded {
			filtered = append(filtered, r)
			continue
		}

		// Only remove if at least one superseder is also in the results.
		supersederPresent := false
		for _, sid := range supersederIDs {
			if resultSet[sid] {
				supersederPresent = true
				break
			}
		}
		if supersederPresent {
			slog.Info("filterSuperseded: removed",
				"block_id", r.ID,
				"superseded_by", supersederIDs,
			)
		} else {
			filtered = append(filtered, r)
		}
	}
	return filtered
}

// reportRerankOutcome books the outcome of one cross-encoder rerank call on
// the pool's health and returns the row it is booked on (the row the
// dispatcher picked; the chain head for the caller's log lines when none
// was) and whether a call was booked — the health report here, the llmlog
// row at the caller: a success clears the row's failure state, a failure is
// classified and reported. Nothing is booked when no row was asked (served
// nil): fewer results than rrf.RerankMinResults return before any call, and
// an admission refusal is no attempt (MW5) — a success booked on the head
// would clear the state of a row that may be sitting out (review of #646).
func reportRerankOutcome(pool *backends.Pool, chain []backends.Backend, served *backends.Backend, rerr error) (backends.Backend, bool) {
	if served == nil || llm.IsAdmissionError(rerr) {
		return chain[0], false
	}
	b := *served
	if rerr == nil {
		pool.ReportSuccess(b.ID)
	} else {
		pool.ReportFailure(b.ID, b.Classify(rerr), 0)
	}
	return b, true
}
