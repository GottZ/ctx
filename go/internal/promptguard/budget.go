package promptguard

import "errors"

// runesPerTokenNum/runesPerTokenDen express the rune→token ratio as an EXACT
// fraction (9/5 = 1.8 runes per token) so the budget arithmetic stays integer
// and reproducible across platforms.
//
// Measurement basis, not a guess: over context_llm_log rows with
// prompt_tokens > 0 (live instance, 2026-08-02) the chars-per-token MEAN per
// pipeline runs 2.53–3.24, and the MINIMUM over all pipelines is 1.80
// (dream-daily-synthesis / dream-temporal — German prose plus block titles,
// the densest tokenisation in the corpus). The budget deliberately uses the
// MINIMUM, never the mean: a budget computed from the mean over-estimates how
// much text a window holds by ~40-80 % exactly on the pipelines whose text is
// hardest to tokenise, which is the case it must not get wrong.
//
// The same conservatism is what pays for the completion: at the observed means
// a window holds 1.4-1.8x the runes this ratio predicts, so the head-room the
// pessimistic ratio leaves unused covers the generated answer. The generation
// side has its own bounds (Options.NumPredict, the role timeout) — this budget
// governs the PROMPT.
const (
	runesPerTokenNum = 9
	runesPerTokenDen = 5
)

