package dream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/GottZ/ctx/internal/redact"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/util"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// DreamTimeout is the HTTP timeout for dream LLM calls.
	// Empirically tuned from 5878 successful prod dream-eval calls (2026-04-20..05-28):
	// p50=23s, p90=30s, p99=156s — the entire success distribution lives under 156s,
	// covering cold-start (~130s after Ollama updates) and long 27B prompts. 180s adds
	// a safety margin over p99 while reclaiming the dead overhang: at the old 600s, 43
	// stuck calls burned ~7.2 GPU-hours of pure timeout wait, each blocking the workers=1
	// loop for a full 10 minutes. At 180s a stuck call fails 3.3× faster, costing only
	// ~0.71% of legitimate calls a re-queue (the 42 successes that ran 180-600s).
	DreamTimeout = 180 * time.Second

	// MaxContentLen limits content passed to LLM to reduce prompt injection
	// surface. Candidates get half of it (buildEvalPrompt). Exported since H12:
	// the prompt-budget gate multiplies it against the candidate count and has
	// to be able to SEE it — a cap that only the package can read is a cap the
	// budget cannot be held to.
	MaxContentLen = 800

	// dreamSystemPrompt instructs the LLM how to evaluate block relationships.
	// Session 24 (2026-04-23): V5 prompt — topical-as-fallback default, supersedes hard-tightened,
	// causal liberalised to accept decision→implementation chains. Validated on top-50 hardest
	// benchmark vs double-judge stable gold: 62.3% accuracy (+19.7pp over baseline 42.6%).
	//
	// Session 25 (2026-05-04): V6 (causal anti-pattern clauses) was deployed in 6b37662
	// based on a 30-sample Sub-Agent audit (recall 0.71 vs V5 0.47). Stable-Gold re-bench
	// (commit dc1776c, n=122) showed V6 NET-WORSE: 54.1% vs V5 57.4%. Topical-recall fell
	// from 76% to 63% (Δ-13pp, 7 lost) — V6's REJECT clauses + "when in doubt: topical"
	// caused over-hedging to 'none'. Marginal causal/factual/none gains (+1 each) did not
	// compensate. V6 reverted in commit ce8e8f6 — V5 is production again. V7 prompt iteration
	// must protect topical-recall while improving causal precision.
	//
	// 2026-12-21 (v5.1, issue #605): the supersedes line says "source replaces
	// target", the direction the code enforces since Welle 46
	// (enforceSupersedesDirection, acceptSupersedes: the source is the newer
	// block, the target becomes the snapshot). V5 said the opposite, so an
	// answer that followed it was downgraded to topical. The 62.3% above were
	// measured on the V5 wording.
	dreamSystemPrompt = `Classify relationships between a source block and candidate blocks.

For each candidate, decide which type applies — or skip it.

Default: if a candidate shares meaningful content with source but doesn't clearly fit a stronger type, use "topical".

Types:
- supersedes: source explicitly corrects or replaces a concrete specific fact that target contains. VERY RARE — requires source to be the newer block and to state the authoritative replacement AND the target fact to be concretely wrong/obsolete. Thematic update, newer timestamp, or general progress is NOT supersedes.
- causal: source describes a concrete event, decision, or change whose occurrence enabled target to exist or take its current form. Source must meaningfully predate target. A decision followed by its implementation qualifies. Parallel activity or shared timeline alone does NOT.
- factual: source SPECIFIES a concrete thing (parameter, rule, config, contract, spec) that target directly implements or uses. One-way SPEC→IMPL direction required. Peer-level blocks at the same abstraction are NOT factual — they are topical.
- topical: both blocks treat the same specific topic substantively. This is the common case for genuinely related blocks that aren't in a spec→impl or cause→effect relationship.

Output a JSON array of {target_id, type, confidence}. Empty [] when no candidate relates. Maximum 5 entries.`
)

// promptEval is the identity of the relationship classifier (E04-5). Version
// v5.1 is the body's OWN word: the comment above is a version log (V5 shipped,
// V6 measured net-worse on stable gold, V6 reverted, v5.1 turned the
// supersedes line round), so the row names the generation that log talks
// about.
var promptEval = prompts.Register(
	"dream.dreamSystemPrompt", "v5.1", "github.com/GottZ/ctx/internal/dream")

// DefaultNumPredict is the PACKAGE default for the output cap of the dream
// chat calls that share DreamOptions (link evaluation + recurrence confirm).
// Untyped on purpose: config pins its own default tag against this constant.
//
// 600 (was 400): object-map drift (form 2, qwen3.8-local) emits each link as
// {uuid: {target_id, type, confidence}} instead of the array the prompt asks
// for, and the uuid repeats as both map key AND target_id value. Measured with
// the Qwen3 tokenizer, the object-map form costs about 1.5x the array form:
// five entries are ~420 tokens compact / ~500 pretty-printed, against ~250 /
// ~330 for the array form (~85-100 tokens per object-map entry). 400 therefore
// truncated the pretty variant mid-JSON ("unexpected end of JSON input") and
// the whole evaluation was lost. 600 covers the prompt's "Maximum 5 entries"
// in the worst measured form with ~100 tokens of margin. The DEFAULT is not
// raised further on purpose: on OpenAI-style backends max_tokens is charged
// against the context window, so an over-generous cap gets long prompts
// rejected — which is why dream.num_predict exists as an opt-in per install
// rather than a higher constant for everyone.
//
// PROD 2026-08-22/24 (Nemotron 3.5 Lightning): some models served through
// vLLM/LiteLLM ignore "Maximum 5 entries" and enumerate every candidate
// (~40 tokens per pretty-printed array entry). 600 truncated the JSON with
// 10+ candidates, 1200 with 21-28 candidates ("parse links: unexpected end
// of JSON input"). Set dream.num_predict=1600 (covers ~30 entries) on such
// installs — still far below the 12000 that previously let reasoning tokens
// blow the budget. Backends that obey the 5-entry instruction stay well
// under it (measured 61-315 tokens).
const DefaultNumPredict = 600

