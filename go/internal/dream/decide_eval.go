package dream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/GottZ/ctx/internal/redact"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Decide mode (2026-09-20): the two dream classifiers — link evaluation and
// the recurrence confirm — can run as prefill-only decisions instead of
// JSON-generating prompts. One request per (source, candidate) pair asks for a
// single letter; the answer is read off the first token's top-logprobs
// (llm.DecideChoice). Evidence, method and the measured parity with the
// generating prompts: .project/bench-jev-2026-09-20/REPORT.md.
//
// What changes on the wire: N short requests instead of one long one, zero
// output tokens instead of ~120 (p90 244), no JSON to parse — the two failure
// classes that cost 2.4 % of dream-eval calls 16–23 s each simply do not
// exist. What does NOT change: every candidate still pays its prefill, the
// post-parse constraints (supersedes direction, candidate filter, per-type
// confidence gate, hard cap) run unchanged on the resulting links, and the
// llmlog row shape is the same — one row per wire call, metadata.decide=true.
//
// Fallback: a backend that reports no logprobs, or a first token outside the
// label set (a thinking tag, prose), is llm.IsDecideFallback — the block is
// re-evaluated ONCE through the generating path for this cycle, so a chain
// that lands on such a row (Ollama, some relays) degrades to today's
// behaviour instead of losing the verdict.

// The three accepted values of config dream.decide_mode. They live here, next
// to the resolver that reads them, for the same reason JSONModeStrict does:
// config validates against the consumer's vocabulary.
const (
	// DecideModeOff keeps both classifiers on their generating prompts —
	// today's behavior and the shipped default.
	DecideModeOff = "off"
	// DecideModeEval runs link evaluation as decisions, recurrence unchanged.
	DecideModeEval = "eval"
	// DecideTieOddsDefault mirrors the registry default of
	// dream.decide_tie_odds (φ, config.go; pinned equal by a config test) for
	// callers without config wiring that must score what production writes —
	// the goldbench decide axis.
	DecideTieOddsDefault = 1.618034
	// DecideModeAll runs link evaluation AND the recurrence confirm as
	// decisions.
	DecideModeAll = "all"
)

// decideEvalSystemPrompt carries the relationship vocabulary of
// dreamSystemPrompt verbatim and replaces the JSON output contract with a
// letter contract. One candidate per request: the pairwise framing is what
// makes the answer a single token.
const decideEvalSystemPrompt = `Classify the relationship between a source block and ONE candidate block.

Default: if the candidate shares meaningful content with source but doesn't clearly fit a stronger type, use topical.

Types:
- supersedes: source explicitly corrects or replaces a concrete specific fact that target contains. VERY RARE — requires source to be the newer block and to state the authoritative replacement AND the target fact to be concretely wrong/obsolete. Thematic update, newer timestamp, or general progress is NOT supersedes.
- causal: source describes a concrete event, decision, or change whose occurrence enabled target to exist or take its current form. Source must meaningfully predate target. A decision followed by its implementation qualifies. Parallel activity or shared timeline alone does NOT.
- factual: source SPECIFIES a concrete thing (parameter, rule, config, contract, spec) that target directly implements or uses. One-way SPEC→IMPL direction required. Peer-level blocks at the same abstraction are NOT factual — they are topical.
- topical: both blocks treat the same specific topic substantively. This is the common case for genuinely related blocks that aren't in a spec→impl or cause→effect relationship.
- none: the candidate does not relate to the source in any of the above ways.

Answer with exactly one letter and nothing else: A = supersedes, B = causal, C = factual, D = topical, E = none.`

// promptDecideEval is the identity of the decide-mode link classifier.
// 2026-12-21 turned the supersedes line round to "source replaces target"
// (promptEval, issue #605); the other lines are the body of 2026-09-20.
var promptDecideEval = prompts.Register(
	"dream.decideEvalSystemPrompt", "2026-12-21", "github.com/GottZ/ctx/internal/dream")

