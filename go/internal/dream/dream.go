package dream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// chatJSON is the test seam through which the dream pipeline calls the LLM.
// Test files install canned implementations (mockChatJSON in evaluate_test.go,
// SetChatJSONForTest in export_test.go) to inject ChatResponse values without
// touching the HTTP transport. The loose (host, apiKey, model, think)
// signature is deliberately stable across the F1 signature waves so the
// override closures in every dream test file keep compiling — the jsonMode
// parameter dreamChat gained deliberately did NOT widen it: an installed seam
// answers canned content, where the wire's JSON mode has no meaning. Every
// statement about that mode therefore belongs in a test with the seam
// UNINSTALLED (dream_protocol_test.go). nil outside tests — dreamChat then
// takes the production wire path, which is the only place the backend's
// protocol and the JSON mode are read.
var chatJSON func(ctx context.Context, host, apiKey, model string, think *bool, systemPrompt, userPrompt string, opts llm.Options, timeout time.Duration) (*llm.ChatResponse, error)

// dreamChat routes one dream LLM call. With the chatJSON test seam installed
// it forwards the backend's loose tuple there; in production it calls llm with
// the full backend, whose Protocol selects the wire path (/api/chat vs
// /v1/chat/completions). The dream.Protocol package var died here in F1-W6:
// the protocol now arrives only inside the backends.Backend parameter of the
// public dream entry points.
//
// jsonMode picks llm.ChatJSON (OpenAI response_format:{"type":"json_object"} /
// Ollama top-level "format":"json") over the plain llm.Chat. It is a PER-CALL
// parameter, not a property of the router: the four parsing stages and the
// daily synthesis disagree about it permanently — the synthesis prompt asks
// for prose and its answer is stored verbatim, so a grammar there can only
// corrupt the artefact, while the parsing stages want the constraint by
// default.
func dreamChat(ctx context.Context, chatB backends.Backend, systemPrompt, userPrompt string, opts llm.Options, timeout time.Duration, jsonMode bool) (*llm.ChatResponse, error) {
	if chatJSON != nil {
		return chatJSON(ctx, chatB.Host, chatB.APIKey, chatB.Model, chatB.Think.Ptr(), systemPrompt, userPrompt, opts, timeout)
	}
	if jsonMode {
		return llm.ChatJSON(ctx, chatB, systemPrompt, userPrompt, opts, timeout)
	}
	return llm.Chat(ctx, chatB, systemPrompt, userPrompt, opts, timeout)
}

// The two accepted values of config dream.json_mode. They live here, next to
// the resolver that reads them, because config validates AGAINST this package
// (the layering allows config → dream, never the reverse) — the same relation
// V16c has to KeywordsTimeout and V18 to DefaultNumPredict.
const (
	// JSONModeStrict sends the dialect's JSON-mode marker on the four parsing
	// stages. Today's behavior and the default.
	JSONModeStrict = "strict"
	// JSONModeOff sends plain chat there: the JSON contract stays in the
	// prompt and the local parsers are the only validator.
	JSONModeOff = "off"
)

// wantJSONMode resolves the wire policy of ONE parsing dream stage from the
// router, mirroring temporalTimeout: an unset router field (a router built
// without config wiring — every test, and any caller predating the key) reads
// as strict, so nothing changes without an explicit opt-out. Only the exact
// normalized "off" turns the marker off; config V20 rejects everything else
// long before it reaches here, and a hand-built router with a typo keeps the
// safe half of the pair.
//
// The nil check is parity with temporalTimeout, not a reachable state: chat is
// a method, so the receiver exists at every call site.
func wantJSONMode(r *Router) bool {
	if r == nil {
		return true
	}
	return strings.ToLower(strings.TrimSpace(r.JSONMode)) != JSONModeOff
}

const (
	// Version marks the Dream pipeline generation. Persisted with every link.
	// v1 = Pre-Reset (weighted-gate era, Pre-Reset-Audit 2026-04-20: 53% CORRECT at raw>=0.7).
	// v2 = Post-Reset Ideallinie: raw_confidence column, per-type raw thresholds
	//      (factual>=0.9), causal-temporal-check, topic-map-exclude, ApplySupersedes on raw.
	// v3 = Session 24 (2026-04-23): qwen3.6:27b + V5 prompt (topical-as-fallback,
	//      supersedes VERY RARE, causal accepts decision→implementation),
	//      factual threshold 0.9→0.7. Benchmark: 62.3% accuracy on stable gold (+19.7pp).
	// v4 = Session 25 (2026-05-04): hard-cap 5 with type-diversity tie-break,
	//      drift-format counter in metadata, prompt_tokens persistence,
	//      parseLinks tolerates object-form drift, replace-semantics with
	//      snapshot revert. Prompt remains V5 — V6 was attempted (commit 6b37662)
	//      but reverted: stable-gold n=122 showed V6 net-worse than V5 (54.1%
	//      vs 57.4%, topical-recall 76→63%). V7 prompt iteration is open work.
	// v5 = Welle 38b (2026-05-06): adds 'recurrent' relationship class detected
	//      by a separate Phase-1 (same dim+value in context_temporal AND
	//      title-similarity > 0.5) + Phase-2 (LLM-confirm) pass, run after the
	//      main evaluate so recurrent wins over topical for the same pair.
	//      Pre-Empirie audit-w38b-results.json: 27 Phase-1 candidates → 18
	//      RECURRENT + 2 SUPERSEDES + 7 NEITHER (74% precision). 'recurrent'
	//      raw_confidence floor is 0.8 (one quantisation step above the others).
	//      Welle 38a (massFactor in writelinks) was rejected by Pre-Empirie —
	//      target_q is flat across num_dates, no num_dates × quality damping.
	Version = 5

	// CooldownActiveDays is how long Dream waits for blocks that produced links (re-check sooner).
	CooldownActiveDays = 3
	// CooldownInertDays is how long Dream waits for blocks that produced no links.
	CooldownInertDays = 14
	// CooldownTransientMinutes is for transient system errors (LLM timeout, Ollama restart).
	// Short enough that a recovered GPU continues the pass promptly, long enough that a
	// persistent outage doesn't spin-retry every 20s.
	CooldownTransientMinutes = 5

	// CooldownKeywordFailMinutes is for blocks whose LLM keyword extraction
	// failed all retries. Unlike transient system errors, a block that
	// deterministically yields no keywords (content that makes the model
	// degenerate, e.g. heavy backslash paths — prod 2026-08-22, BRADES block)
	// would otherwise be re-picked every ~6 min and burn a full 3-attempt
	// keyword generation each time, stalling the whole dream cycle (workers=1).
	// 12h parks it until a model/content change makes a retry worthwhile.
	CooldownKeywordFailMinutes = 12 * 60

	// MaxKeywords is the keyword-count factor of the aggregate candidate cap
	// (MaxCandidatesPerKeyword*MaxKeywords, enforced in appendCandidates and
	// modelled by promptguard's dream-eval budget row). It does NOT bound the
	// keyword list itself: GenerateKeywords' prompt asks for 5 to 8 concepts
	// (keywords.go) and nothing truncates the result, so a cycle can run more
	// than MaxKeywords searches. Clamping the list is a separate decision —
	// it would drop the topics keywords 6-8 cover.
	MaxKeywords = 5

	// MaxCandidatesPerKeyword limits RRF results per keyword search.
	MaxCandidatesPerKeyword = 5

	// MaxLinksPerCycle caps the number of links created per cycle.
	// Enforced in EvaluateRelationships after confidence filtering, sorted by
	// confidence DESC with type-diversity tie-break.
	MaxLinksPerCycle = 5
)

// BlockInfo holds the fields Dream needs from a block.
type BlockInfo struct {
	ID       string
	Title    string
	Category string
	Content  string
	Scope    string
	// Sensitivity is the EFFECTIVE classification at the trust gate:
	// RunDreamCycle floors the stored value once after the pick; candidate
	// lookups floor per row. Zero value acts as credentials downstream
	// (backends.MaxSensitivity, fail-closed).
	Sensitivity              backends.Sensitivity
	QualityScore             float64
	Embedding                []float32
	UpdatedAt                time.Time
	CreatedAt                time.Time
	DreamKeywords            []string // nil when not yet generated — RunDreamCycle will invoke the LLM
	// TemporalDue reports that the temporal review has not reviewed the
	// title and content the pick read (store.TemporalReviewDueCol, issue
	// #452); PickBlock answers it on the row it hands out.
	TemporalDue bool
}

// textVersion names the text b carries: what the cycle's model calls read of
// the block (issue #452).
func (b *BlockInfo) textVersion() store.TextVersion {
	return store.TextVersionOf(b.Title, b.Content)
}

// CycleTimeout is the maximum duration for a single dream cycle.
// Prevents cascading Ollama timeouts from blocking the scheduler.
// Must exceed DreamTimeout (evaluate call) + keyword-embed + RRF overhead.
const CycleTimeout = 700 * time.Second

// CycleTimeoutOf resolves the whole-cycle deadline from the bare configured
// value: > 0 wins (config.Dream.CycleTimeout, hot), otherwise the package
// CycleTimeout constant (legacy behavior). 0 is the documented "package
// default" sentinel, mirroring temporalTimeout's contract; a negative value
// cannot reach a running cycle (config V16c is an ERROR on it) and falls back
// here as the second line of defence.
//
// This is the scalar form for callers that hold the duration but no router —
// internal/config's Validate, which is parameter-pure and has no business
// constructing a Router to read one number.
func CycleTimeoutOf(d time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return CycleTimeout
}

// pickClaimGrace is the head-room PickClaimTTL adds on top of the cycle
// deadline: the claim has to outlive the LAST statement of the cycle, not
// just the deadline itself — the tail bookkeeping (quality score, cooldown,
// canonical promotion) still runs after it.
const pickClaimGrace = 1 * time.Minute

// PickClaimTTL sizes the transient claim PickBlock writes onto the block it
// hands out, from the cycle's effective whole-cycle deadline.
//
// The claim is the ONLY thing keeping a sibling dream worker off an in-flight
// block (Welle-49): the row lock is gone the moment the pick statement
// returns. It was a bare CooldownTransientMinutes = 5 min, which was already
// 2.3x short of the 700s constant on root, and dream.cycle_timeout turns that
// mismatch into an operator-settable one — at the 2400s this PR documents,
// a 5-minute claim expires eight times inside a single cycle and the
// parallelism fix is a no-op for every cycle.
//
// So: cycle + grace, with the 5 minutes kept as a FLOOR so crash recovery of
// a very short cycle stays as prompt as it is today. Crash recovery of a long
// cycle degrades to cycle+1min, which is the honest bound anyway — a worker
// cannot hold a block longer than its own cycle context allows.
//
// A title or content write ends the claim (store.InvalidateEmbeddingTx, issue
// #452): the block is due with its new text, and with dream.parallelism above
// one another worker can take it while the cycle over the old text still runs.
// What that cycle finds is bound to the text it picked and does not land.
//
// CooldownTransientMinutes itself stays what it is for the explicit error
// paths (keyword generation exhausted, eval failure, temporal failure): those
// are post-cycle retry delays, not claims.
func PickClaimTTL(r *Router) time.Duration { return ClaimTTL(CycleTimeoutFor(r)) }