// DreamOptions returns Ollama options for dream evaluation on the package
// default cap. DreamOptionsFor is the configured form; this is the no-config
// caller's shorthand (tests, bench axes).
func DreamOptions() llm.Options {
	return DreamOptionsFor(0)
}

// DreamOptionsFor returns the dream evaluation options with numPredict as the
// output cap, falling back to DefaultNumPredict when it is not positive — 0 is
// the documented "package default" sentinel of dream.num_predict, and Validate
// (V18) already rejected a negative value, so this only has to be total.
// Sampling is tuned for qwen3.6:27b non-thinking mode per vendor
// recommendation, validated against the qwen3.5:27b baseline (Session 24).
//
// The scheduler passes cfg.Dream.NumPredict here, per cycle, so the key is hot.
// The cap is a DEFAULT in the same sense dream.temporal_timeout is: per-backend
// tuning belongs in the serving row's model_map params (num_predict /
// max_tokens, merged by applyModelParams in llm/chain.go), which override
// whatever this returns at dispatch.
func DreamOptionsFor(numPredict int) llm.Options {
	opts := llm.Options{
		Temperature: 0.7,
		TopP:        0.8,
		TopK:        20,
		NumPredict:  DefaultNumPredict,
	}
	if numPredict > 0 {
		opts.NumPredict = numPredict
	}
	return opts
}

// Link represents a cross-reference between two blocks.
type Link struct {
	TargetID     string  `json:"target_id"`
	Relationship string  `json:"type"`
	Confidence   float64 `json:"confidence"`
	// Floored marks a link whose confidence was NOT emitted by the model:
	// the parser assigned the built-in write gate of its type as a
	// provisional value (absent confidence, string-map drift form — PR #12).
	// applyLinkFloor sets such links to the configured
	// dream.link_floor_confidence before the gates are read.
	Floored bool `json:"-"`
	// Read is the pair of texts the verdict was given on (issue #452):
	// WriteLinks writes the link only while both blocks hold them. The zero
	// value binds nothing; every link of a dream cycle carries it.
	Read LinkRead `json:"-"`
	// gate is the write gate per type of the path and the row the verdict was
	// given on (WriteGates.generating or .decided). WriteLinks holds the link
	// to it at the type it writes, which can differ from the one the
	// evaluation gated when a category changed in between. nil: the caller
	// gave none (the recurrence confirm gates its verdicts itself).
	gate func(rel string) float64
}

// LinkRead names the source's and the target's text a link's verdict was
// given on.
type LinkRead struct{ Source, Target store.TextVersion }

// bindLinks names, on every link, the texts the evaluation read: the source as
// the cycle picked it, the target as the candidate search returned it. A
// target outside candidates (the answer filter leaves none) stays without a
// text, which no block holds, so WriteLinks drops the link.
func bindLinks(links []Link, source BlockInfo, candidates []BlockInfo) {
	if len(links) == 0 {
		return
	}
	read := make(map[string]store.TextVersion, len(candidates))
	for _, c := range candidates {
		read[c.ID] = c.textVersion()
	}
	src := source.textVersion()
	for i := range links {
		links[i].Read = LinkRead{Source: src, Target: read[links[i].TargetID]}
	}
}

// rewrittenCandidates names the candidates that hold another title or content
// than the cycle read. "No link" is a verdict on the text the model saw as
// well: for such a candidate the cycle has none on the text it holds now, so
// the write keeps its existing link like an unevaluated candidate's instead
// of sweeping it (issue #452). A read that fails names none and is logged:
// the sweep then runs as for unchanged candidates.
func rewrittenCandidates(ctx context.Context, pool *pgxpool.Pool, candidates []BlockInfo) []string {
	read := make(map[string]store.TextVersion, len(candidates))
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i], read[c.ID] = c.ID, c.textVersion()
	}
	var rewritten []string
	var id string
	var holds store.TextVersion
	rows, err := pool.Query(ctx, `SELECT id::text, title, content_hash FROM context_blocks WHERE id = ANY($1::uuid[])`, ids)
	if err == nil {
		_, err = pgx.ForEachRow(rows, []any{&id, &holds.Title, &holds.ContentHash}, func() error {
			if holds != read[id] {
				rewritten = append(rewritten, id)
			}
			return nil
		})
	}
	if err != nil {
		slog.Warn("dream: candidate text lookup failed, their earlier links are swept as usual", "error", err)
		return nil
	}
	return rewritten
}