// decideEvalSystemPromptNoneByDefault is the variant "none-by-default" of
// decideEvalSystemPrompt (prompts.RegisterVariant; a backend row picks it in
// its model_map entry's prompts). Two sentences differ, the label contract
// does not: the default for a candidate that shares a broad field but no
// specific topic is none instead of topical, and topical is no longer called
// the common case. Measured 2026-12-13/14 on the goldbench link-decide slots
// (76 cases, 380 slots, write gates and tie odds at their defaults): on a
// model that answered topical for nearly every candidate it raised precision
// from 0.51–0.54 to 0.75–0.77 at recall 0.87 (F1 0.64–0.68 -> 0.80–0.82); on a
// model that already answered none in 271 of 380 slots it cut recall from
// 0.87 to 0.54 (F1 0.80 -> 0.64). So it is a variant a row opts into, not a
// new generation of the body. The numbers are those of the text of 2026-12-14;
// 2026-12-21 turned its supersedes line round with the body's (issue #605).
const decideEvalSystemPromptNoneByDefault = `Classify the relationship between a source block and ONE candidate block.

Default: if you are not sure that both blocks treat the same specific topic, use none.

Types:
- supersedes: source explicitly corrects or replaces a concrete specific fact that target contains. VERY RARE — requires source to be the newer block and to state the authoritative replacement AND the target fact to be concretely wrong/obsolete. Thematic update, newer timestamp, or general progress is NOT supersedes.
- causal: source describes a concrete event, decision, or change whose occurrence enabled target to exist or take its current form. Source must meaningfully predate target. A decision followed by its implementation qualifies. Parallel activity or shared timeline alone does NOT.
- factual: source SPECIFIES a concrete thing (parameter, rule, config, contract, spec) that target directly implements or uses. One-way SPEC→IMPL direction required. Peer-level blocks at the same abstraction are NOT factual — they are topical.
- topical: both blocks treat the same specific topic substantively, and none of supersedes, causal or factual applies.
- none: the candidate does not relate to the source in any of the above ways.

Answer with exactly one letter and nothing else: A = supersedes, B = causal, C = factual, D = topical, E = none.`

// promptDecideEvalNoneByDefault is the identity of the variant above.
var promptDecideEvalNoneByDefault = prompts.RegisterVariant(
	"dream.decideEvalSystemPrompt", "none-by-default", "2026-12-21", "github.com/GottZ/ctx/internal/dream")

// decideEvalVariants are the variant bodies of decideEvalSystemPrompt by
// name — what buildDecideEvalPrompt renders next to the body.
var decideEvalVariants = map[string]string{
	promptDecideEvalNoneByDefault.Variant: decideEvalSystemPromptNoneByDefault,
}

// decideLinkLabels is the answer vocabulary in prompt order; decideLinkTypes
// maps each label to the relationship it stands for. "E" is the no-link
// option and has no relationship.
var (
	decideLinkLabels = []string{"A", "B", "C", "D", "E"}
	decideLinkTypes  = map[string]string{
		"A": "supersedes",
		"B": "causal",
		"C": "factual",
		"D": "topical",
	}
	decideNoneLabel = "E"
	// decideLinkNames is decideLinkTypes plus the no-link label, for the
	// llmlog stamp.
	decideLinkNames = map[string]string{
		"A": "supersedes", "B": "causal", "C": "factual", "D": "topical", "E": "none",
	}
)

// errDecideFallback marks a decide attempt whose answer could not be read as
// a decision (no logprobs / no label mass), or a pair of a link evaluation
// whose prompt no row's window holds (decideOnePair). evaluateRelationships
// catches it and runs the generating path once.
var errDecideFallback = errors.New("dream: decide fallback")

// errPairNoRoom marks a pair whose prompt does not fit its budget even with
// its contents cut to their floor (promptBudget, #745). No call is made.
var errPairNoRoom = errors.New("dream: the pair's prompt does not fit its budget")