// Rune budgets per foreign-text pipeline (design/04 §4.7). These are the
// pipelineConst half of `budget = min(pipelineConst, tokenBudget(chain))`:
// a ceiling the pipeline accepts regardless of how large a window the chain
// happens to offer, so a 262 144-token provider does not silently turn a
// 15-document judge prompt into a 400-document one. (The guard verdict's is
// the ceiling of its measured form: a long pair, two blocks and never more,
// goes by the window alone, dream.verdictWholeRows; and a pair in that form
// that no window holds waits instead of being cut to one,
// dream.errVerdictNoWindow.) The other half is the
// window of the rows that serve the call: ChainRuneBudget for the synthesis,
// WindowBudget for every other pipeline (#745).
//
// Each value holds the pipeline's prose worst case at ALL its caps AS THE
// PROMPT RENDERS IT: markup, system prompt and question included (#733), and
// every field at its own cap — a title at the 500 bytes the write handlers
// accept, a category at the column's 100 characters, a tag at
// store.MaxTagBytes, a query at the 10 KiB the query handler accepts. Prose
// is measured twice: as text the guard leaves as it is, and at the escape
// density of the live corpus's 90th percentile (1.5 % of a content's first
// 800 characters are one of &<>"', measured 19.12.2026 over 11 833 blocks;
// GuardText renders each as up to six runes). A
// product of raw caps (item cap x item count + rule + question) is no measure
// of it: the guard escapes and neutralises the items, and a quote renders as
// six runes. What a pipeline's text adds beyond prose is cut by its run-time
// pass (Fit, or Assemble over rendered parts) and reported; prose is never
// cut, so a pass that binds says the text was not prose. The arithmetic is
// not documented here in prose — the tests named in
// TestPromptBudgetsCoverPipelineConstants render it, and go red the day a cap
// grows without its budget growing with it.
//
// Tokens at the 9/5 ratio below: 64 000 runes are 35 556 tokens, 36 000 are
// 20 000, 30 000 are 16 667, 20 000 are 11 112, 12 000 are 6 667.
const (
	// BudgetSynthesis is query-synthesize: MaxPromptSources sources at
	// llm.MaxBlockChars with their titles and categories, the caller's
	// question at the query handler's 10 KiB, the W02-4 sentence and the date
	// line. Prose at those caps renders 58 115 runes with a date line of three
	// references, 61 875 at the corpus's escape density
	// (TestSynthesisBudgetSizesProse); the chain's window lowers it further
	// (ChainRuneBudget).
	BudgetSynthesis = 64000
	// BudgetRerankJudge is query-rerank-judge: rrf.RerankMaxDocs documents
	// at rrf.RerankContentLimit with their titles and categories, plus the
	// query at the query handler's 10 KiB. Prose at those caps renders 27 776
	// runes, 29 511 at the corpus's escape density
	// (TestRerankJudgeBudgetSizesProse).
	BudgetRerankJudge = 30000
	// BudgetDreamEval is dream-eval: the source block plus
	// MaxCandidatesPerKeyword x MaxKeywords candidates at half the cap, with
	// their titles and categories, held at run time by promptguard.Fit over
	// the rendered prompt (#733). Prose at all the caps renders 33 206 runes,
	// 34 926 at the corpus's escape density (TestDreamEvalBudgetSizesProse);
	// sized with one-rune titles (17 628, a
	// ceiling of 20 000) the pass left the last candidates of a full cycle
	// out from titles of about 40 runes on. The temporal review holds the
	// same ceiling and cuts no block the store can hold, and the prompts of
	// one pair or one block (link decide, recurrence, keywords) render below
	// it at their input caps (the gates in internal/dream), so their pass cuts
	// only where every row's window is smaller (#745). The largest ceiling of the
	// dream role.
	BudgetDreamEval = 36000
	// BudgetGuardVerdict is guard-verdict: two blocks at the verdict's
	// content cap (6 000 runes each, the measurement's) with their reference
	// lines (titles of 8 links and 3 neighbours each), held at run time by
	// promptguard.Fit (#733). Prose at the caps with every title at the
	// 500-rune title cap renders about 28 230 runes, and a cut N is never
	// archived, so the ceiling holds that case whole. It holds the measured
	// form of the prompt: a longer N is shown whole beyond it, on the rows
	// alone whose declared window holds the pair (dream.verdictWholeRows,
	// #674). A block's tags have a cap per tag and one on their total
	// (writes.block_tags_max_bytes, 32 768 bytes by default, a setting without
	// an upper bound): the pass may cut them in the measured form (#745).
	BudgetGuardVerdict = 30000
	// BudgetClassifyAudit is sensitivity-audit: exactly ONE block at
	// llm.ClassifyContentLimit plus its title and the code-generated audit
	// question. Prose with the title at its cap renders 8 969 runes
	// (TestClassifyBudgetKeepsTheCapForProse).
	BudgetClassifyAudit = 12000
	// BudgetClusterLabel is cluster-label: graph_overview.label_prompt_max_titles
	// core titles (24 by default, a setting without an upper bound) plus the
	// three top tags and the three top categories, held at run time by
	// promptguard.Fit (#733). 24 titles of 500 runes of prose with the tags at
	// store.MaxTagBytes and the categories at 100 render 19 513 runes
	// (TestClusterLabelBudgetSizesProse); the label prompt neutralises but does
	// not escape, so the corpus's escape density adds nothing. A raised
	// setting has the pass leave the last titles out.
	BudgetClusterLabel = 20000
	// BudgetDailyReport is dream-daily-synthesis: ten new-block titles plus the
	// aggregate sections, held at run time by promptguard.Fit over the lines
	// (#745). Three of its sections carry no SQL LIMIT; the vocabulary of two
	// bounds them (TestDailyReportUnlimitedSectionCount), the structural link
	// classes only for the shipped block types: a tenant's own types extend
	// them without a bound, and the pass leaves the rarest classes out where
	// they do not fit. With the shipped types the report renders below the
	// ceiling (TestDailyReportPromptStaysInItsBudget).
	BudgetDailyReport = 12000
	// BudgetDistill is distill-insights: distill.rows_per_call rows at
	// distill.max_row_runes each, plus the system prompt with its rule and
	// the code-generated wrapper markup.
	//
	// The one budget whose item cap and item count are CONFIG values, not Go
	// constants — and therefore the one whose gate does NOT live next to the
	// others in budget_gate_test.go: the F1 layering rule forbids importing
	// internal/config from this package, external test package included. Both
	// halves of the guard sit on the config side instead, reading this constant
	// and PartSeparatorRunes from here: TestDistillDefaultsFitPromptBudget
	// covers the compiled defaults, V24 (config/validate.go) refuses a settings
	// write that would outgrow this number. They charge the system prompt and
	// the markup of a chunk as config.DistillSystemReserve and
	// config.DistillChunkMarkupReserve: the system part is the extraction body
	// plus the rule, rendered in internal/events, whose tests hold both
	// reserves to the rendering.
	//
	// Derived, not set. 24 000 runes ≈ 13 333 prompt tokens at the pessimistic
	// 9/5 ratio above; at the default cap (4 000) and batch size (5) the
	// payload is 20 000 runes, and with the system prompt and the markup V24
	// charges 23 060. Why not
	// larger, when the serving row offers a 262 144-token window: this is a
	// BACKGROUND, BATCHED pipeline, so its budget decides the CALL COUNT per
	// generation — and the call count, not the prompt size, is what the spend
	// guard watches. A bigger budget would lower the count but raise the
	// prefill time of each call, i.e. lengthen exactly the decode occupancy the
	// arm's quiet-gate exists to avoid. Small, frequent, interruptible calls
	// are the right grain for a background arm.
	BudgetDistill = 24000
)