// ErrOutputCapHit marks an evaluation whose answer was truncated at the
// output cap TWICE — once on the regular attempt and once more on the bounded
// retry at dream.eval_cap_retry_factor times the resolved cap. It is the one
// eval outcome RunDreamCycle does not treat as a transient failure: the block
// is booked as a completed-but-inert eval (back-off advance) instead of being
// re-picked in five minutes, because a prompt that overruns twice the cap will
// overrun it again unchanged. A SINGLE cap hit never carries this sentinel —
// neither with the retry off (the key is a kill switch) nor when the retry
// cannot take effect (a row that pins its output cap) — so nothing escalates on
// a path that has not actually been retried.
var ErrOutputCapHit = errors.New("dream: eval output cap hit")

// evalRequest is everything two attempts at the same evaluation share: the
// built prompt and the derived gate/telemetry inputs. Assembled once so a
// retry re-sends the IDENTICAL prompt — no shrinking, no candidate
// re-planning, so the retry isolates the cap as the single variable.
//
// candidates are the builder's inputs (the call archive keeps them, and the
// builder renders the same prompt from them, its budget pass included);
// prompted are the first of them the prompt shows. Everything that reads the
// answer reads prompted: a candidate the budget left out is one the model
// never saw, so a link to it is no answer (finishGeneratedLinks), the llmlog row
// does not name it (blockIDs), and the write keeps its existing link
// (omitted). archiveIDs name every block the inputs hold.
type evalRequest struct {
	system, user string
	nonce        string
	blockIDs     []string
	archiveIDs   []string
	required     backends.Sensitivity
	source       BlockInfo
	candidates   []BlockInfo
	prompted     []BlockInfo
	capped       int
	budget       promptguard.Report
}

// attemptResult is one wire call's outcome as the retry decision needs it.
//
// capHit is separate from err ON PURPOSE, rather than a sentinel wrapped into
// err by evalAttempt: the very same truncation must surface as a PLAIN parse
// error when it will not be retried (retry off, or a row the retry cannot
// affect) and as ErrOutputCapHit only after the retry was actually spent.
// Only the caller knows which of the two it is, so only the caller wraps.
//
// sentCap is the output cap the attempt was sent (llm.ChatResponse.OutputCap),
// set with capHit; 0 where the row states none that can be read.
type attemptResult struct {
	links   []Link
	served  *backends.Backend
	capHit  bool
	sentCap int
	err     error
}

// EvaluateRelationships asks the LLM to classify relationships between a source block
// and candidate blocks found via keyword search. Returns validated links.
// pool may be nil — if provided, the LLM request/response is logged via llmlog.
// The prompt carries source + ALL candidate contents, so the chain resolves
// at the max over every involved block's sensitivity (design 03 §2.2, dream
// row); a zero-value sensitivity folds to credentials (fail-closed).
func EvaluateRelationships(ctx context.Context, pool *pgxpool.Pool, r *Router, opts llm.Options, source BlockInfo, candidates []BlockInfo) ([]Link, error) {
	links, _, err := evaluateRelationships(ctx, pool, r, opts, source, candidates, 0)
	return links, err
}