// warnPairCut logs a pair prompt its budget cut, as the other passes of this
// package do.
func warnPairCut(pipeline, sourceID, targetID string, rep promptguard.Report) {
	if rep.Cut() {
		slog.Warn("dream: pair prompt cut to its budget", "pipeline", pipeline,
			"block_id", sourceID, "target_id", targetID, "truncated", rep.Truncated, "budget", rep.Budget)
	}
}

// decideIncapable remembers, per backend row (Backend.ID), when a decide call
// last came back without a readable decision (no logprobs). A router lives
// for one cycle, so the memo is process-wide: without it a dream chain whose
// first eligible row cannot report logprobs (Ollama) would pay one wasted
// prefill, one error-marked llmlog row and one Info line PER BLOCK, forever.
// With it the decide attempt is skipped while every row the call may go to
// first is memoised (decideCapable), re-probed after decideIncapableTTL so an
// upgraded backend is picked up again without a restart. Only the no-logprobs
// signal memoises — a no-label-mass answer is a property of one prompt, not
// of the backend.
//
// The key is the row's ID, not its name: names are unique per scope only, and
// the memo is process-wide — keyed by name, one tenant's row without logprobs
// skipped decide for every other tenant whose row of the same name never
// answered.
var decideIncapable = struct {
	mu   sync.Mutex
	seen map[string]time.Time
}{seen: map[string]time.Time{}}

const decideIncapableTTL = 15 * time.Minute

// noteDecideIncapable records the fallback for the backend row that answered.
func noteDecideIncapable(served *backends.Backend, err error) {
	if served == nil || !errors.Is(err, llm.ErrNoLogprobs) {
		return
	}
	decideIncapable.mu.Lock()
	decideIncapable.seen[served.ID] = time.Now()
	decideIncapable.mu.Unlock()
}

// decideCapable reports whether a decide attempt is worth making: the chain
// the call would walk must exist, and at least one row the call may go to
// first — the first row, and with it the rows of its equal-priority group,
// which share its calls (backends.Balanced, balance.md) — must not be
// memoised as incapable within the TTL. A member's memo stands for that row
// only: a peer that never answered without logprobs keeps decide open for
// the group (a call the dispatcher sends to the memoised member falls back
// for its block, as without the memo). A chain error is left to the call
// itself (its error path is the ordinary one).
func decideCapable(r *Router, role string, required backends.Sensitivity) bool {
	chain, err := r.Pool.Chain(role, required, r.Tenant)
	if err != nil || len(chain) == 0 {
		return true
	}
	first := []int{0}
	if chain[0].ModelFor(role).Model != "" {
		first, _ = backends.Balanced(chain, 0, role, func(b *backends.Backend) bool { return b.ModelFor(role).Model != "" }, "")
	}
	decideIncapable.mu.Lock()
	defer decideIncapable.mu.Unlock()
	for _, j := range first {
		id := chain[j].ID
		at, ok := decideIncapable.seen[id]
		if ok && time.Since(at) > decideIncapableTTL {
			delete(decideIncapable.seen, id)
			ok = false
		}
		if !ok {
			return true
		}
	}
	return false
}

// decideStage names the two classifiers for wantDecide.
type decideStage int

const (
	decideStageEval decideStage = iota
	decideStageRecurrence
)

// wantDecide resolves config dream.decide_mode for one classifier from the
// router field. The zero value (a router built without config wiring — every
// test, every caller predating the key) is off, so nothing changes without an
// explicit opt-in; config validation rejects unknown spellings before they
// reach here.
func wantDecide(r *Router, stage decideStage) bool {
	if r == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(r.DecideMode)) {
	case DecideModeAll:
		return true
	case DecideModeEval:
		return stage == decideStageEval
	default:
		return false
	}
}