// ClaimTTL is PickClaimTTL for a caller that holds the configured
// dream.cycle_timeout (0: the package default) and no router.
func ClaimTTL(cycle time.Duration) time.Duration {
	return max(CycleTimeoutOf(cycle)+pickClaimGrace, CooldownTransientMinutes*time.Minute)
}

// CycleTimeoutFor is CycleTimeoutOf for callers that hold the cycle's router:
// the enclosing context.WithTimeout in RunDreamCycle and the scheduler's
// outer cycle context both read it, so one knob bounds the whole cycle and
// both contexts read the same field of the same struct. A nil router resolves
// to the package default.
func CycleTimeoutFor(r *Router) time.Duration {
	if r == nil {
		return CycleTimeout
	}
	return CycleTimeoutOf(r.CycleTimeout)
}

// Throttle is called between GPU-intensive steps to allow cooldown.
// Returns an error if the context was cancelled during the wait.
type Throttle func(ctx context.Context) error

// NoThrottle is a no-op throttle for full-speed mode.
func NoThrottle(_ context.Context) error { return nil }

// RunDreamCycle executes one dream cycle: pick → keywords → search → evaluate → link.
// Returns the number of links created, or 0 if no block was available.
// r routes every LLM/embed call through the backend pool (G28/F3-P4): the
// chains resolve per call with the involved blocks' effective sensitivity,
// so a pool mutation is live on the next call and the trust gate sits
// structurally before every prompt build. backoff is the only threading
// chain to the cooldown: SetDreamCooldown/SetDreamCooldownMinutes are called
// exclusively cycle-internally, never by the scheduler.
// Cyclop threshold exceeded by 1 due to sequential error/skip branches per pipeline step;
// extracting helpers would obscure the linear flow without reducing real complexity.
//
//nolint:cyclop // pipeline function with linear step sequence
func RunDreamCycle(ctx context.Context, pool *pgxpool.Pool, r *Router, opts llm.Options, backoff BackoffConfig, readScopes []string, throttle Throttle) (int, error) {
	// Empty-window gate (before everything else, the backend probe included):
	// a non-nil, empty readScopes is a bound tenant whose clamp
	// (read_scopes ∩ owned) left nothing — no pick, no claim, no LLM call.
	// nil stays the legacy unbounded pass. See windowClosed.
	if windowClosed(readScopes) {
		slog.Debug("dream: empty read window — cycle skipped before pick")
		return 0, nil
	}

	// Step 0 (G28): cycle-skip BEFORE the block pick when no backend serves
	// the dream role at all (gaming toggle, disabled rows, missing role).
	// Returning (0, nil) sends the scheduler loop into its idle wait WITHOUT
	// claiming a block — the skip must not touch any block cooldown, or
	// gaming sessions would smear the back-off statistics (design 03 §2.4).
	// The scheduler's loop asks first (BackendNotice, which tells the
	// operator once per change of state); this check is the guard of every
	// other caller and of a pool that changed in between, so it logs at
	// DEBUG (issue #495).
	if !r.available(backends.RoleDream) {
		slog.Debug("dream: no eligible dream backend — cycle skipped before pick", "tenant_scope", r.Tenant)
		return 0, nil
	}

	ctx, cancel := context.WithTimeout(ctx, CycleTimeoutFor(r))
	defer cancel()

	// ONE policy snapshot per cycle (WF T8, blocktype doctrine): pick
	// eligibility, the candidate sieve (searchByKeywords) and the WriteLinks
	// target/link-class gates all read the same tenant-resolved generation.
	// nil registry = wiring bug, fail loudly — never silently builtin.
	typeSet := r.TypeSet(ctx)
	if typeSet == nil {
		return 0, fmt.Errorf("dream: no block-type registry wired (Router.Blocktypes nil)")
	}

	// Step 1: Pick a block — scoped to the iteration's entitlement-clamped read
	// window (WF T12): the DreamLinkableTypes allowlist above is this tenant's
	// resolved generation (Router.TypeSet → SnapshotForTenant), so the pick MUST
	// be bound to the tenant's own scopes or A's policy would govern B's blocks
	// (design/01 §7-T12). readScopes is read_scopes ∩ owned; single-tenant it is
	// the raw read window, so the pick set is byte-identical to pre-T12 there.
	block, err := PickBlock(ctx, pool, typeSet.DreamLinkableTypes(), readScopes, PickClaimTTL(r))
	if err != nil {
		return 0, fmt.Errorf("dream: pick: %w", err)
	}
	if block == nil {
		return 0, nil // No eligible blocks.
	}

	// Effective sensitivity once per cycle: stored class + scope floor. Every
	// downstream consumer (keywords, temporal, eval max-fold, keyword-embed)
	// reads the floored value from the BlockInfo.
	block.Sensitivity = r.FloorSens(block.Sensitivity, block.Scope)

	slog.Info("dream: picked block",
		"block_id", block.ID,
		"title", block.Title,
		"quality_score", block.QualityScore,
	)

	// Step 1b: Validate temporal dimensions (deterministic + LLM).
	// Once per version of the block — the title and content the review reads
	// (issue #452): the pick answers TemporalDue for the row it hands out, and
	// the review writes the version it reviewed with its rows, only while the
	// block holds it (store.PopulateTemporalReview). Repeated cooldown-rechecks
	// of an unchanged block skip this step, and so do writes of tags or
	// metadata — context_temporal already holds the review's findings.
	//
	// A review that failed — on the database, in its LLM call, or with an
	// answer that does not parse — wrote no version, and one whose write
	// found the block changed (dropped) wrote none either: the block stays
	// due and its next pick reviews it again. What bounds such a block
	// is the pick's claim and the cooldown the cycle ends with, not the
	// review: the pick does not select by due-ness.
	if block.TemporalDue {
		dropped, err := ValidateTemporal(ctx, pool, r, opts, block)
		switch {
		case err != nil:
			slog.Warn("dream: temporal validation failed (non-fatal), the block stays due", "block_id", block.ID, "error", err)
		case dropped:
			slog.Info("dream: temporal validation not recorded — the block's title or content changed since the pick, or it is gone",
				"block_id", block.ID)
		}
	}

	// Throttle: after LLM (temporal) → before embed (keywords).
	if err := throttle(ctx); err != nil {
		return 0, err
	}

	// Step 2: Get keywords — LLM-generated and persisted per block.
	// Reuse stored keywords on subsequent cooldown-rechecks; generate once per
	// title and content (a write that changes either drops them,
	// store.InvalidateEmbeddingTx, issue #452)
	// via the Dream model (retries on timeout/parse/count-too-low handled inside
	// GenerateKeywords). On final failure: cool the block and try again next pass —
	// no fallback to deterministic extraction, which produces code-syntax noise.
	keywords := block.DreamKeywords
	if len(keywords) == 0 {
		generated, genErr := GenerateKeywords(ctx, pool, r, block)
		if genErr != nil {
			slog.Warn("dream: keyword generation failed (LLM + deterministic fallback), parking block",
				"block_id", block.ID, "cooldown_minutes", CooldownKeywordFailMinutes, "error", genErr)
			// Not the 5-min transient cooldown: a block that deterministically
			// fails keyword extraction (degenerate model output on its content)
			// would re-pick every ~6 min and stall the cycle. Park it 12h.
			_ = SetDreamCooldownMinutes(ctx, pool, block, CooldownKeywordFailMinutes)
			return 0, fmt.Errorf("dream: keyword generation: %w", genErr)
		}
		slog.Info("dream: keywords generated by LLM",
			"block_id", block.ID, "count", len(generated))
		// Persist so future cycles reuse. Failure is non-fatal — we still have them in memory.
		//
		// Only while the block holds the title and content they were
		// generated from (issue #452): the call runs without a lock, and a
		// write that replaced either meanwhile has already dropped the
		// block's keywords (store.InvalidateEmbeddingTx). Stored unbound,
		// the keywords of the replaced text would stand for the new one in
		// every later cycle. This cycle still uses them, for the text it
		// picked.
		tag, persistErr := pool.Exec(ctx,
			`UPDATE context_blocks
			SET dream_keywords = $2, dream_keywords_generated_at = now()
			WHERE id = $1 AND title = $3 AND content = $4`,
			block.ID, generated, block.Title, block.Content,
		)
		switch {
		case persistErr != nil:
			slog.Warn("dream: keyword persistence failed (non-fatal)",
				"block_id", block.ID, "error", persistErr)
		case tag.RowsAffected() == 0:
			slog.Info("dream: keywords not stored — the block's title or content changed since the pick, or it is gone",
				"block_id", block.ID)
		}
		keywords = generated
	}

	slog.Info("dream: keywords ready",
		"block_id", block.ID,
		"keywords", keywords,
	)

	// Throttle after (potential) LLM keyword call → before embed.
	if err := throttle(ctx); err != nil {
		return 0, err
	}

	// Step 3: Search per keyword via RRF.
	candidates, capped, err := searchByKeywords(ctx, pool, r, typeSet, keywords, readScopes, block)
	if err != nil {
		slog.Warn("dream: keyword search failed", "block_id", block.ID, "error", err)
		_ = SetDreamCooldownMinutes(ctx, pool, block, CooldownTransientMinutes)
		return 0, err
	}

	if len(candidates) == 0 {
		slog.Info("dream: no candidates found", "block_id", block.ID)
		_ = SetDreamCooldown(ctx, pool, block, true /* inert: no candidates */, backoff)
		return 0, nil
	}

	// candidate_cap_hit / candidates_capped make a bound that FIRED countable
	// instead of inferable. It is not a pure cost saving: the dropped hits are
	// candidates the eval never sees, and a cycle whose only link would have
	// come from one of them writes zero links and is booked inert below
	// (SetDreamCooldown, up to dream.backoff_cap days). The same count reaches
	// context_llm_log on the dream-eval row (evaluateRelationships).
	slog.Info("dream: candidates found",
		"block_id", block.ID,
		"candidate_count", len(candidates),
		"candidate_cap_hit", capped > 0,
		"candidates_capped", capped,
	)

	// Throttle: after embed (keywords) → before LLM (evaluation).
	if err := throttle(ctx); err != nil {
		return 0, err
	}

	// Step 4: LLM evaluation.
	links, unevaluated, err := evaluateRelationships(ctx, pool, r, opts, *block, candidates, capped)
	if err != nil {
		// Preempt semantics pin (MW19, design/02 §4.6 dream-eval row): a
		// dispatcher preempt is a scheduling decision, not a quality signal
		// about the block — it takes the SAME transient cooldown as any other
		// transient failure and NEVER SetDreamCooldown (no dream_eval_count
		// advance, P-N6). The distinction travels EXCLUSIVELY on the returned
		// error chain via errors.Is (wrap contract §4.2.6); context.Cause
		// stays dispatcher-internal. Log-only branch: an INFO instead of a
		// WARN, because nothing failed — the block retries in ≥5 min with its
		// persisted keywords, the next cycle picks the next block.
		if errors.Is(err, dispatch.ErrPreempted) {
			slog.Info("dream: evaluation preempted by interactive demand — transient cooldown, no back-off advance",
				"block_id", block.ID)
		} else if evalEndsInert(err) {
			// The answer was truncated at the output cap AND again on the
			// bounded retry at r.CapRetryFactor times the resolved cap
			// (evaluateRelationships escalates only after the retry was
			// actually spent), or the prompt has no room for a candidate
			// (ErrEvalNoRoom, no call made). The transient path is the wrong
			// home for either: it has no attempt counter, so the block would
			// come back every five minutes to a prompt that will not fit. Book
			// it as a completed-but-inert eval instead — dream_eval_count + 1,
			// dream_last_inert, InertOffset on the back-off curve — the same
			// booking a "nothing relates" verdict gets. The block is not
			// abandoned: it re-dreams later on the curve, and after the cap,
			// the factor or the budget is raised the next cycle links it
			// normally.
			// One exception: a prompt only the windows of the rows have no room
			// for is no statement about the block (ErrEvalNoWindow).
			bookEvalWithoutAnswer(ctx, pool, block, err, opts, r, backoff)
			return 0, err
		} else {
			slog.Warn("dream: evaluation failed", "block_id", block.ID, "error", err)
		}
		_ = SetDreamCooldownMinutes(ctx, pool, block, CooldownTransientMinutes)
		return 0, err
	}

	// The verdicts are about the texts this cycle read, and the write holds
	// them to that (issue #452); the recurrence's links below carry their own.
	bindLinks(links, *block, candidates)

	// Step 5 (Welle 38b, v5): detect recurrent pairs via temporal+title overlap and confirm
	// per-pair via LLM. Non-fatal on error: the eval links are written alone and the
	// dream cycle continues.
	//
	// Recurrence exception (MW19, design/02 §4.6 dream-recurrence row —
	// deliberate Tag-1 decision, not a gap): a preempted pair call inside
	// DetectRecurrence is a per-pair non-fatal skip, the cycle completes and
	// step 7 advances the back-off REGULARLY (dream_eval_count+1, full W49c
	// curve) — unlike a preempted MAIN eval above, which retries in 5 min
	// without an advance. The lost verdict is a recall delay on the
	// recurrence edge only; refinement (transient cooldown instead) is owned
	// by axis 05, the error-chain signature lies ready.
	recurrentLinks, recErr := DetectRecurrence(ctx, pool, r, opts, *block)
	if recErr != nil {
		slog.Warn("dream: recurrence detection failed (non-fatal)", "block_id", block.ID, "error", recErr)
	} else {
		// Recurrent links go AFTER the eval links: WriteLinks upserts in slice
		// order within its one transaction, so 'recurrent' overwrites a
		// 'topical' that EvaluateRelationships produced for the same pair —
		// recurrent is the more specific classification.
		links = append(links, recurrentLinks...)
	}

	// Step 5b: write eval AND recurrent links in ONE WriteLinks call. One call
	// is load-bearing, not cosmetic: WriteLinks replaces per CALL — once it
	// writes anything it deletes every unpinned link of the source whose
	// target is not in that call's batch (replaceStaleLinks, which also
	// reverts the snapshot of a deleted supersedes target). A second call for
	// the recurrent links therefore swept away all eval links this very cycle
	// had just written (live: 394 of 399 sources with a recurrent link had no
	// other outgoing link). DetectRecurrence reads no context_dream_links, so
	// detecting before the write costs the detection nothing.
	//
	// unevaluated are the candidates the eval's budget pass left out of its
	// prompt (#733): the model never saw them, so their existing links are no
	// stale links and the sweep keeps them as they are. A candidate the
	// aggregate cap dropped (capped) never entered the candidate set; its
	// link is swept like that of any block the search did not return this
	// cycle, the replace semantics the cycle has always had. A candidate whose
	// text changed since the search read it is kept like an unevaluated one.
	if len(links) > 0 {
		unevaluated = append(unevaluated, rewrittenCandidates(ctx, pool, candidates)...)
	}
	written, err := WriteLinks(ctx, pool, typeSet, block.ID, block.Scope, block.QualityScore, links, unevaluated...)
	if errors.Is(err, ErrSourceLeftScope) || errors.Is(err, store.ErrTextChanged) {
		// Moved or archived during the cycle: no verdict about the block was
		// recorded, so no back-off step either — a moved block comes back in
		// its new scope after the transient cooldown (issue #284). The same
		// when the source's text was replaced, or a target's while the batch
		// wrote (issue #452): the next cycle reads the current texts.
		slog.Info("dream: no links written, the transient cooldown applies", "block_id", block.ID, "reason", err)
		_ = SetDreamCooldownMinutes(ctx, pool, block, CooldownTransientMinutes)
		return 0, nil
	}
	// Every link found points to a target that was rewritten meanwhile: no
	// transient miss, or a block whose relations are rewritten all the time
	// would be evaluated every five minutes, and no inert one either.
	targetsRewritten := errors.Is(err, ErrTargetsRewritten)
	if targetsRewritten {
		slog.Info("dream: no links written, their targets were rewritten since the cycle read them", "block_id", block.ID, "links", len(links))
	} else if err != nil {
		slog.Warn("dream: write links failed", "block_id", block.ID, "error", err)
	} else if len(recurrentLinks) > 0 {
		slog.Info("dream: recurrent links written",
			"block_id", block.ID, "candidates", len(recurrentLinks), "written_total", written)
	}

	// Step 6: Update quality scores for source and linked blocks.
	if written > 0 {
		if err := UpdateQualityScore(ctx, pool, block.ID); err != nil {
			slog.Warn("dream: update quality score failed", "block_id", block.ID, "error", err)
		}
		for _, link := range links {
			if err := UpdateQualityScore(ctx, pool, link.TargetID); err != nil {
				slog.Debug("dream: update target quality score failed", "target_id", link.TargetID, "error", err)
			}
		}
	}

	// Step 7: Set adaptive back-off cooldown. inert = no links written this cycle,
	// which starts the block further up the curve (backoff.InertOffset); links
	// that were found but whose targets were rewritten do not count as none.
	_ = SetDreamCooldown(ctx, pool, block, written == 0 && !targetsRewritten, backoff)

	// Step 8: Promote eligible blocks to canonical.
	// Welle 46 Convention-Switch (2026-05-22): under "A supersedes B" → A=source=newer,
	// the SOURCE (current dream block) is the authoritative replacement. If the
	// cycle wrote at least one supersedes-link, the source is the promotion candidate
	// (quality boosted in step 6, no inbound supersedes). Pre-Welle-46 logic promoted
	// targets — under the old convention they were the newer block. With the
	// convention reversed and only the source side being the dream-block-of-cycle,
	// the promote check now runs once on block.ID.
	if written > 0 {
		hasSupersedes := false
		for _, link := range links {
			if link.Relationship == "supersedes" {
				hasSupersedes = true
				break
			}
		}
		if hasSupersedes {
			if promoted, err := PromoteToCanonical(ctx, pool, block.ID); err != nil {
				slog.Debug("dream: promote check failed", "block_id", block.ID, "error", err)
			} else if promoted {
				slog.Info("dream: promoted to canonical", "block_id", block.ID)
			}
		}
	}

	slog.Info("dream: cycle complete",
		"block_id", block.ID,
		"links_evaluated", len(links),
		"links_written", written,
	)

	return written, nil
}