// evaluateRelationships is EvaluateRelationships plus the retrieval telemetry
// only the dream cycle can supply: capped is how many retrieved candidates the
// aggregate cap dropped before this set was handed over (searchByKeywords).
// The exported form passes 0 — a caller that assembled its own candidate set
// has no cap of ours to report.
//
// The second return value names the candidates this evaluation did not
// evaluate: the ones the budget pass left out of the prompt (#733). The
// model never saw them and its answer is filtered to the ones it saw, so no
// link in the result says anything about them; the cycle hands them to the
// write (WriteLinks), which keeps their existing links as they are instead
// of sweeping them as stale. The decide path asks every candidate (or fails
// as a whole) and names none.
//
// It owns the cap-hit RETRY POLICY; evalAttempt owns one wire call. At most
// two calls are ever made, each with its own llmlog row (token and cost
// accounting is per wire call — a hidden second call inside one row would
// corrupt both). The policy:
//
//   - anything but a cap hit returns straight through, unchanged;
//   - a cap hit with CapRetryFactor <= 1 returns the PLAIN parse error — the
//     key is a kill switch, and with it off this function behaves exactly as
//     it did before the retry existed;
//   - a cap hit on a row whose cap the scale cannot move ALSO returns the
//     plain parse error: a max_tokens its extra_body pins, or a
//     max_completion_tokens in its extra_body or params, holds on the openai
//     wire (the former on the anthropic one too) whatever Options.NumPredict
//     says (llm.OutputCapFor), so the retry would send the identical cap, hit
//     it again and book the block inert for a row setting. Skipping keeps "no
//     escalation on a retry that cannot work";
//   - otherwise ONE retry at NumPredictScale = CapRetryFactor. The scaling is
//     applied inside the chain walk, on the cap that attempt RESOLVES to
//     (llm.applyModelParams), so a model_map num_predict override is scaled
//     rather than bypassed;
//   - a cap hit on that retry — and only then — returns ErrOutputCapHit,
//     unless the row that answered it was sent no larger cap than the first
//     attempt (a failover): the plain parse error again.
func evaluateRelationships(ctx context.Context, pool *pgxpool.Pool, r *Router, opts llm.Options, source BlockInfo, candidates []BlockInfo, capped int) ([]Link, []string, error) {
	if len(candidates) == 0 {
		return nil, nil, nil
	}

	// Decide mode (dream.decide_mode eval|all): prefill-only pairwise
	// decisions first; the generating path below is the fallback for a chain
	// that lands on a backend without logprobs (llm.IsDecideFallback). Any
	// other error is the same failure class the generating call would have
	// and returns straight through.
	if wantDecide(r, decideStageEval) && decideCapable(r, backends.RoleDream, foldSensitivity(source, candidates)) {
		links, err := evaluateRelationshipsDecide(ctx, pool, r, source, candidates, capped)
		if err == nil || !errors.Is(err, errDecideFallback) {
			return links, nil, err
		}
		slog.Info("dream: decide mode gave no decision for this block — falling back to the generating prompt",
			"block_id", source.ID, "error", err)
	}

	budget := r.promptBudget(backends.RoleDream, foldSensitivity(source, candidates), promptguard.BudgetDreamEval)
	req, err := buildEvalRequest(source, candidates, capped, budget)
	if err != nil {
		return nil, nil, err
	}
	// The call and its cap retry are one group in the call archive (#680).
	ctx = archiveSeries(ctx)

	res := evalAttempt(ctx, pool, r, req, opts, false)
	if !res.capHit {
		return res.links, req.omitted(), res.err
	}

	retryOpts := opts
	retryOpts.NumPredictScale = r.CapRetryFactor
	switch {
	case r.CapRetryFactor <= 1 || opts.NumPredict <= 0:
		// Retry disabled (or an uncapped call site, which cannot be scaled):
		// today's behaviour, plain parse error, transient cooldown.
		return nil, nil, res.err
	case res.sentCap > 0 && llm.OutputCapFor(res.served, backends.RoleDream, retryOpts) <= res.sentCap:
		slog.Warn("dream: output cap hit on a backend row that pins its output cap — retry skipped, it would send the same cap",
			"block_id", source.ID, "backend", backendName(res.served),
			"output_cap", res.sentCap, "factor", r.CapRetryFactor)
		return nil, nil, res.err
	}

	retry := evalAttempt(ctx, pool, r, req, retryOpts, true)
	if retry.capHit {
		if retry.sentCap > 0 && retry.sentCap <= res.sentCap {
			// Another row answered the retry (a failover), at a cap no larger
			// than the one that was hit: no larger cap has been tried.
			return nil, nil, retry.err
		}
		return nil, nil, fmt.Errorf("%w: %w", ErrOutputCapHit, retry.err)
	}
	return retry.links, req.omitted(), retry.err
}

// errEmptyCutAnswer is evalAttempt's parse error for an empty answer cut at
// the output cap.
var errEmptyCutAnswer = errors.New("empty answer cut at the output cap")

// ErrEvalNoRoom marks an evaluation whose prompt the budget (promptBudget
// under promptguard.BudgetDreamEval) cannot hold: the source block alone
// outgrows it, or no candidate fits beside it. No call is made. At the
// pipeline's ceiling a block of the store cannot get here: its title is cut to
// promptTitleRunes, its category column holds 100 characters and its content
// is cut to MaxContentLen, so the source part stays near 10 000 runes and the
// first candidate fits beside it. Dream rows none of whose windows holds that
// part can get a block here (#745).
// RunDreamCycle books it like a second cap hit (evalEndsInert), unless the
// windows are the reason (ErrEvalNoWindow), not as a
// transient failure: the same prompt has no more room five minutes later.
var ErrEvalNoRoom = errors.New("dream: the eval prompt does not fit its budget")

// ErrEvalNoWindow is ErrEvalNoRoom where the windows of the dream rows are the
// bound and not the block: the pipeline's ceiling holds the source block and a
// candidate (#745). RunDreamCycle lets the block wait one base step of the
// back-off curve without counting an evaluation (bookEvalWithoutAnswer).
var ErrEvalNoWindow = fmt.Errorf("%w: no window of its rows holds it", ErrEvalNoRoom)

// foldSensitivity is the chain sensitivity of a source-plus-candidates call
// (max over all, zero folds to credentials) — the same fold buildEvalRequest
// computes, exposed for the decide capability probe.
func foldSensitivity(source BlockInfo, candidates []BlockInfo) backends.Sensitivity {
	parts := make([]backends.Sensitivity, 0, 1+len(candidates))
	parts = append(parts, source.Sensitivity)
	for _, c := range candidates {
		parts = append(parts, c.Sensitivity)
	}
	return backends.MaxSensitivity(parts...)
}