// buildDecideEvalPrompt builds the pairwise prompt: the same header lines,
// guard wraps and content caps as buildEvalPrompt (source MaxContentLen,
// candidate MaxContentLen/2), one nonce binding both wraps and the rule —
// and the system prompt of every variant of the body (decideEvalVariants),
// built with the same rule, for the rows that pick one.
//
// nonce is the decide series' (evaluateRelationshipsDecide): every pair of one
// source block's link evaluation carries the same one, so the system prompt
// and the source block — the first ~790 of ~1 060 prompt tokens — are one
// prefix the serving engine caches across the series.
//
// budget is the call's (promptBudget). The pair renders below the ceiling
// promptguard.BudgetDreamEval at its input caps, so the pass cuts only where
// every row's window is smaller (#745): the candidate's content alone, because the
// source block belongs to the prefix the series shares. The fixed part counts
// the longest system prompt, so the row of a variant holds the prompt too. A
// pair without room for the candidate renders "" for the user prompt.
func buildDecideEvalPrompt(source, cand BlockInfo, nonce string, budget int) (system, user string, variants *llm.PromptVariants, rep promptguard.Report) {
	rule := "\n\n" + promptguard.Rule(nonce)
	render := func(body string) string { return body + rule }
	system = render(decideEvalSystemPrompt)
	variants = llm.RenderVariants(promptDecideEval.ID, decideEvalVariants, render)
	longest := utf8.RuneCountInString(system)
	for _, v := range variants.Systems {
		longest = max(longest, utf8.RuneCountInString(v))
	}

	var b strings.Builder
	b.WriteString("<source>\n")
	fmt.Fprintf(&b, "ID: %s\nTitle: %s\nCategory: %s\nUpdated: %s\n",
		source.ID, promptguard.GuardLine(promptTitle(source.Title)), promptguard.GuardLine(source.Category),
		source.UpdatedAt.Format("2006-01-02"))
	b.WriteString(promptguard.Wrap(nonce, "source",
		promptguard.GuardText(truncate(source.Content, MaxContentLen))))
	b.WriteString("\n</source>\n\n<candidate>\n")
	fmt.Fprintf(&b, "ID: %s\nTitle: %s\nCategory: %s\nUpdated: %s\n",
		cand.ID, promptguard.GuardLine(promptTitle(cand.Title)), promptguard.GuardLine(cand.Category),
		cand.UpdatedAt.Format("2006-01-02"))
	head := b.String()
	const tail = "\n</candidate>"

	item := blockItem("candidate", nonce, truncate(cand.Content, MaxContentLen/2))
	fitted, rep := promptguard.Fit(longest+utf8.RuneCountInString(head)+utf8.RuneCountInString(tail),
		[]promptguard.Item{item}, budget)
	if rep.Err != nil || fitted[0].Dropped {
		return system, "", variants, rep
	}
	return system, head + item.Render(fitted[0].Text) + tail, variants, rep
}

// blockItem is one block's content as an item of a pair prompt's budget pass:
// the content through GuardText in its nonce block, shown at the builder's own
// cap; a cut the budget makes ends in the truncation marker.
func blockItem(kind, nonce, shown string) promptguard.Item {
	return promptguard.Item{
		Ref:    kind,
		Shown:  shown,
		Render: func(text string) string { return promptguard.Wrap(nonce, kind, promptguard.GuardText(text)) },
		Marker: redact.Truncated,
		Floor:  promptguard.MinCutRunes - utf8.RuneCountInString(redact.Truncated),
	}
}