// evalEndsInert reports an evaluation that ended without an answer a retry in
// five minutes could change: its answer was cut at the output cap twice
// (ErrOutputCapHit), or its prompt has no room for a candidate and no call
// was made (ErrEvalNoRoom, #745). RunDreamCycle books both as a
// completed-but-inert eval instead of the transient cooldown, except where the
// room is missing in the rows' windows alone (bookEvalWithoutAnswer).
func evalEndsInert(err error) bool {
	return errors.Is(err, ErrOutputCapHit) || errors.Is(err, ErrEvalNoRoom)
}

// bookEvalWithoutAnswer books an evaluation evalEndsInert reports: as a
// completed-but-inert one, or, where no window of the rows holds its prompt
// (ErrEvalNoWindow, #745), as none. That block waits the first step of the
// back-off curve, without a count and without its inert mark, and is
// evaluated once a row holds it: a missing row must not push a block up the
// curve, and five minutes would ask about the same prompt all day.
func bookEvalWithoutAnswer(ctx context.Context, pool *pgxpool.Pool, block *BlockInfo, err error, opts llm.Options, r *Router, bc BackoffConfig) {
	if !errors.Is(err, ErrEvalNoWindow) {
		logInertEval(err, block.ID, opts, r)
		_ = SetDreamCooldown(ctx, pool, block, true /* inert: cap hit twice, or no room */, bc)
		return
	}
	wait := bc.effectiveCooldownHours(0, false)
	slog.Warn("dream: no dream row's window holds the eval prompt, the block waits and no evaluation is counted",
		"block_id", block.ID, "wait_hours", wait)
	_ = SetDreamCooldownMinutes(ctx, pool, block, int(math.Ceil(wait*60)))
}

// logInertEval is the WARN line of an evaluation evalEndsInert books.
func logInertEval(err error, blockID string, opts llm.Options, r *Router) {
	if errors.Is(err, ErrEvalNoRoom) {
		// buildEvalRequest logged the sizes already.
		slog.Warn("dream: eval prompt has no room for a candidate — booking a completed-but-inert eval",
			"block_id", blockID)
		return
	}
	slog.Warn("dream: eval hit the output cap twice — booking a completed-but-inert eval",
		"block_id", blockID, "num_predict", opts.NumPredict, "factor", r.CapRetryFactor)
}