// buildEvalRequest assembles the per-evaluation invariants: the guarded
// prompt, the block-id list for the llmlog row, the folded sensitivity the
// chain resolves at (max over source + every candidate — a zero value folds to
// credentials, fail-closed) and the candidate-id set the answer is filtered
// against.
//
// The budget pass (evalPrompt) decides which candidates the prompt shows;
// one it leaves out is neither in the answer filter nor on the llmlog row,
// and is counted (metadata.promptguard_dropped, a WARN line). The fold stays
// over every candidate: the call archive keeps them all as the builder's
// inputs, and a chain at least as strict as before costs nothing a prompt
// without them could save. ErrEvalNoRoom when the prompt shows no candidate.
// budget is the call's (promptBudget).
func buildEvalRequest(source BlockInfo, candidates []BlockInfo, capped, budget int) (*evalRequest, error) {
	nonce := promptguard.NewNonce()
	system, user, shown, rep := evalPrompt(nonce, source, candidates, budget)
	if rep.Err != nil || shown == 0 {
		noRoom := ErrEvalNoRoom
		if budget < promptguard.BudgetDreamEval {
			if _, _, atCeiling, _ := evalPrompt(nonce, source, candidates, promptguard.BudgetDreamEval); atCeiling > 0 {
				noRoom = ErrEvalNoWindow
			}
		}
		err := fmt.Errorf("%w (%d runes): the source block and %d candidates leave no candidate in the prompt",
			noRoom, budget, len(candidates))
		if rep.Err != nil {
			err = fmt.Errorf("%w (%d runes): the source block alone outgrows it: %w",
				noRoom, budget, rep.Err)
		}
		slog.Warn("dream: eval prompt over its budget, no call",
			"block_id", source.ID, "candidates", len(candidates), "dropped", rep.Dropped,
			"budget", budget, "error", err)
		return nil, err
	}
	if rep.Cut() {
		slog.Warn("dream: eval prompt cut to its budget",
			"block_id", source.ID, "candidates", len(candidates), "shown", shown,
			"truncated", rep.Truncated, "dropped", rep.Dropped, "budget", budget)
	}
	prompted := candidates[:shown]
	blockIDs := make([]string, 0, 1+len(prompted))
	blockIDs = append(blockIDs, source.ID)
	archiveIDs := make([]string, 0, 1+len(candidates))
	archiveIDs = append(archiveIDs, source.ID)
	for i, c := range candidates {
		archiveIDs = append(archiveIDs, c.ID)
		if i < shown {
			blockIDs = append(blockIDs, c.ID)
		}
	}
	return &evalRequest{
		system: system, user: user, nonce: nonce,
		blockIDs:   blockIDs,
		archiveIDs: archiveIDs,
		required:   foldSensitivity(source, candidates),
		source:     source,
		candidates: candidates,
		prompted:   prompted,
		capped:     capped,
		budget:     rep,
	}, nil
}

// omitted names the candidates the budget pass left out of the prompt, in
// candidate order: the ones past the prompted prefix.
func (req *evalRequest) omitted() []string {
	if len(req.prompted) == len(req.candidates) {
		return nil
	}
	ids := make([]string, 0, len(req.candidates)-len(req.prompted))
	for _, c := range req.candidates[len(req.prompted):] {
		ids = append(ids, c.ID)
	}
	return ids
}