// PipelineDistill is the llmlog pipeline name of the distiller — ONE authority
// for a string three consumers depend on agreeing about (wave A02-7, review #3).
//
// It lives here rather than in the arm because the arm cannot be the authority:
// internal/config imports this package (the allowed direction) and the arm
// imports config, so a constant owned by internal/events could never be read by
// BudgetDistill's own gates. The shape is topiclabel.Pipeline's — the string is
// a constant, not a literal repeated per call site.
//
// What agreement buys: the budget above is written FOR this pipeline, the spend
// guard (events/distill_spend.go) counts context_llm_log rows carrying this
// name, and the A02-8 call will stamp it. Two spellings would not fail loudly —
// they would leave the guard a permanently empty window over a busy arm, i.e.
// fail OPEN, which is the one direction this guard must never take.
const PipelineDistill = "distill-insights"

// ErrUndeclaredWindow is returned when a chain member carries no declared
// context window and no fallback is configured. Fail-closed by decision E10.
//
// Why a rate value would be WRONG rather than merely imprecise: the live pool
// carries an openrouter row with num_ctx = NULL. Asking the OpenRouter API for
// the routed model (GET /api/v1/models/:id/endpoints) returns PER-PROVIDER
// windows from 32 768 to 262 144 — and the model-level context_length is the
// MAXIMUM over those providers, not the minimum. A prompt sized against that
// number overflows on every provider below the top, and which provider serves
// a given request is not knowable at prompt-build time. So the honest options
// are exactly two: an operator-declared floor
// (pool.external_num_ctx_fallback / the row's own num_ctx), or refusal.
//
// Since E10-W2 there is a THIRD option for openrouter-class rows, and it is
// the one that answers the objection above rather than working around it:
// discover the per-provider windows (GET …/endpoints), plan against the best
// of them, and constrain the request to the providers that can actually hold
// it (provider.only). That resolution happens BEFORE this function — it hands
// the resolved window in as a normal windows entry. This error therefore keeps
// its exact meaning: no declared window, no discovered one, no operator floor
// — refuse.
var ErrUndeclaredWindow = errors.New("promptguard: chain member without a declared context window")

// RuneBudget converts a context window in TOKENS to a rune budget using the
// conservative ratio (see runesPerTokenNum). Non-positive input yields 0 —
// callers treat that as "no budget", never as "unlimited".
func RuneBudget(tokens int) int {
	if tokens <= 0 {
		return 0
	}
	return tokens * runesPerTokenNum / runesPerTokenDen
}