// PromoteToCanonical upgrades a block to 'canonical' if it meets all criteria:
// quality_score >= 0.8, no inbound supersedes, lifecycle_state = 'knowledge',
// and an outbound supersedes that stands: the cycle's verdict alone is none,
// since its link is not written over a target rewritten meanwhile (issue #452).
//
// Welle 46 Convention-Switch (2026-05-22): under the English convention
// "A supersedes B" → A=source=newer, B=target=outdated. A block is OUTDATED
// (and must not become canonical) when it appears as the TARGET of a
// supersedes-link — something newer (the source) has replaced it. The NOT
// EXISTS clause was inverted from source_block_id=$1 to target_block_id=$1.
// Returns true if the block was promoted.
func PromoteToCanonical(ctx context.Context, pool *pgxpool.Pool, blockID string) (bool, error) {
	tag, err := pool.Exec(ctx,
		`UPDATE context_blocks SET lifecycle_state = 'canonical'
		WHERE id = $1
		  AND NOT is_archived
		  AND quality_score >= 0.8
		  AND lifecycle_state = 'knowledge'
		  AND NOT EXISTS (
			SELECT 1 FROM context_dream_links
			WHERE target_block_id = $1 AND relationship = 'supersedes'
		  )
		  AND EXISTS (
			SELECT 1 FROM context_dream_links
			WHERE source_block_id = $1 AND relationship = 'supersedes'
		  )`,
		blockID,
	)
	if err != nil {
		return false, fmt.Errorf("dream: promote: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// windowClosed reports whether a scope window is bound but empty: non-nil and
// zero-length. That is what store.IntersectWindow returns for a tenant whose
// owned set shares no scope with read_scopes, and it means "this tenant may
// read nothing" — the opposite of nil, the documented unbounded legacy pass.
// RunDreamCycle, PickBlock, Stats, QueueDepth, ComputeBackoffStats and
// RestampBackoff check it first and return their zero result (no pick, zero
// counts, zero restamped rows) without a query, so an empty window can never
// fall through to an unfiltered statement.
func windowClosed(scopes []string) bool {
	return scopes != nil && len(scopes) == 0
}

// dreamEligibleWhere is THE single dream-eligibility predicate (WF T8,
// design/01 §7-T8): PickBlock, Stats, QueueDepth and ComputeBackoffStats
// consume this one fragment instead of the former five NOT-is_meta mirrors.
// typesParam binds the DreamLinkableTypes allowlist (dream.linkable=true
// types; the system-meta seed carries linkable=false — the generalization of
// the retired is_meta column, whose Post-Reset-Audit 2026-04-20 showed meta
// blocks cause 85% of NO_REL noise without valid relationships). typesParam
// is a code-owned bind placeholder at every call site, never user input.
// Embedding/cooldown/checked/scope conjuncts stay call-site-specific.
func dreamEligibleWhere(typesParam string) string {
	// 'synthesis' (daily reports, synthesize_report.go) dreams since 2026-07-14:
	// the ego graph renders context_dream_links only, so synthesis blocks were
	// edge-less islands (66 reports, zero out-edges). Their type audit-trail is
	// dream.linkable=true; the lifecycle conjunct was the sole blocker.
	// 'snapshot' stays excluded — superseded content must not grow new edges.
	return `NOT is_archived
		  AND lifecycle_state IN ('knowledge', 'canonical', 'synthesis')
		  AND type_name = ANY(` + typesParam + `::text[])`
}

// PickBlock selects the next block for Dream processing.
// Priority: unchecked blocks first, then oldest-checked with expired cooldown.
// linkable is the DreamLinkableTypes allowlist of the cycle's policy snapshot
// (WF T8) — an empty list is legitimate policy ("no type dreams") and yields
// no pick, fail-closed.
//
// Atomic claim-with-TTL (Welle-49, parallelism-bug-fix): a plain
// pool.QueryRow(... FOR UPDATE SKIP LOCKED) releases the row lock as soon as
// the statement returns, so a multi-second RunDreamCycle that followed had no
// protection from a sibling worker picking the same block. Fix: UPDATE … FROM
// subquery sets a transient cooldown atomically with the pick, so other
// workers see the cooldown active and SKIP. On successful cycle completion the
// caller overrides with the real outcome cooldown (CooldownActiveDays /
// CooldownInertDays). On crash the claim expires and the block re-enters the
// queue.
//
// claim is how long that TTL runs, rounded up to whole seconds. It MUST cover
// the caller's whole cycle — a claim shorter than the cycle expires while the
// worker still holds the block, and any sibling worker (dream.parallelism, up
// to 16) then legitimately re-picks it, re-runs the whole LLM pipeline on it,
// and both cycles write links/quality-score/cooldown for the same block
// version. RunDreamCycle sizes it with PickClaimTTL; see there for why a bare
// CooldownTransientMinutes cannot be the answer once the cycle deadline is an
// operator-settable knob.
// scopes (WF T12) is the iterating tenant's ENTITLEMENT-CLAMPED read window
// (read_scopes ∩ owned) — the pick is bound to `scope = ANY(scopes)` so a
// tenant's DreamLinkableTypes allowlist is applied ONLY to that tenant's blocks.
// Without it the just-iterated tenant's policy would decide FOREIGN tenants'
// blocks (design/01 §7-T12/§9.6: A's dream.linkable=false for type X would
// wrongly skip B's X-blocks in A's cycle). nil scopes adds NO conjunct — the
// tenant-less single pass (backgroundTenants fail-safe {_global, nil}, or a
// caller passing nil) stays byte-identical to the pre-T12 unrestricted pick.
// A non-nil EMPTY scopes is a bound tenant whose clamp intersected away every
// scope: it picks nothing and touches no row (fail-closed, windowClosed) —
// it must never widen to the unrestricted pick.
func PickBlock(ctx context.Context, pool *pgxpool.Pool, linkable []string, scopes []string, claim time.Duration) (*BlockInfo, error) {
	if windowClosed(scopes) {
		return nil, nil
	}
	var block BlockInfo
	scopeConjunct := ""
	// Whole seconds, rounded UP: the claim must never come out shorter than
	// the cycle it protects. The unit moved from minutes to seconds with the
	// claim itself — a cycle deadline is a seconds-grained knob.
	args := []any{int(math.Ceil(claim.Seconds())), linkable}
	if len(scopes) > 0 {
		scopeConjunct = pickScopeConjunct
		args = append(args, scopes)
	}
	err := pool.QueryRow(ctx, pickBlockSQL(scopeConjunct), args...).Scan(&block.ID, &block.Title, &block.Category, &block.Content, &block.Scope, &block.Sensitivity, &block.QualityScore, &block.UpdatedAt, &block.CreatedAt, &block.DreamKeywords, &block.TemporalDue)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pick block: %w", err)
	}
	return &block, nil
}

// pickScopeConjunct binds PickBlock's pick to the scopes $3.
const pickScopeConjunct = "\n\t\t\t  AND scope = ANY($3::text[])"

// pickBlockSQL is PickBlock's statement, with scopeConjunct ("" or
// pickScopeConjunct) in the pick's WHERE. RETURNING answers, for the row it
// claimed, whether the temporal review is due (store.TemporalReviewDueCol,
// issue #452): one primary-key read of context_temporal_reviews per pick.
func pickBlockSQL(scopeConjunct string) string {
	return `UPDATE context_blocks
		SET dream_cooldown_until = now() + ($1 * interval '1 second')
		WHERE id = (
			SELECT id FROM context_blocks
			WHERE ` + dreamEligibleWhere("$2") + `
			  AND embedding IS NOT NULL
			  AND (dream_cooldown_until IS NULL OR dream_cooldown_until < now())` + scopeConjunct + `
			ORDER BY dream_checked_at ASC NULLS FIRST, quality_score ASC
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id, title, category, content, scope, sensitivity, quality_score, updated_at, created_at, dream_keywords,
			` + store.TemporalReviewDueCol
}

// BackoffConfig is the Dream re-dream back-off policy (Wave-2, W49c;
// recalibrated W49c-2): the effective re-dream interval grows with a block's
// completed eval count (dream_eval_count), so mature blocks are pulled
// progressively less often while fresh blocks re-dream quickly to catch links
// to newly-inserted related blocks. The curve is in HOURS from a small minimum
// (default 12h) — early dreams are cheap and quality rises fastest then, so
// there is NO grace plateau (grace=0): growth starts at n=0.
//
//	exp:    MinHours * Factor^max(0, n-Grace+off)        [default — 12h→cap by n~10]
//	log:    MinHours * (1 + Factor*ln(1 + max(0,n-Grace+off)))
//	linear: MinHours + Factor*24*max(0, n-Grace+off)
//	off:    CooldownActiveDays / CooldownInertDays (days) [back-off disabled]
//
// n = dream_eval_count BEFORE this increment (so a block dreamed once gets the
// n=1 step, a fresh block n=0). off = InertOffset when the cycle produced NO
// links (inert) — an inert block starts further up the SAME curve instead of
// from a separate base. Result floored at 1h and capped at CapHours. Back-off
// only DELAYS a re-dream, never stops it, so a link missed in a skipped cycle
// is recovered on the next accepted pull (no permanent recall loss). Defaults
// (exp/1.6/min12h/grace0/cap45/inert+7) validated on real pull history
// (.project/bench-session-w49c/backoff_curves.py): ~48% of dream-eval GPU
// saved at lower link-loss than the prior log/3d curve, with fresh blocks
// re-dreaming sub-day.
//
// The policy travels as a parameter from the caller's config snapshot
// (config.DreamBackoff) — F1-W6 deleted the 6 package vars + SetBackoffConfig,
// so a settings flip is live on the next cycle and /api/manage dream-stats
// render the same generation the scheduler runs. Invalid values never reach
// here: config validation V6 resets them to the registry defaults (the old
// SetBackoffConfig ignore-semantics, pulled forward to boot).
type BackoffConfig struct {
	Mode        string  // exp|log|linear|off
	Factor      float64 // growth (exp) / k (log) / slope-per-day (linear)
	Grace       int     // free cycles before growth (0 = grow from n=0)
	MinHours    float64 // floor: cooldown at n=0 (active, hours)
	CapHours    float64 // ceiling (hours)
	InertOffset int     // extra curve steps when a cycle finds no links
}

// effectiveCooldownHours returns the back-off cooldown in HOURS for a block at
// the given pre-increment eval count n. inert applies the inert-offset (no
// links found this cycle). It is the Go mirror of the SQL in SetDreamCooldown
// — keep the two in sync. Used by ComputeBackoffStats and tests.
func (bc BackoffConfig) effectiveCooldownHours(n int, inert bool) float64 {
	if bc.Mode == "off" {
		if inert {
			return float64(CooldownInertDays) * 24
		}
		return float64(CooldownActiveDays) * 24
	}
	x := float64(n - bc.Grace)
	if inert {
		x += float64(bc.InertOffset)
	}
	if x < 0 {
		x = 0
	}
	h := bc.MinHours
	switch bc.Mode {
	case "exp":
		h = bc.MinHours * math.Pow(bc.Factor, x)
	case "log":
		h = bc.MinHours * (1 + bc.Factor*math.Log(1+x))
	case "linear":
		h = bc.MinHours + bc.Factor*24*x
	}
	if h > bc.CapHours {
		h = bc.CapHours
	}
	if h < 1 {
		h = 1
	}
	return h
}

// BackoffStats is the current back-off policy plus the corpus maturity
// distribution: one entry per occupied dream_eval_count level, with the effective
// re-dream cooldown that level now yields (at the active-links base,
// CooldownActiveDays). Lets operators see how far the corpus has cooled off and
// the actual per-level growth of the re-dream interval.
type BackoffStats struct {
	Mode        string         `json:"mode"`           // exp|log|linear|off
	Factor      float64        `json:"factor"`         // growth (exp) / k (log) / slope-per-day (linear)
	Grace       int            `json:"grace"`          // free cycles before growth (0 = grow from n=0)
	MinHours    float64        `json:"min_hours"`      // floor: cooldown at n=0 (active)
	CapHours    float64        `json:"cap_hours"`      // ceiling (hours)
	InertOffset int            `json:"inert_offset"`   // extra curve steps when a cycle finds no links
	MaxEval     int            `json:"max_eval_count"` // highest dream_eval_count in the corpus (growth cut-off)
	Truncated   bool           `json:"truncated"`      // level list capped at maxBackoffLevels
	Levels      []BackoffLevel `json:"levels"`         // per eval-count, ascending up to MaxEval
}

// BackoffLevel is one dream_eval_count value of the maturity distribution.
type BackoffLevel struct {
	EvalCount int     `json:"eval_count"`     // completed eval cycles
	Blocks    int     `json:"blocks"`         // eligible blocks at this exact count
	CooldownH float64 `json:"cooldown_hours"` // effective cooldown this count yields (active, hours)
}

// maxBackoffLevels caps the per-level distribution so a pathologically old corpus
// cannot emit thousands of rows. 100 covers years of back-off growth in practice.
const maxBackoffLevels = 100

// ComputeBackoffStats reports the given back-off policy and a per-eval-count
// maturity distribution: how many eligible blocks sit at each completed-cycle
// count and the effective re-dream cooldown that count yields (active base). One
// row per occupied level, ascending, up to the corpus max (the growth cut-off —
// beyond it no blocks exist), capped at maxBackoffLevels rows. The per-level
// cooldown uses the exact count (not a bucket edge), so the growth is visible and
// the final row shows the true maximum, not a floor. bc comes from the caller's
// request snapshot (ManageHandler dream-stats), so the rendered policy is the
// generation currently in effect, not a boot copy. A non-nil empty scopes
// (windowClosed) reports the policy with no levels and runs no query; nil
// keeps the unchanged query.
func ComputeBackoffStats(ctx context.Context, pool *pgxpool.Pool, scopes, linkable []string, bc BackoffConfig) (*BackoffStats, error) {
	out := &BackoffStats{
		Mode: bc.Mode, Factor: bc.Factor, Grace: bc.Grace, CapHours: bc.CapHours,
		MinHours: bc.MinHours, InertOffset: bc.InertOffset,
		Levels: make([]BackoffLevel, 0, 32),
	}
	if windowClosed(scopes) {
		return out, nil
	}
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(max(dream_eval_count), 0)::int FROM context_blocks
		 WHERE `+dreamEligibleWhere("$2")+`
		   AND embedding IS NOT NULL AND scope = ANY($1::text[])`,
		scopes, linkable).Scan(&out.MaxEval); err != nil {
		return nil, fmt.Errorf("dream: backoff max eval: %w", err)
	}
	rows, err := pool.Query(ctx,
		`SELECT dream_eval_count::int, count(*)::int FROM context_blocks
		 WHERE `+dreamEligibleWhere("$2")+`
		   AND embedding IS NOT NULL AND scope = ANY($1::text[])
		 GROUP BY dream_eval_count ORDER BY dream_eval_count
		 LIMIT $3`,
		scopes, linkable, maxBackoffLevels+1)
	if err != nil {
		return nil, fmt.Errorf("dream: backoff stats: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		if len(out.Levels) >= maxBackoffLevels {
			out.Truncated = true
			break
		}
		var n, blocks int
		if err := rows.Scan(&n, &blocks); err != nil {
			return nil, fmt.Errorf("dream: backoff scan: %w", err)
		}
		out.Levels = append(out.Levels, BackoffLevel{
			EvalCount: n,
			Blocks:    blocks,
			CooldownH: bc.effectiveCooldownHours(n, false),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dream: backoff rows: %w", err)
	}
	return out, nil
}

// RestampBackoff re-evaluates every existing cooldown stamp under the given
// policy: dream_cooldown_until becomes dream_checked_at + curve(dream_eval_count,
// dream_last_inert) — the same CASE as SetDreamCooldown, but WITHOUT the
// count increment and anchored at the stored checked_at instead of now().
// This is the immediacy half of a settings change: the policy itself is hot
// for FUTURE cycles, but stamps written under the old curve would otherwise
// govern the corpus for up to the old cap. Called by the manage action
// dream-backoff-restamp right after a dream.backoff_* save.
//
// Two kinds of stamps are no booking under a policy and are left alone. The
// retry after a transient error lies minutes after the check it was written with:
// a span below an hour, the curve's floor. A worker's claim (PickBlock) ends at
// most claim (PickClaimTTL) from now, whatever dream_checked_at says: the pick
// leaves that at the block's last cycle, days ago for a block that was dreamed
// before, so its span says nothing (issue #536). Restamping a live claim would
// let a sibling worker pick the same block. A booking that falls due within claim
// is left alone with them: the block is due in minutes either way. A claim
// written before dream.cycle_timeout was lowered can end later than claim.
//
// A new stamp landing in the past simply makes the block eligible now; the
// scheduler pulls it on its normal cadence. A stamp that changed since the
// statement read it is left alone: a title or content write cleared it (issue
// #452) and the block stays due, or a worker claimed the block after that. A
// non-nil empty scopes
// (windowClosed) restamps nothing and runs no statement; nil keeps the
// unchanged statement.
func RestampBackoff(ctx context.Context, pool *pgxpool.Pool, scopes, linkable []string, bc BackoffConfig, claim time.Duration) (restamped, skippedTransient int64, err error) {
	if windowClosed(scopes) {
		return 0, 0, nil
	}
	off := bc.InertOffset
	row := pool.QueryRow(ctx,
		`WITH eligible AS (
			SELECT id, dream_cooldown_until, (dream_cooldown_until - dream_checked_at) < interval '1 hour'
			       OR dream_cooldown_until BETWEEN now() AND now() + ($11 * interval '1 second') AS transient
			FROM context_blocks
			WHERE dream_checked_at IS NOT NULL
			  AND dream_cooldown_until IS NOT NULL
			  AND `+dreamEligibleWhere("$2")+`
			  AND scope = ANY($1::text[])
		), upd AS (
			UPDATE context_blocks b SET
				dream_cooldown_until = b.dream_checked_at + GREATEST(1.0, LEAST($6::float8,
					CASE $7::text
						WHEN 'exp'    THEN $3::float8 * power($4::float8, GREATEST(0, b.dream_eval_count - $5 + CASE WHEN b.dream_last_inert THEN $8 ELSE 0 END)::float8)
						WHEN 'log'    THEN $3::float8 * (1 + $4::float8 * ln(1 + GREATEST(0, b.dream_eval_count - $5 + CASE WHEN b.dream_last_inert THEN $8 ELSE 0 END)::float8))
						WHEN 'linear' THEN $3::float8 + $4::float8 * 24.0 * GREATEST(0, b.dream_eval_count - $5 + CASE WHEN b.dream_last_inert THEN $8 ELSE 0 END)::float8
						ELSE (CASE WHEN b.dream_last_inert THEN $9::float8 ELSE $10::float8 END) * 24.0
					END
				)) * interval '1 hour'
			FROM eligible e
			WHERE b.id = e.id AND NOT e.transient AND b.dream_cooldown_until = e.dream_cooldown_until
			RETURNING b.id
		)
		SELECT (SELECT count(*) FROM upd), (SELECT count(*) FROM eligible WHERE transient)`,
		scopes, linkable, bc.MinHours, bc.Factor, bc.Grace, bc.CapHours, bc.Mode,
		off, float64(CooldownInertDays), float64(CooldownActiveDays), int(math.Ceil(claim.Seconds())),
	)
	if err := row.Scan(&restamped, &skippedTransient); err != nil {
		return 0, 0, fmt.Errorf("dream: backoff restamp: %w", err)
	}
	return restamped, skippedTransient, nil
}

// SetDreamCooldown marks a block as dream-checked, increments its completed-cycle
// counter, and sets the back-off cooldown (in hours) derived from the new count.
// inert=true (no links found this cycle) applies the inert offset so the block
// starts further up the curve. The CASE mirrors effectiveCooldownHours exactly.
// x = (dream_eval_count + 1) - grace + (inert ? inertOffset : 0). For transient
// system failures use SetDreamCooldownMinutes instead — that path does NOT
// increment the counter, so the back-off reflects real completed work only.
// bc threads in from RunDreamCycle (cycle-internal callers only — the policy
// values become SQL parameters of this one statement).
//
// The count, the outcome and the cooldown are about the text the cycle picked
// (block's title and content) and are written only while the block holds it
// (issue #452). A write that replaced it meanwhile has cleared the cooldown
// (store.InvalidateEmbeddingTx), so the new text is due at once, or another
// worker has claimed it already, and its claim stays, dream_checked_at included
// (checkedAtSQL).
func SetDreamCooldown(ctx context.Context, pool *pgxpool.Pool, block *BlockInfo, inert bool, bc BackoffConfig) error {
	off := 0
	if inert {
		off = bc.InertOffset
	}
	read := block.textVersion()
	return bookCooldown(ctx, pool, block.ID,
		`UPDATE context_blocks SET
			dream_checked_at = `+checkedAtSQL("content_hash = $11 AND title = $12")+`,
			dream_eval_count = CASE WHEN content_hash = $11 AND title = $12 THEN dream_eval_count + 1 ELSE dream_eval_count END,
			dream_last_inert = CASE WHEN content_hash = $11 AND title = $12 THEN $8::bool ELSE dream_last_inert END,
			dream_cooldown_until = CASE WHEN content_hash = $11 AND title = $12 THEN now() + GREATEST(1.0, LEAST($5::float8,
				CASE $6::text
					WHEN 'exp'    THEN $2::float8 * power($3::float8, GREATEST(0, (dream_eval_count + 1) - $4 + $7)::float8)
					WHEN 'log'    THEN $2::float8 * (1 + $3::float8 * ln(1 + GREATEST(0, (dream_eval_count + 1) - $4 + $7)::float8))
					WHEN 'linear' THEN $2::float8 + $3::float8 * 24.0 * GREATEST(0, (dream_eval_count + 1) - $4 + $7)::float8
					ELSE (CASE WHEN $8::bool THEN $9::float8 ELSE $10::float8 END) * 24.0
				END
			)) * interval '1 hour' ELSE dream_cooldown_until END
		WHERE id = $1
		RETURNING content_hash = $11 AND title = $12`,
		block.ID, bc.MinHours, bc.Factor, bc.Grace, bc.CapHours, bc.Mode,
		off, inert, float64(CooldownInertDays), float64(CooldownActiveDays),
		read.ContentHash, read.Title,
	)
}

// SetDreamCooldownMinutes is the transient-error variant. Blocks retry quickly
// once the underlying system (GPU, Ollama, network) recovers. dream_checked_at
// is set so the block does not jump ahead of the unchecked queue. The cooldown
// is bound to the text the cycle picked, as in SetDreamCooldown.
func SetDreamCooldownMinutes(ctx context.Context, pool *pgxpool.Pool, block *BlockInfo, minutes int) error {
	read := block.textVersion()
	return bookCooldown(ctx, pool, block.ID,
		`UPDATE context_blocks SET
			dream_checked_at = `+checkedAtSQL("content_hash = $3 AND title = $4")+`,
			dream_cooldown_until = CASE WHEN content_hash = $3 AND title = $4 THEN now() + interval '1 minute' * $2 ELSE dream_cooldown_until END
		WHERE id = $1
		RETURNING content_hash = $3 AND title = $4`,
		block.ID, minutes, read.ContentHash, read.Title,
	)
}

// checkedAtSQL is the dream_checked_at a booking writes; same is its condition
// that the block still holds the text the cycle picked. The stamp is no statement
// about the text but the block's place in the pick's order, so it moves for a
// replaced text as well: a block rewritten during each of its cycles would
// otherwise stay the first one picked. Only where another worker has booked the
// new text by now (its cooldown stands) that worker's stamp stays: the restamp
// tells a regular booking from a transient one by the time between the two
// (issue #452).
func checkedAtSQL(same string) string {
	return `CASE WHEN ` + same + ` OR dream_cooldown_until IS NULL THEN now() ELSE dream_checked_at END`
}

// bookCooldown runs one of the two statements above, which answers whether
// the block still held the text the cycle picked. The comparison is a column
// and a CASE, not a condition beside the primary key, so the statement reads
// the one row by its key alone (store.contentVersionCol says why).
func bookCooldown(ctx context.Context, pool *pgxpool.Pool, blockID, sql string, args ...any) error {
	var same bool
	err := pool.QueryRow(ctx, sql, args...).Scan(&same)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the block is gone
	}
	if err != nil {
		return err
	}
	if !same {
		slog.Info("dream: cooldown not booked — the block's title or content changed since the pick", "block_id", blockID)
	}
	return nil
}

// dreamCandidateTypes is the dream keyword search's type allowlist:
// intersect(VisibleTypes, DreamLinkableTypes) — BA15 (design/02 §5.1,
// Vor-Welle V-9). Both lists are read from the SAME cycle snapshot, so the
// result describes one policy generation and never a mix of two. Order follows
// VisibleTypes (sorted at NewSet); the returned slice is freshly allocated and
// owned by the caller.
//
// WHY THE INTERSECTION AND NOT THE DAMPING ARRAYS. BA15 offers both. Damping is
// a ranking multiplier inside ctx_rrf's fusion, never an exclusion: with the
// M146-shaped factor 0.60 a damped type still wins the slot whenever it beats
// the best linkable type by ~42 ranks in an arm (0.60/(60+1) > 1.0/(60+r) holds
// for r >= 42), and at the 1M+ target scale a large derived-block population
// supplies that margin routinely. The hit would then be discarded by the
// type-policy sieve below all the same — the slot is spent either way, which is
// precisely the BA15 defect. The intersection removes the class of hits the
// loop can NEVER use, so the whole MaxCandidatesPerKeyword budget goes to
// blocks that can become link targets, and it puts the candidate side on the
// same allowlist the pick side already binds (RunDreamCycle → PickBlock). That
// is what "dream.linkable acts on BOTH sides" (§3.3 R1) has to mean once a
// non-linkable type is retrievable at all.
//
// WHAT THIS DELIBERATELY DOES NOT CHANGE: a type that is damped AND linkable —
// today only audit-trail (0.60 since M146) — keeps factor 1.0 in the dream
// candidate search, unchanged from the pre-T5 semantics. Damping it here would
// need a query to evaluate the intent patterns against, and the dream loop has
// none; an empty query would damp audit-trail in every cycle. That is a
// retrieval-policy decision about the dream loop, not part of closing BA15.
//
// The type-policy sieve after the keyword loop stays: it is the fail-closed
// answer for a candidate whose type is unregistered or was deleted between the
// RRF call and the lookup, and it carries the per-candidate sensitivity the
// eval gate folds.
func dreamCandidateTypes(typeSet *blocktype.Set) []string {
	linkable := typeSet.DreamLinkableTypes()
	if len(linkable) == 0 {
		return nil
	}
	admitted := make(map[string]struct{}, len(linkable))
	for _, name := range linkable {
		admitted[name] = struct{}{}
	}
	visible := typeSet.VisibleTypes()
	out := make([]string, 0, len(visible))
	for _, name := range visible {
		if _, ok := admitted[name]; ok {
			out = append(out, name)
		}
	}
	return out
}

// searchByKeywords runs one RRF search per keyword, deduplicates results,
// and returns candidate blocks (excluding the source block and cross-scope
// blocks), each annotated with its floor-adjusted sensitivity for the eval
// gate. The keyword embeds chain over the pool (role dream-embed when
// configured, embed otherwise) at the SOURCE block's sensitivity — the
// keywords derive from its content (design 03 §2.2, call-site #9). One slim
// llmlog row per wire call; cache hits are no egress and log nothing.
//
// The second return value is how many retrieved candidates the aggregate cap
// dropped (see appendCandidates) — 0 on every cycle the cap did not bind. It
// is telemetry, not an error signal: the caller stamps it onto the dream-eval
// llmlog row so a cap that fires is countable in context_llm_log instead of
// silently shortening the eval input.
func searchByKeywords(ctx context.Context, pool *pgxpool.Pool, r *Router, typeSet *blocktype.Set, keywords []string, scopes []string, source *BlockInfo) ([]BlockInfo, int, error) {
	seen := make(map[string]bool)
	seen[source.ID] = true // Exclude source block.
	var candidates []BlockInfo
	capped := 0
	embedFailures := 0

	chain, embedRole, err := r.EmbedChain(source.Sensitivity)
	if err != nil {
		// Trust/gaming-empty chain: no keyword can embed this cycle — the
		// caller applies the transient cooldown (never escalate across the
		// trust border).
		return nil, 0, fmt.Errorf("dream: keyword embed chain: %w", err)
	}

	// WF T5 (design/01 §4.4 #4) / T8: typeSet is the cycle's ONE
	// tenant-resolved policy snapshot (threaded from RunDreamCycle) — NEVER
	// the compiled-in builtin set. nil = wiring bug, fail loudly (an rrf
	// call with an empty allowlist would reject anyway).
	if typeSet == nil {
		return nil, 0, fmt.Errorf("dream: no block-type policy set (registry not wired)")
	}
	candidateTypes := dreamCandidateTypes(typeSet)
	if len(candidateTypes) == 0 {
		// Policy, not a corpus fact: no retrievable type is dream-linkable.
		// Left to the keyword loop this would hand rrf.Search an empty
		// allowlist on every keyword, collect nothing, and let the caller book
		// the source block INERT — a "nothing relates to it" verdict worth up
		// to dream.backoff_cap days of silence, caused by a registry
		// configuration rather than by the block. The transient park the error
		// path takes is the honest booking for that. Unreachable on the seed
		// registry (knowledge is full-pass AND linkable) and unreachable
		// through an empty linkable list alone (PickBlock binds
		// DreamLinkableTypes, so there would be no source block); the case this
		// guards is the tenant overlay that leaves both lists non-empty and
		// their intersection empty.
		return nil, 0, fmt.Errorf("dream: no retrievable dream-linkable type (visible=%d, linkable=%d)",
			len(typeSet.VisibleTypes()), len(typeSet.DreamLinkableTypes()))
	}

	// The call archive (#680 layer 3): the keyword embeds of one source
	// block are one group.
	kwSeries := archiveSeries(ctx)
	for _, kw := range keywords {
		// Embed the keyword for semantic search. Cached by (hash(prefix||kw), model) —
		// Dream keywords repeat heavily across cycles (domain vocabulary, proper nouns).
		eadm := r.EmbedAdmit()
		// A keyword is text the model wrote about the source block: the
		// block's scope and id name and anchor the archive row.
		kwCtx, callID := callarchive.WithSite(kwSeries, "dream-keyword-embed", callarchive.Site{
			Sensitivity: string(source.Sensitivity), Scopes: []string{source.Scope}, BlockIDs: []string{source.ID},
			Inputs: embed.ArchiveInputs{Side: embed.PrefixQuery.Name(), Texts: []string{kw}},
		})
		kwEmbedding, served, attempts, wired, err := embedcache.EmbedChain(
			kwCtx, pool, chain, embedRole, kw, embed.PrefixQuery,
			embedcache.ReportFunc(r.Report), eadm)
		if wired {
			// "" → NULL: dream keyword-embed is background, no caller (T35b).
			// MW11: duration/queue_wait derive from the attempts (§4.4a).
			llm.LogEmbedWire(pool, "dream-keyword-embed", embedRole, source.Sensitivity,
				served, attempts, []string{source.ID}, err, "", eadm.Class, callID)
		} else if err != nil {
			// K9 rejection line (MW11, design/05 §3.2): a never-admitted
			// background acquire persists its futile wait; every other
			// no-wire failure is filtered inside RecordRejection (§4.3).
			llm.RecordRejection(pool, "dream-keyword-embed", err, eadm.Class)
		}
		if err != nil {
			embedFailures++
			slog.Debug("dream: embed keyword failed", "keyword", kw, "error", err)
			// Fail fast if majority of embeddings fail (Ollama likely down).
			if embedFailures > len(keywords)/2 {
				return nil, 0, fmt.Errorf("dream: too many embedding failures (%d/%d)", embedFailures, len(keywords))
			}
			continue
		}

		// RRF search with keyword as query. WF T5 / BA15: the allowlist is the
		// candidate allowlist from the registry snapshot — intersect(visible,
		// dream-linkable), see dreamCandidateTypes — NOT the plain visibility
		// list; damping arrays stay EMPTY, so every type that survives the
		// allowlist ranks at factor 1.0, exactly the pre-T5 audit-trail
		// semantics (user-query pattern-aware damping stays handler-layer only,
		// and there is no user query here to lift a type back out with).
		// v2.0.0 C2 (M048): still no exclude-lists — the allowlist carries the
		// whole type decision. T40b: nil grant set — dream-cycle is an
		// internal, scope-only retrieval pass (no per-tenant grantee identity),
		// so the block-grant OR-arm is a no-op here.
		results, _, err := rrf.Search(ctx, pool, kwEmbedding, kw, kw, scopes, nil, nil, MaxCandidatesPerKeyword, "", "", candidateTypes, nil, nil, nil, nil, nil, rrf.SelectorPolicy{EfSearch: r.EfSearch})
		if err != nil {
			slog.Debug("dream: rrf search failed", "keyword", kw, "error", err)
			continue
		}

		var dropped int
		candidates, dropped = appendCandidates(candidates, seen, results, source.Scope)
		capped += dropped

		// Cap total candidates.
		if len(candidates) >= MaxCandidatesPerKeyword*MaxKeywords {
			break
		}
	}

	// Type-policy candidate sieve + sensitivity annotation in ONE batch query
	// (WF T8, design/01 §4.4 #21): the PK lookup reads type_name instead of
	// the retired is_meta column; a candidate whose type is not dream-linkable
	// — or not registered at all (fail-closed, §5.1) — is sieved out.
	// dream.linkable acts on BOTH sides (§3.3 R1): the system-meta seed keeps
	// the empirical meta-noise exclusion (Post-Reset-Audit 2026-04-20: 85% of
	// NO_REL noise), and any other linkable=false type is now sieved too.
	// The same lookup carries each candidate's stored sensitivity for the
	// eval gate (max-fold in EvaluateRelationships); a candidate missing from
	// the lookup (deleted between RRF and here) keeps the zero value, which
	// acts as credentials downstream (fail-closed).
	if len(candidates) > 0 {
		ids := make([]string, 0, len(candidates))
		for _, c := range candidates {
			ids = append(ids, c.ID)
		}
		type rowInfo struct {
			typeName string
			sens     backends.Sensitivity
		}
		rows, err := pool.Query(ctx,
			`SELECT id::text, type_name, sensitivity, scope FROM context_blocks WHERE id = ANY($1::uuid[])`,
			ids,
		)
		if err == nil {
			info := make(map[string]rowInfo, len(ids))
			for rows.Next() {
				var id, typeName, sens, scope string
				if err := rows.Scan(&id, &typeName, &sens, &scope); err == nil {
					info[id] = rowInfo{typeName: typeName, sens: r.FloorSens(backends.Sensitivity(sens), scope)}
				}
			}
			rows.Close()
			filtered := candidates[:0]
			for _, c := range candidates {
				ri, ok := info[c.ID]
				if ok {
					if p, known := typeSet.Resolve(ri.typeName); !known || !p.Dream.Linkable {
						continue
					}
				}
				c.Sensitivity = ri.sens // zero value on lookup miss = credentials
				filtered = append(filtered, c)
			}
			candidates = filtered
		}
	}

	return candidates, capped, nil
}

// appendCandidates folds one keyword's RRF batch into the running candidate
// set and returns the grown slice plus the number of hits the aggregate cap
// dropped. Pure by construction — no pool, no router, no I/O — so the whole
// cap/dedup/filter policy of the keyword loop is table-testable without a
// database (candidatecap_test.go).
//
// The drop count is the honest one: only results that passed every filter and
// would have been appended are counted, never a duplicate, a cross-scope hit
// or an index block — those were never candidates. It accrues in the batch
// that crosses the cap and in no other: the caller's post-batch break ends the
// keyword loop right after, so nothing further is even retrieved.
//
// The aggregate cap MaxCandidatesPerKeyword*MaxKeywords is enforced BEFORE
// every append, not once per batch. It has to be: nothing clamps the keyword
// list to MaxKeywords (the keyword prompt asks for 5 to 8 concepts,
// keywords.go), so a cycle can run more than MaxKeywords batches, and with a
// post-batch check alone the batch that crosses the cap still appends in full
// — ending the cycle at up to cap+MaxCandidatesPerKeyword-1 candidates (29
// observed in production). MaxCandidatesPerKeyword*MaxKeywords is also the
// candidate count the dream-eval budget tests render as the worst case
// (TestDreamEvalPromptStaysInItsBudget, TestDreamEvalBudgetSizesProse, against
// promptguard.BudgetDreamEval); that worst case is the real one only while
// this guard stands.
//
// seen is mutated: it enters carrying the source block ID and every candidate
// already collected, and leaves carrying the newly appended ones. Skipped
// results — duplicate, cross-scope (V5), index category — cost nothing
// against the cap.
func appendCandidates(candidates []BlockInfo, seen map[string]bool, results []rrf.SearchResult, sourceScope string) ([]BlockInfo, int) {
	dropped := 0
	for _, res := range results {
		if seen[res.ID] {
			continue
		}
		// Same-scope filter (V5).
		if res.Scope != sourceScope {
			continue
		}
		// Exclude index blocks as candidates — structural listings, not content.
		if res.Category == "index" {
			continue
		}
		// The aggregate cap, enforced before the append. Counting instead of
		// breaking leaves the candidate set bit-identical — past the cap the
		// loop body only reads — and buys the drop count.
		if len(candidates) >= MaxCandidatesPerKeyword*MaxKeywords {
			dropped++
			continue
		}
		seen[res.ID] = true
		candidates = append(candidates, BlockInfo{
			ID:        res.ID,
			Title:     res.Title,
			Category:  res.Category,
			Content:   res.Content,
			Scope:     res.Scope,
			UpdatedAt: res.UpdatedAt,
		})
	}
	return candidates, dropped
}

// Stats returns dream processing statistics, filtered by scope. Eligibility
// criteria are the PickBlock predicate itself (dreamEligibleWhere + linkable
// allowlist, WF T8) — Stats never counts a block PickBlock would not pick.
//
// Returned counters:
//   - total:          all eligible blocks
//   - checked:        blocks that have been through at least one Dream cycle
//   - linked:         total links in the graph (scope-filtered)
//   - pendingRecheck: already-checked blocks whose cooldown has expired (ready for re-dream)
//
// A non-nil empty scopes (windowClosed) returns all zeros without a query;
// nil keeps the unchanged query.
func Stats(ctx context.Context, pool *pgxpool.Pool, scopes, linkable []string) (total, checked, linked, pendingRecheck int, err error) {
	if windowClosed(scopes) {
		return 0, 0, 0, 0, nil
	}
	eligible := dreamEligibleWhere("$2")
	err = pool.QueryRow(ctx,
		`SELECT
			(SELECT count(*) FROM context_blocks WHERE `+eligible+` AND embedding IS NOT NULL AND scope = ANY($1::text[]))::int,
			(SELECT count(*) FROM context_blocks WHERE `+eligible+` AND dream_checked_at IS NOT NULL AND scope = ANY($1::text[]))::int,
			(SELECT count(*) FROM context_dream_links WHERE scope = ANY($1::text[]))::int,
			(SELECT count(*) FROM context_blocks
				WHERE `+eligible+`
				  AND embedding IS NOT NULL
				  AND dream_checked_at IS NOT NULL
				  AND (dream_cooldown_until IS NULL OR dream_cooldown_until < now())
				  AND scope = ANY($1::text[]))::int`,
		scopes, linkable,
	).Scan(&total, &checked, &linked, &pendingRecheck)
	return
}

// QueueStats is the actionable Dream backlog plus the incoming-load forecast.
type QueueStats struct {
	PickableNow   int        `json:"pickable_now"`    // eligible + cooldown expired/null — scheduler's next picks
	InCooldown    int        `json:"in_cooldown"`     // eligible but waiting out its cooldown window
	NeverDreamed  int        `json:"never_dreamed"`   // subset of pickable that never completed a cycle
	AwaitingEmbed int        `json:"awaiting_embed"`  // eligible-by-type but embedding still pending
	Incoming1h    int        `json:"incoming_1h"`     // in cooldown now, expiring within the next hour
	Incoming6h    int        `json:"incoming_6h"`     // in cooldown now, expiring within the next 6 hours
	NextPendingAt *time.Time `json:"next_pending_at"` // exact timestamp the next cooldown expires (nil if none)
}

// QueueDepth reports the Dream backlog using the exact eligibility predicate of
// PickBlock, plus a forward-looking forecast: how many cooldowns expire in the
// next hour / 6 hours and the exact timestamp of the next one. The forecast lets
// operators anticipate GPU load instead of only seeing the current backlog.
// A non-nil empty scopes (windowClosed) returns an all-zero QueueStats without
// a query; nil keeps the unchanged query.
//
// The counts are one pass over the reader's eligible rows (queueDepthSQL),
// read in a transaction of their own with queueDepthPlan, planned with the
// reader's scopes on every execution (store.CustomPlanMode): the generic plan
// a pooled connection switched to after five executions of larger readers
// read the table for a reader of a few hundred blocks (37 508 buffers in a
// parallel sequential scan against 43 on idx_blocks_dream_eligible, 900 000
// rows, random_page_cost 1.1) — with plain index scans off it has nothing
// but a scan of the table or a bitmap over scopes it cannot size.
func QueueDepth(ctx context.Context, pool *pgxpool.Pool, scopes, linkable []string) (*QueueStats, error) {
	var q QueueStats
	if windowClosed(scopes) {
		return &q, nil
	}
	err := pgxdb.WriteOpts(ctx, pool, queueDepthTxOptions, pgxdb.At("dream: queue depth"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, queueDepthPlan); err != nil {
			return err
		}
		return tx.QueryRow(ctx, queueDepthSQL, store.CustomPlanMode(pool), scopes, linkable).Scan(
			&q.PickableNow, &q.InCooldown, &q.NeverDreamed, &q.AwaitingEmbed, &q.Incoming1h, &q.Incoming6h, &q.NextPendingAt)
	})
	if err != nil {
		return nil, err
	}
	return &q, nil
}

// queueDepthSQL counts the reader's eligible rows (dreamEligibleWhere, the
// scopes $1, the linkable types $2) in one aggregate pass, a FILTER per
// number (issue #536). Before, a CTE over the eligible rows that seven
// sub-selects read: it is referenced more than once, so PostgreSQL wrote
// every eligible row into a tuplestore and read it seven times (886-1 098 ms
// at 1 000 000 rows on the production image, 309 ms for the same rows in one
// pass). now() is the transaction's, the same instant in every FILTER.
var queueDepthSQL = `SELECT
		count(*) FILTER (WHERE embedding IS NOT NULL AND (dream_cooldown_until IS NULL OR dream_cooldown_until < now()))::int,
		count(*) FILTER (WHERE embedding IS NOT NULL AND dream_cooldown_until >= now())::int,
		count(*) FILTER (WHERE embedding IS NOT NULL AND dream_checked_at IS NULL)::int,
		count(*) FILTER (WHERE embedding IS NULL)::int,
		count(*) FILTER (WHERE embedding IS NOT NULL AND dream_cooldown_until > now() AND dream_cooldown_until <= now() + interval '1 hour')::int,
		count(*) FILTER (WHERE embedding IS NOT NULL AND dream_cooldown_until > now() AND dream_cooldown_until <= now() + interval '6 hours')::int,
		min(dream_cooldown_until) FILTER (WHERE embedding IS NOT NULL AND dream_cooldown_until > now())
	  FROM context_blocks
	 WHERE ` + dreamEligibleWhere("$2") + `
	   AND scope = ANY($1::text[])`

// queueDepthPlan are the planner settings of queueDepthSQL, in its own
// transaction (issue #536). enable_indexscan off: the statement reads every
// eligible row of the reader, and a plain index scan is the one path that
// walks an index over all of them, a heap fetch per row — the custom plan at
// random_page_cost 4 walked idx_blocks_sensitivity, whose predicate (NOT
// is_archived) is the statement's, over every live row of the table (22-32 s
// at 10 000 000 rows); what stays is a bitmap scan of the reader's eligible
// rows (idx_blocks_dream_eligible, migration 194) or of its scopes, or the
// table, each reading a heap page once. jit off: from 4 000 000 rows on every
// execution compiled 250-500 ms of JIT for a statement that only counts.
const queueDepthPlan = "SET LOCAL enable_indexscan = off; SET LOCAL jit = off"

// queueDepthTxOptions: a read-only transaction at READ COMMITTED.
var queueDepthTxOptions = pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly}

// danglingLinkWhere matches, over context_dream_links aliased dl, a link whose
// source or target block is archived (two primary-key probes per link).
const danglingLinkWhere = `(EXISTS (SELECT 1 FROM context_blocks b WHERE b.id = dl.source_block_id AND b.is_archived)
	    OR EXISTS (SELECT 1 FROM context_blocks b WHERE b.id = dl.target_block_id AND b.is_archived))`

// danglingCleanupChunk bounds the link rows one cleanup transaction deletes.
// The transaction holds its scope's supersedes lock exclusively, so every
// supersedes path of that scope (dream batches, archives, moves, resolves,
// declarations) waits for one chunk at most, not for the scope's whole
// backlog. A fixed bound, not a policy: a chunk is a handful of primary-key
// deletes and one reconcile pass.
const danglingCleanupChunk = 1000

// danglingKey is the primary key of one dangling link row.
type danglingKey struct{ source, target string }

// CleanupDanglingLinks removes links whose source or target block is archived.
// Welle 45: extended from target-only to both sides — Audit (2026-05-22)
// uncovered 2 links where both endpoints were archived but never cleaned up.
//
// The cleanup deletes link rows and then locks the targets of its reconcile,
// while a scope move locks a block and its targets and then sweeps the block's
// link rows, and a purge batch locks blocks and then deletes their link rows:
// in one transaction without a lock that orders them, a move of a block an
// archived block still superseded closed a cycle with the cleanup (40P01,
// issue #284). So the dangling rows are first read without a lock, in one
// statement, and then deleted by primary key, per scope of the row and in
// chunks of danglingCleanupChunk, each chunk in a transaction that holds that
// scope's supersedes lock exclusively (store.LockSupersedesScope) and checks
// the row's scope and dangling state again. A row that turns dangling after
// the read is left for the next run, and so is a row whose scope changed in
// between. A scope that fails does not stop the others; the errors are
// returned together.
func CleanupDanglingLinks(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	rows, err := pool.Query(ctx,
		`SELECT dl.scope, dl.source_block_id::text, dl.target_block_id::text
		   FROM context_dream_links dl
		  WHERE `+danglingLinkWhere+`
		  ORDER BY dl.scope`)
	if err != nil {
		return 0, fmt.Errorf("dream: cleanup dangling links: read: %w", err)
	}
	var scopes []string
	keys := make(map[string][]danglingKey)
	for rows.Next() {
		var scope string
		var k danglingKey
		if err := rows.Scan(&scope, &k.source, &k.target); err != nil {
			rows.Close()
			return 0, fmt.Errorf("dream: cleanup dangling links: read: %w", err)
		}
		if _, seen := keys[scope]; !seen {
			scopes = append(scopes, scope)
		}
		keys[scope] = append(keys[scope], k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("dream: cleanup dangling links: read: %w", err)
	}

	removed := 0
	var errs []error
	for _, scope := range scopes {
		for ks := keys[scope]; len(ks) > 0; {
			n := min(len(ks), danglingCleanupChunk)
			got, err := cleanupDanglingChunk(ctx, pool, scope, ks[:n])
			removed += got
			if err != nil {
				errs = append(errs, fmt.Errorf("scope %s: %w", scope, err))
				break
			}
			ks = ks[n:]
		}
	}
	return removed, errors.Join(errs...)
}

// cleanupDanglingChunk deletes the given link rows of one scope that are
// still dangling and still in that scope, under the scope's supersedes lock,
// and reconciles the targets of the deleted supersedes links.
func cleanupDanglingChunk(ctx context.Context, pool *pgxpool.Pool, scope string, keys []danglingKey) (int, error) {
	sources := make([]string, len(keys))
	targets := make([]string, len(keys))
	for i, k := range keys {
		sources[i], targets[i] = k.source, k.target
	}
	removed := 0
	err := pgxdb.Write(ctx, pool, pgxdb.Stages{
		Begin:  "dream: begin dangling-link cleanup",
		Commit: "dream: commit dangling-link cleanup",
	}, func(tx pgx.Tx) error {
		if err := store.LockSupersedesScope(ctx, tx, scope); err != nil {
			return err
		}
		rows, err := tx.Query(ctx,
			`DELETE FROM context_dream_links dl
			  USING unnest($2::uuid[], $3::uuid[]) AS k(source_block_id, target_block_id)
			  WHERE dl.source_block_id = k.source_block_id
			    AND dl.target_block_id = k.target_block_id
			    AND dl.scope = $1
			    AND `+danglingLinkWhere+`
			 RETURNING dl.target_block_id::text, dl.relationship`, scope, sources, targets)
		if err != nil {
			return fmt.Errorf("dream: cleanup dangling links: %w", err)
		}
		defer rows.Close()

		var supersedesTargets []string
		for rows.Next() {
			var targetID, relationship string
			if err := rows.Scan(&targetID, &relationship); err != nil {
				return fmt.Errorf("dream: cleanup dangling link: %w", err)
			}
			removed++
			if relationship == "supersedes" {
				supersedesTargets = append(supersedesTargets, targetID)
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("dream: cleanup dangling links: %w", err)
		}
		rows.Close()
		// One ordered lock pass over the deleted supersedes targets — the
		// same discipline as WriteLinks, so a cleanup cannot deadlock with a
		// concurrent dream batch (store.ReconcileSupersedesTargets).
		_, err = store.ReconcileSupersedesTargets(ctx, tx, supersedesTargets, "")
		return err
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// UpdateQualityScore adjusts a block's quality_score based on its dream link profile.
// Formula: min(1.0, base + inbound_factor + outbound_factor + diversity_bonus).
// Counts only links with raw_confidence >= 0.7 (LLM self-assessment, not weighted).
// Pre-Reset-Audit 2026-04-20: gating on weighted created a Cold-Start-Lock because
// quality_score ≈ 0.5 drove weighted below 0.5 → UpdateQualityScore skipped → scores
// stayed frozen. Gating on raw breaks the loop and lets quality drift upward organically.
// Blocks without qualifying links keep their current score.
func UpdateQualityScore(ctx context.Context, pool *pgxpool.Pool, blockID string) error {
	_, err := pool.Exec(ctx,
		`UPDATE context_blocks SET quality_score = LEAST(1.0,
			0.3
			+ 0.1 * LEAST((SELECT count(*) FROM context_dream_links WHERE target_block_id = $1 AND raw_confidence >= 0.7), 5)
			+ 0.05 * LEAST((SELECT count(*) FROM context_dream_links WHERE source_block_id = $1 AND raw_confidence >= 0.7), 5)
			+ 0.15 * LEAST((SELECT count(DISTINCT relationship) FROM context_dream_links WHERE (source_block_id = $1 OR target_block_id = $1) AND raw_confidence >= 0.7), 4)
		)
		WHERE id = $1
		  AND EXISTS (SELECT 1 FROM context_dream_links WHERE (source_block_id = $1 OR target_block_id = $1) AND raw_confidence >= 0.7)`,
		blockID,
	)
	return err
}

// SupersedesMap returns a map of outdated_block_id → []newer_block_ids that
// supersede it. A block can be superseded by multiple newer blocks, hence
// the slice value.
//
// Welle 46 Convention-Switch (2026-05-22): under the English convention
// "A supersedes B" → A=source=newer, B=target=outdated. The map is keyed by
// the OUTDATED block (target side of the link); the slice values are the
// newer source IDs that are the canonical replacements. Pre-Welle-46 the
// SQL filtered source_block_id and keyed the map by source — the inversion
// is therefore both at the WHERE clause (target_block_id = ANY) and at the
// scan/append (key = targetID, value = sourceID).
//
// Gates on raw_confidence >= 0.7 (LLM self-assessment). weighted is a ranking
// signal, not a gate. Used by the query handler to enrich responses and for
// filterSuperseded (which still treats map[id] = "ids that supersede id").
//
// Issue #197: a PINNED link (declared by a writer on store, or a guess an
// operator confirmed) is in the map whatever its raw_confidence — a pin is a
// statement, not a guess the gate has to filter — and its target is in
// settled when the link settles it (store.SettledSupersedesSQL: pinned, at
// the reconcile's snapshot confidence) and its source is live and in the
// target's scope — the conditions under which the reconcile makes the target
// a snapshot (store.supersedesCandidates).
// A settled block is superseded whether or not its successor is retrieved;
// the query drops it from a dateless answer before the presence rule runs.
//
// Cost: one statement over the given ids (the candidate set of one query,
// bounded by the internal limit, never by the corpus): idx_dream_links_target
// per id, then the primary key of both linked blocks for the matching rows.
func SupersedesMap(ctx context.Context, pool *pgxpool.Pool, blockIDs []string) (map[string][]string, map[string]bool, error) {
	if len(blockIDs) == 0 {
		return nil, nil, nil
	}

	rows, err := pool.Query(ctx, supersedesMapSQL, blockIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("dream: supersedes map: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]string)
	settled := make(map[string]bool)
	for rows.Next() {
		var sourceID, targetID string
		var isSettled bool
		if err := rows.Scan(&sourceID, &targetID, &isSettled); err != nil {
			return nil, nil, fmt.Errorf("dream: scan supersedes: %w", err)
		}
		// Key = outdated target, value = newer source(s) that replace it.
		result[targetID] = append(result[targetID], sourceID)
		if isSettled {
			settled[targetID] = true
		}
	}
	return result, settled, rows.Err()
}

// supersedesMapSQL is SupersedesMap's statement ($1 = the block ids). The
// links it hides a target by are store.SupersedesHidesSQL — the definition
// the guard's LLM verdict reads too (store.SupersededSQL).
var supersedesMapSQL = `SELECT dl.source_block_id::text, dl.target_block_id::text,
	       ` + store.SettledSupersedesSQL + ` AND NOT src.is_archived AND src.scope = tgt.scope
	  FROM context_dream_links dl
	  JOIN context_blocks src ON src.id = dl.source_block_id
	  JOIN context_blocks tgt ON tgt.id = dl.target_block_id
	 WHERE ` + store.SupersedesHidesSQL("dl") + `
	   AND dl.target_block_id = ANY($1::uuid[])`