// evalAttempt performs ONE link-evaluation wire call and turns its answer into
// validated links. It owns its own llmlog entry and deferred Record, so the
// retry above produces a SECOND row rather than overwriting the first: one row
// per wire call is what makes token counts, durations and costs add up, and
// the retry row is identifiable by metadata.cap_retry.
//
// retry only marks the row; the widened cap travels in opts.NumPredictScale.
func evalAttempt(ctx context.Context, pool *pgxpool.Pool, r *Router, req *evalRequest, opts llm.Options, retry bool) attemptResult {
	// Log entry mutated through the function; deferred Record (closure deref at
	// trigger time) captures final state including parse errors that surface
	// after the LLM call. Reached only past the caller's empty-candidates
	// early-return, so no zero-duration no-op rows pollute the log.
	entry := newDreamEntry("dream-eval", req.system, req.user, req.blockIDs, promptEval)
	// Stamped BEFORE the call, not next to links_capped after it: the cap
	// fired during retrieval, so the count belongs on the row even when the
	// eval times out or the answer fails to parse — those are exactly the
	// cycles where a shortened candidate set is worth seeing. On BOTH attempt
	// rows: the retry evaluates the same shortened set.
	noteCandidatesCapped(entry, req.capped)
	// What the budget pass cut or left out, on both attempt rows like the
	// cap above: the retry sends the same prompt.
	llm.StampBudget(entry, req.budget)
	if retry {
		if entry.Metadata == nil {
			entry.Metadata = map[string]any{}
		}
		entry.Metadata["cap_retry"] = true
	}
	defer func() { llmlog.Record(pool, entry.Slimmed(r.Devmode)) }()
	if callarchive.Enabled() { // the inputs' copy only while the archive records
		ctx = archiveCall(ctx, "dream-eval", promptEval, evalInputsOf(req.source, req.candidates, req.budget.Budget),
			req.nonce, evalScopes(req.source, req.candidates), req.archiveIDs, req.required, entry)
	}

	start := time.Now()
	resp, served, attempts, err := r.chat(ctx, backends.RoleDream, req.required,
		req.system, req.user, asCaller(opts, "dream-eval"), DreamTimeout)
	entry.Duration = time.Since(start)
	entry.Err = err
	r.applyChainTelemetry(entry, backends.RoleDream, req.required, served, resp, attempts, err)

	if resp != nil {
		entry.ResponseContent = resp.Message.Content
		entry.CompletionTokens = resp.EvalCount
		entry.PromptTokens = resp.PromptTokens
		// The provider's own stop reason, raw (issue #26). Recorded on
		// SUCCESS too: "which backends actually report one" is only
		// answerable from the rows where nothing went wrong.
		if resp.FinishReason != "" {
			if entry.Metadata == nil {
				entry.Metadata = map[string]any{}
			}
			entry.Metadata["finish_reason"] = resp.FinishReason
		}
	}

	if err != nil {
		return attemptResult{served: served, err: fmt.Errorf("dream: evaluate: %w", err)}
	}

	links, format, err := parseLinks(resp.Message.Content)
	if err == nil && strings.TrimSpace(resp.Message.Content) == "" && capHit(entry, resp) {
		// An empty answer cut at the output cap is no "no candidate relates"
		// verdict, on any row: a call that thinks (a row's thinking.callers)
		// ran out in its trace, which never becomes the content, and a call
		// at the row's default that spent the cap on white space said nothing
		// either. It takes the parse error's path, so the bounded cap retry
		// runs.
		err = errEmptyCutAnswer
	}
	if format != "" {
		if entry.Metadata == nil {
			entry.Metadata = map[string]any{}
		}
		entry.Metadata["parse_format"] = format
	}
	if err != nil {
		entry.Err = fmt.Errorf("parse: %w", err)
		hit := capHit(entry, resp)
		if hit {
			slog.Warn("dream: response hit the output cap — truncated JSON",
				"output_cap", resp.OutputCap, "completion_tokens", resp.EvalCount,
				"finish_reason", resp.FinishReason, "cap_retry", retry,
				"error", err, "raw", resp.Message.Content)
		} else {
			slog.Warn("dream: failed to parse LLM response", "error", err, "raw", resp.Message.Content)
		}
		return attemptResult{served: served, capHit: hit, sentCap: resp.OutputCap, err: fmt.Errorf("dream: parse links: %w", err)}
	}
	// Zero-link verdicts are a real answer ("no candidate relates"), not a
	// failure, and until now they were indistinguishable in context_llm_log
	// from a run that never got that far — parse_format only says HOW the
	// answer was shaped, never how much it carried. One int makes them
	// countable without a new format token.
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	entry.Metadata["links_parsed"] = len(links)

	// The post-parse steps, at the gates of the row that answered: the
	// confidence of a type-only link, the supersedes direction (Welle 46: an
	// inverted link becomes topical), the answer filter with the gates, the cap.
	kept, n := finishGeneratedLinks(req.source, req.prompted, links, r.linkFloor(), r.writeGates().forRow(served))
	if n.downgraded > 0 {
		entry.Metadata["supersedes_direction_downgraded"] = n.downgraded
	}
	if noteDroppedInvalid(entry, len(links), n.valid) && n.valid == 0 {
		// Every link the model named was rejected. The function still returns
		// a zero-link success, which the cycle books as "nothing to link" and
		// answers with the multi-day inert back-off — so this line is the only
		// place the loss is visible while it happens.
		slog.Warn("dream: every parsed link dropped by the candidate filter",
			"block_id", req.source.ID, "links_parsed", len(links), "parse_format", format)
	}
	if n.capped > 0 {
		entry.Metadata["links_capped"] = n.capped
	}

	return attemptResult{links: kept, served: served}
}

// backendName is the log-safe name of the row that answered; served is nil on
// paths that never reached a backend.
func backendName(b *backends.Backend) string {
	if b == nil {
		return ""
	}
	return b.Name
}

// noteCandidatesCapped stamps the aggregate candidate cap's drop count onto a
// dream-eval entry, mirroring how links_capped records the MaxLinksPerCycle
// cap. Nothing is written when the cap did not bind — a metadata key that
// appears on every row cannot be counted, and 0 is the overwhelming majority.
//
// Split out for the same reason capHit is: the llmlog entry lives inside
// evaluateRelationships and never leaves it, so the stamp is only reachable
// for a unit test as its own function.
func noteCandidatesCapped(entry *llmlog.Entry, capped int) {
	if entry == nil || capped <= 0 {
		return
	}
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	entry.Metadata["candidates_capped"] = capped
}

// noteDroppedInvalid stamps how many parsed links filterValidCandidates
// rejected — non-UUID targets, ids outside the candidate set (hallucinations),
// unknown relationship types, out-of-range or below-floor confidences — and
// reports whether it wrote anything. Nothing is written when nothing dropped,
// for the reason noteCandidatesCapped states: a key present on every row
// cannot be counted, and 0 is the common case.
//
// The count is directly comparable to links_parsed because the two stages
// between them preserve it — applyLinkFloor rewrites confidences in place and
// enforceSupersedesDirection downgrades a relationship rather than dropping
// the link, so both return exactly what they were given. A row reading
// "links_parsed n, links_dropped_invalid n" is therefore the signature of the
// silent zero-link cycle: the model answered, nothing survived, and the block
// went into the inert back-off anyway.
//
// Observability only: the caller still returns (valid, nil) in that case, and
// the block is booked as after an empty answer, with commentary behind the
// JSON or without (issue #619). The transient cooldown was the alternative.
// Against it: the transient path has no attempt counter, so a model that
// repeats its answer would have the block evaluated every five minutes for
// good. And the answers are verdicts, no failures: 287 of the 293 links of the
// recorded answers that lost every link stood below their gate, 6 named no
// UUID (#603). On the reference instance 84 of 11 478 generated answers lost
// every link (2026-08-19 to 2026-12-22); the next eval of such a block, eight
// days later at the median, kept a link in 62 % of them, against 74 % after an
// answer that named none — nothing that sets these blocks apart. A model that
// keeps answering with ids the prompt did not show would be the case for the
// other booking; links_dropped_invalid = links_parsed on many of its rows is
// the sign.
//
// Split out for the reachability reason capHit documents: the llmlog entry
// is function-local, so the stamp is only testable as its own function.
func noteDroppedInvalid(entry *llmlog.Entry, parsed, valid int) bool {
	dropped := parsed - valid
	if entry == nil || dropped <= 0 {
		return false
	}
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	entry.Metadata["links_dropped_invalid"] = dropped
	return true
}