// decisionToLink maps one decision to at most one link. The relationship is
// the most probable of the four link types; the confidence is the
// probability that ANY link exists, 1 − P(none) — that is the quantity the
// downstream gates (the decide write gate dream.decide_min_confidence_link,
// the graph.min_confidence retrieval gate) ask about, and it is a probability
// read from the model, never a parser floor (Floored stays false by
// construction). No link when "none" is the most probable answer.
//
// supersedes is the exception: it is the one relationship with a side effect
// beyond the edge — WriteLinks retires the TARGET block as a snapshot at
// weighted confidence ≥ 0.7 — so its confidence is P(supersedes) itself, not
// "some link exists". A first-token split like supersedes 0.26 / topical 0.25
// / none 0.10 would otherwise retire a block from 26 % belief; with the type's
// own probability the same split fails its gate
// (dream.decide_min_confidence_supersedes, 0.7) and writes nothing, which is
// what the generating prompt's type-specific confidence did.
func decisionToLink(candID string, d llm.Decision) (Link, bool) {
	if d.Best == decideNoneLabel || d.Best == "" {
		return Link{}, false
	}
	bestType, bestP := "", -1.0
	for _, label := range decideLinkLabels {
		rel, ok := decideLinkTypes[label]
		if !ok {
			continue
		}
		if p := d.Probs[label]; p > bestP {
			bestType, bestP = rel, p
		}
	}
	conf := 1 - d.Probs[decideNoneLabel]
	if bestType == "supersedes" {
		conf = bestP
	}
	return Link{
		TargetID:     candID,
		Relationship: bestType,
		Confidence:   conf,
	}, true
}

// stampDecision writes the decision read-out onto the llmlog row so
// calibration can be measured afterwards (metadata.decide_probs keyed by the
// label NAMES the classifier uses — relationship types resp. verdicts — plus
// mass/confidence/best). Labels absent from names keep their letter.
func stampDecision(entry *llmlog.Entry, d llm.Decision, names map[string]string) {
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	probs := make(map[string]float64, len(d.Probs))
	for label, p := range d.Probs {
		key := names[label]
		if key == "" {
			key = label
		}
		probs[key] = p
	}
	entry.Metadata["decide_probs"] = probs
	entry.Metadata["decide_mass"] = d.Mass
	entry.Metadata["decide_confidence"] = d.Confidence
	entry.Metadata["decide_best"] = d.Best
}

// evaluateRelationshipsDecide is the decide-mode twin of evalAttempt: one
// wire call and one llmlog row per candidate, the pair's sensitivity fold
// (source + this candidate, not all of them), then the shared post-parse
// constraints over the collected links. A wire error on any pair fails the
// evaluation like a wire error on the single generating call does (transient
// cooldown at the call site); a fallback signal returns errDecideFallback
// after the rows of the pairs already judged were recorded.
//
// ONE NONCE FOR THE SERIES, not one per pair — the decision is promptguard's
// (NewNonce: fresh per prompt build, with this series as its one named
// exception) and the reasoning is written here, next to where it applies.
// What a nonce guards against is a foreign text that LEARNED it and forges a
// marker with it; the series shares it only where nothing it carries can come
// back into the series: every candidate, the source and the system prompt
// are fixed before the first call; an answer is read off the logprobs and
// becomes a link type and a probability, never text of a later prompt — the
// argument rests on that, not on the answer's length (DecideOptions asks for
// one token, but a row's extra_body could raise max_tokens, and a longer
// answer still only reaches the llmlog row); what leaves the call — the
// llmlog row with the prompt and the answer, an error that quotes the request,
// a log line — is read by nothing that builds this series' prompts. A
// fallback to the generating path for this block (errDecideFallback) builds
// its own prompt with a fresh nonce, and the next block, the recurrence run
// and every other caller draw their own. The gain is the serving engine's
// prefix cache: the system prompt and the source block — the first ~790 of
// ~1 060 prompt tokens of each pair — are byte-identical across the series.
func evaluateRelationshipsDecide(ctx context.Context, pool *pgxpool.Pool, r *Router, source BlockInfo, candidates []BlockInfo, capped int) ([]Link, error) {
	nonce := promptguard.NewNonce()
	// The series lives from that prefix cache: among equal rows its calls
	// home on one (balance.md §2.4) as long as that one has room — keyed on
	// the source block, the part of the prefix after the system prompt (the
	// nonce stays inside the prompts, promptguard's scope rule).
	ctx = backends.WithAffinity(ctx, "dream-decide:"+source.ID)
	// The series is one group in the call archive (#677), like its nonce.
	ctx = archiveSeries(ctx)
	links := make([]Link, 0, len(candidates))
	for i := range candidates {
		link, ok, err := decideOnePair(ctx, pool, r, source, candidates[i], capped, nonce)
		if err != nil {
			return nil, err
		}
		if ok {
			links = append(links, link)
		}
	}
	loadCandidateCreatedAt(ctx, pool, candidates)
	return finishDecideLinks(source, candidates, links, r.DecideTieOdds), nil
}