// TokenEstimate converts a rune count to a TOKEN count — the inverse
// direction of RuneBudget, over the SAME 9/5 fraction, and conservative for
// the same reason.
//
// Why one constant serves both directions without one of them becoming
// optimistic: 1.8 runes/token is the DENSEST tokenisation measured in the
// corpus (budget.go head), i.e. the worst case. Worst-case density is
// pessimistic whichever way it is read — forward it says "this window holds
// only 1.8 runes per token" (RuneBudget under-estimates what fits), backward
// it says "these runes may cost as much as one token per 1.8 of them"
// (TokenEstimate over-estimates what a prompt costs). At the observed means
// (2.53-3.24) the real prompt is 29-44 % cheaper than this estimate, so a
// provider admitted by TokenEstimate has head-room, never a deficit. An
// average-case constant would be the mistake in both directions at once.
//
// Rounds UP: a fractional token is a whole token on the wire, and rounding a
// size estimate down is how an overflow becomes a surprise. Non-positive
// input yields 0.
func TokenEstimate(runes int) int {
	if runes <= 0 {
		return 0
	}
	return (runes*runesPerTokenDen + runesPerTokenNum - 1) / runesPerTokenNum
}

// ChainRuneBudget resolves the prompt budget of a RESOLVED chain.
//
// The budget belongs to the CHAIN, not to the backend that happens to be first
// in it: every member is a backend this call may fail over to, and a failover
// leg is walked with the prompt that was already built. Sizing against the head
// of the chain would produce a prompt the second leg cannot hold — which is the
// leg that runs precisely when the first one is unavailable. Hence
// min() over ALL members, then min() with the pipeline ceiling.
//
// windows carries each member's declared window in tokens; <= 0 means the row
// declares none (SQL NULL scans to the zero value). fallbackTokens is the
// operator's declared floor for exactly those rows (settings key
// pool.external_num_ctx_fallback); <= 0 means unset, and an undeclared member
// then fails the pass with ErrUndeclaredWindow.
//
// An EMPTY chain fails the same way: no member means no evidence that any
// window can hold the prompt, and the caller has no chain to walk anyway.
func ChainRuneBudget(windows []int, fallbackTokens, pipelineCap int) (int, error) {
	if len(windows) == 0 {
		return 0, ErrUndeclaredWindow
	}
	budget := pipelineCap
	for _, w := range windows {
		if w <= 0 {
			if fallbackTokens <= 0 {
				return 0, ErrUndeclaredWindow
			}
			w = fallbackTokens
		}
		if b := RuneBudget(w); b < budget {
			budget = b
		}
	}
	if budget <= 0 {
		return 0, ErrUndeclaredWindow
	}
	return budget, nil
}

// WindowBudget is the prompt budget of a pipeline on the rows its call may
// walk: the pipeline's ceiling, lowered to what the LARGEST window among them
// holds. The call leaves a row out whose window does not hold the prompt that
// was built (llm.HoldingRows), so a small fallback row neither cuts the prompt
// of the rows that hold it nor is sent one it cannot hold (#745). The
// synthesis builds for the smallest of its rows instead (ChainRuneBudget): an
// answer someone waits for is worth more with fewer sources than none.
//
// A row that declares no window counts with fallbackTokens, and without one
// nothing says it cannot hold the ceiling: the ceiling stands. The synthesis
// refuses such a row (E10); the pipelines this one serves ran on such rows
// before their budget knew a window. windows are tokens, as in
// ChainRuneBudget; no row at all leaves the ceiling.
func WindowBudget(windows []int, fallbackTokens, ceiling int) int {
	largest := 0
	for _, w := range windows {
		if w <= 0 {
			w = fallbackTokens
		}
		if w <= 0 {
			return ceiling
		}
		largest = max(largest, w)
	}
	if largest == 0 {
		return ceiling
	}
	return min(ceiling, RuneBudget(largest))
}