// capHit decides whether a parse failure is really an output-cap truncation,
// stamps the verdict onto the entry (cap_hit plus cap_hit_source, so the two
// signals stay distinguishable in the log) and reports it. Returns false and
// touches nothing for every other parse failure.
//
// Two signals, in strict precedence:
//
//  1. The PROVIDER's own stop reason. Since issue #26 the non-streaming path
//     decodes done_reason (Ollama) / choices[0].finish_reason (OpenAI), and
//     "length" is the cap hit stated outright. EqualFold because the value is
//     deliberately not normalised on the way in.
//  2. The token HEURISTIC, and ONLY where the provider reported nothing at
//     all: generation stopping at the budget while the JSON does not parse is
//     the cap hit. >= rather than ==, because some backends count the stop
//     token in. This half stays because plenty of OpenAI-compatible servers
//     report no stop reason — it is the floor, not the primary signal, and
//     cap_hit_source says which of the two spoke so an operator can see when
//     it becomes retirable.
//
// The heuristic is gated on an EMPTY stop reason rather than merely ranked
// below it: a provider that says "stop" has answered the question, and letting
// the token count overrule that would book a malformed answer of the cap's
// length as a cut.
//
// The cap it compares against is the one THIS attempt was sent
// (ChatResponse.OutputCap, issue #631): the serving row's params and pins and
// the retry's scale are in it. Against the caller's cap a row's lower one was
// never reached, so its cut answers skipped the retry, a row's higher one made
// a cut of an answer that merely ran past the caller's, and on the retry an
// answer between the base and the scaled cap would book the block inert for
// an ordinary parse failure.
//
// OutputCap 0 means no cap the request states as a number — nothing for the
// heuristic to compare against. A stated "length" is honoured even then; the
// provider knows its own cap.
func capHit(entry *llmlog.Entry, resp *llm.ChatResponse) bool {
	if entry == nil || resp == nil {
		return false
	}
	var source string
	switch {
	case strings.EqualFold(resp.FinishReason, "length"):
		source = "finish_reason"
	case resp.FinishReason == "" && resp.OutputCap > 0 && resp.EvalCount >= resp.OutputCap:
		source = "tokens"
	default:
		return false
	}
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	entry.Metadata["cap_hit"] = true
	entry.Metadata["cap_hit_source"] = source
	return true
}

// buildEvalPrompt constructs the user prompt for relationship evaluation and
// the system prompt that belongs to it.
//
// ONE source and N candidates whose boundaries CARRY MEANING: the model answers
// with a target_id, so a block it cannot delimit is a link it can misattribute.
// That is the nonce case (design 04 §4.3) — one per build, binding every wrap
// and the rule that names it in the system prompt.
//
// The two metadata positions are guarded differently because they break
// differently (§2.3-c). Category is the carrier in both: a free string whose
// only constraint is len<=100, no format CHECK, foreign-written by definition.
//   - candidate side: the value sits in a double-quoted ATTRIBUTE and used to
//     reach it unescaped — a quote closed the element and opened a forged one.
//   - source side: the value sits on a LINE-BASED key:value line, where a bare
//     newline forges the next line without needing a single "<". XML escaping
//     provably does not cover this one, which is why both positions run through
//     promptguard.GuardLine (ClampLine AND escape), not through the escape alone.
//
// The ids stay raw: they are DB uuids, not foreign text, and the answer path
// re-checks them against the candidate set anyway (filterValidCandidates) —
// the guard reduces the surface, that filter is the defence.
//
// It renders at the pipeline's ceiling: the prompt of a call whose rows hold
// it (buildEvalPromptWith takes the budget).
func buildEvalPrompt(source BlockInfo, candidates []BlockInfo) (system, user string) {
	return buildEvalPromptWith(promptguard.NewNonce(), source, candidates, promptguard.BudgetDreamEval)
}

// buildEvalPromptWith is buildEvalPrompt with the nonce and the budget handed
// in: a pure function of its arguments, which the call archive keeps as the
// call's inputs (#680). Its budget pass is part of it (evalPrompt): the same
// inputs render the same prompt.
func buildEvalPromptWith(nonce string, source BlockInfo, candidates []BlockInfo, budget int) (system, user string) {
	system, user, _, _ = evalPrompt(nonce, source, candidates, budget)
	return system, user
}