// loadCandidateCreatedAt fills candidates[].CreatedAt, which the candidate
// search does not carry (rrf.SearchResult has UpdatedAt only), so the causal
// direction check before the tie distance uses the same created_at that
// acceptCausal in WriteLinks gates on — the UpdatedAt approximation missed 12
// of 254 wrong-direction causal decisions live. Best-effort: on a nil pool or
// a query error the candidates keep a zero CreatedAt and the check falls back
// to UpdatedAt; WriteLinks stays the authoritative gate either way.
func loadCandidateCreatedAt(ctx context.Context, pool *pgxpool.Pool, candidates []BlockInfo) {
	if pool == nil || len(candidates) == 0 {
		return
	}
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.ID
	}
	rows, err := pool.Query(ctx,
		`SELECT id::text, created_at FROM context_blocks WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		slog.Warn("dream: candidate created_at lookup failed — causal direction falls back to updated_at", "error", err)
		return
	}
	defer rows.Close()
	created := make(map[string]time.Time, len(candidates))
	for rows.Next() {
		var id string
		var ts time.Time
		if err := rows.Scan(&id, &ts); err != nil {
			slog.Warn("dream: candidate created_at scan failed", "error", err)
			return
		}
		created[id] = ts
	}
	for i := range candidates {
		if ts, ok := created[candidates[i].ID]; ok {
			candidates[i].CreatedAt = ts
		}
	}
}

// decideOnePair is ONE decide wire call with its own llmlog row; nonce is
// the series' (evaluateRelationshipsDecide).
//
// CONTRACT, which the series' shared nonce rests on: the prompt is built from
// source and cand as handed in, and nothing here reads block text (a title, a
// content, a candidate's chunk) from the store — pool is for the llmlog row
// only. A text read after the series' first call could carry what the series
// showed back into a later prompt under the same nonce
// (TestDecideSeriesReadsNoBlockTextAfterItsFirstCall).
func decideOnePair(ctx context.Context, pool *pgxpool.Pool, r *Router, source, cand BlockInfo, capped int, nonce string) (Link, bool, error) {
	required := backends.MaxSensitivity(source.Sensitivity, cand.Sensitivity)
	system, user, variants, rep := buildDecideEvalPrompt(source, cand, nonce,
		r.promptBudget(backends.RoleDream, required, promptguard.BudgetDreamEval))
	if user == "" {
		// The generating prompt goes on for the block: its pass leaves a
		// candidate without room out and keeps its existing link, or finds
		// that the source block alone has none (ErrEvalNoRoom).
		return Link{}, false, fmt.Errorf("%w: %w (%d runes, candidate %s)", errDecideFallback, errPairNoRoom, rep.Budget, cand.ID)
	}
	warnPairCut("dream-eval", source.ID, cand.ID, rep)

	entry := newDreamEntry("dream-eval", system, user, []string{source.ID, cand.ID}, promptDecideEval)
	noteCandidatesCapped(entry, capped)
	llm.StampBudget(entry, rep)
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	entry.Metadata["decide"] = true
	defer func() { llmlog.Record(pool, entry.Slimmed(r.Devmode)) }()
	ctx = archiveCall(ctx, "dream-eval", promptDecideEval,
		decideEvalInputs{Source: decideInput(source), Candidate: decideInput(cand), Budget: rep.Budget},
		nonce, archiveScopes(source.Scope, cand.Scope), []string{source.ID, cand.ID}, required, entry)

	start := time.Now()
	// chatPlain: a JSON-mode grammar would forbid the bare letter. The
	// variants ride along: each row of the walk gets the wording it picks
	// (a fallback to a row without a pick gets the body), and the letter
	// contract — labels, one token, logprobs — is the same in all of them.
	opts := llm.DecideOptions()
	opts.Variants = variants
	resp, served, attempts, err := r.chatPlain(ctx, backends.RoleDream, required,
		system, user, opts, DreamTimeout)
	entry.Duration = time.Since(start)
	entry.Err = err
	r.applyChainTelemetry(entry, backends.RoleDream, required, served, resp, attempts, err)
	llm.StampSentVariant(entry, variants, attempts)
	if resp != nil {
		entry.ResponseContent = resp.Message.Content
		entry.CompletionTokens = resp.EvalCount
		entry.PromptTokens = resp.PromptTokens
		if resp.FinishReason != "" {
			entry.Metadata["finish_reason"] = resp.FinishReason
		}
	}
	if err != nil {
		return Link{}, false, fmt.Errorf("dream: evaluate (decide): %w", err)
	}

	d, err := llm.Decide(resp, decideLinkLabels)
	if err != nil {
		entry.Err = fmt.Errorf("decide: %w", err)
		if llm.IsDecideFallback(err) {
			entry.Metadata["decide_fallback"] = err.Error()
			noteDecideIncapable(served, err)
			return Link{}, false, fmt.Errorf("%w: %w (backend %s)", errDecideFallback, err, backendName(served))
		}
		return Link{}, false, fmt.Errorf("dream: evaluate (decide): %w", err)
	}
	stampDecision(entry, d, decideLinkNames)
	entry.Metadata["parse_format"] = "decide"
	link, ok := decisionToLink(cand.ID, d)
	link.gate = r.writeGates().forRow(served).decided
	if ok {
		entry.Metadata["links_parsed"] = 1
	} else {
		entry.Metadata["links_parsed"] = 0
	}
	return link, ok, nil
}

// finishDecideLinks runs the post-parse constraints the generating path runs
// after parseLinks — minus applyLinkFloor, which lifts parser-floored links
// only and a decision is never floored. Shared with the goldbench decide axis
// so the bench scores exactly what production would write.
//
// Telemetry: the generating path stamps supersedes_direction_downgraded,
// links_dropped_invalid and links_capped on its ONE llmlog row. Decide mode
// has one row per pair and these counts are per block, so they go to a
// structured log line instead (one per block with at least one decided link)
// — grep "dream: decide links finished" for the gate effects.
//
// Direction constraints (supersedes AND causal, both as downgrades to
// topical) run BEFORE the tie distance: an anchor that a write-time direction
// gate would reject must not decide which other links count as ties.
//
// Each link carries its decide write gate per type (Link.gate, the row's that
// answered its pair: dream.decide_min_confidence_link for topical, factual
// and causal, dream.decide_min_confidence_supersedes for supersedes). A
// factual link WriteLinks writes as topical meets the same number, so the
// type as written needs no look at the categories here. tieOdds is config
// dream.decide_tie_odds: after the gate, only the anchor and its near-ties
// survive (applyTieDistance); links_untied counts the rest. The hard cap
// stays behind it as the resource bound.
func finishDecideLinks(source BlockInfo, candidates []BlockInfo, links []Link, tieOdds float64) []Link {
	decided := len(links)
	links, downgraded := enforceSupersedesDirection(links, source.CreatedAt, candidates)
	links, causalDowngraded := enforceCausalDirection(links, source.CreatedAt, candidates)
	valid := filterValidCandidates(links, blockIDSet(candidates), func(l Link) float64 { return l.gate(l.Relationship) })
	tied, untiedN := applyTieDistance(valid, tieOdds)
	capped, cappedN := applyHardCap(tied, MaxLinksPerCycle)
	if decided > 0 {
		slog.Info("dream: decide links finished",
			"block_id", source.ID, "candidates", len(candidates), "decided", decided,
			"supersedes_direction_downgraded", downgraded,
			"causal_direction_downgraded", causalDowngraded,
			"links_dropped_invalid", decided-len(valid), "links_untied", untiedN,
			"links_capped", cappedN, "written", len(capped))
	}
	return capped
}