// evalPrompt is buildEvalPromptWith with the verdict of its budget pass: how
// many candidates the prompt shows (the first shown of candidates) and what
// the pass cut or left out.
//
// THE BUDGET MEASURES THE PROMPT AS IT IS SENT (#733). The system prompt
// with its rule, the source block and the frame of the candidate list are
// fixed; each candidate counts as its element as rendered (renderEvalCandidate:
// the header line with the guarded title and category, the content through
// GuardText in its nonce block), and the whole is held to budget
// (promptguard.BudgetDreamEval, or what the largest window of the call's
// rows holds below it, promptBudget) by promptguard.Fit, from the last
// candidate. The budget used to be a static product of the raw content cap and the
// candidate count; the prompt carries the content through GuardText (six
// runes for a quote) and titles nobody counted: 25 candidates at the caps
// rendered 17 628 runes of prose with one-rune titles and 165 206 of quotes
// with titles at the write path's caps. A source block the budget cannot hold
// beside the system prompt is promptguard.ErrRuleOverBudget (no candidate
// shown).
//
// A cut the budget gives a candidate ends in the truncation marker; the cut
// at MaxContentLen/2 still shows none (truncate).
func evalPrompt(nonce string, source BlockInfo, candidates []BlockInfo, budget int) (system, user string, shown int, rep promptguard.Report) {
	system = dreamSystemPrompt + "\n\n" + promptguard.Rule(nonce)
	var b strings.Builder
	b.WriteString("<source>\n")
	fmt.Fprintf(&b, "ID: %s\nTitle: %s\nCategory: %s\nUpdated: %s\n",
		source.ID, promptguard.GuardLine(promptTitle(source.Title)), promptguard.GuardLine(source.Category),
		source.UpdatedAt.Format("2006-01-02"))
	b.WriteString(promptguard.Wrap(nonce, "source",
		promptguard.GuardText(truncate(source.Content, MaxContentLen))))
	b.WriteString("\n</source>\n\n<candidates>\n")
	head := b.String()
	const tail = "</candidates>"

	items := make([]promptguard.Item, len(candidates))
	for i, c := range candidates {
		items[i] = promptguard.Item{
			Ref:    c.ID,
			Shown:  truncate(c.Content, MaxContentLen/2),
			Render: func(content string) string { return renderEvalCandidate(nonce, c, content) },
			Marker: redact.Truncated,
			Floor:  promptguard.MinCutRunes - utf8.RuneCountInString(redact.Truncated),
		}
	}
	fixed := utf8.RuneCountInString(system) + utf8.RuneCountInString(head) + utf8.RuneCountInString(tail)
	fitted, rep := promptguard.Fit(fixed, items, budget)
	if rep.Err != nil {
		return system, head + tail, 0, rep
	}
	for i, f := range fitted {
		if f.Dropped {
			break // the kept candidates are a prefix (promptguard.Fit)
		}
		b.WriteString(items[i].Render(f.Text))
		shown++
	}
	b.WriteString(tail)
	return system, b.String(), shown, rep
}

// renderEvalCandidate is the one rendering of candidate c of the eval prompt
// with the given content: what the prompt carries and what its budget
// measures.
func renderEvalCandidate(nonce string, c BlockInfo, content string) string {
	return fmt.Sprintf("<block id=\"%s\" title=\"%s\" category=\"%s\" updated=\"%s\">\n",
		c.ID, promptguard.GuardLine(promptTitle(c.Title)), promptguard.GuardLine(c.Category), c.UpdatedAt.Format("2006-01-02")) +
		promptguard.Wrap(nonce, "candidate", promptguard.GuardText(content)) +
		"\n</block>\n"
}

// promptTitleRunes is the most runes of a block title a dream prompt shows:
// the 500 bytes the write handlers accept (handler/ingest.go maxTitleLen,
// context_store.go, blob), so no title written through the API is cut, and
// no title in the live store is (the longest is 296 characters, 19.12.2026).
// context_blocks.title is TEXT: a title written past the API would grow a
// prompt without a pass of its own past the ceiling its gate holds it to
// (#733), and push the fixed part of a prompt with a pass past its budget.
const promptTitleRunes = 500

// promptTitle is a block title as a dream prompt shows it: at most
// promptTitleRunes runes, the cut marked. Before the guard, like every cut.
func promptTitle(s string) string {
	return util.TruncateRunesWithSuffix(s, redact.Truncated, promptTitleRunes)
}

// truncate limits string length to n, cutting at a word boundary when one sits
// in the second half of the budget.
//
// The fallback cut is rune-aware: a byte slice can split a multi-byte rune and
// emit invalid UTF-8 into the prompt (internal/llm/synthesize.go names the same
// defect). Consequence worth knowing: on that path n is a RUNE budget, so
// non-ASCII content may exceed n bytes. The trigger threshold stays byte-based
// and on ASCII the byte image is exactly the pre-guard one.
//
// Shared with the keyword and recurrence builders — the rune boundary lands
// there too.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	head := util.TruncateRunesWithSuffix(s, "", n)
	// A space is single-byte, so cutting at one can never split a rune.
	cut := strings.LastIndex(head, " ")
	if cut < n/2 {
		return head
	}
	return head[:cut]
}
