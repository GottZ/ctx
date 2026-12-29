package dream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// recurrenceTitleSimThreshold is the pg_trgm similarity floor for Phase 1
// candidate selection. Pre-Empirie 2026-05-06 (audit-w38b-results.json):
// at sim>0.5 the 27 candidate-pairs scored 74% Phase-2 RECURRENT/SUPERSEDES
// precision (18 RECURRENT + 2 SUPERSEDES + 7 NEITHER). Lower thresholds
// (sim>0.3 → 188 pairs) push more LLM-calls per cycle without proportional
// signal gain. The threshold is consistent with supersedesTitleSimThreshold (0.25)
// being lower because supersedes has additional category+age gates.
const recurrenceTitleSimThreshold = 0.5

// MaxRecurrenceCandidates caps how many Phase-1 pairs proceed to Phase-2
// LLM-confirm per dream cycle. Bounds per-cycle latency at known levels.
const MaxRecurrenceCandidates = 5

// recurrenceSystemPrompt classifies a single candidate-pair as
// recurrent / supersedes / none. The pattern enum follows the audit-w38b
// taxonomy (parallel/sequence/version-replacement dominate; weekly/monthly/
// sessional emerge once Generative-Synthese (Welle 38c) writes daily/weekly
// reports).
const recurrenceSystemPrompt = `Classify whether two knowledge blocks form a recurring pattern.

Block A and Block B share a temporal-dimension value AND a similar title shape.
Decide which relationship type applies — or skip it.

Types:
- recurrent: B is another instance of the same pattern as A. Both are valid in parallel.
  Patterns:
    parallel — different concrete instances of one class (e.g. mautrix-signal vs mautrix-discord bridges)
    sequence — sequential phases or periodisations of one body of work (e.g. Phase 1 vs Phase 4 of a project)
    weekly / monthly / sessional — periodic reports/handovers of the same activity
- supersedes: A explicitly replaces B. Use only when A is the newer authoritative version of the same fact AND B is wrong/obsolete (NOT just older). RARE.
- none: A and B share temporal+title shape but treat different topics, OR they are merely topically related without a pattern.

Output JSON: {"verdict":"recurrent|supersedes|none","pattern":"parallel|sequence|weekly|monthly|sessional|version-replacement|none","confidence":0.0-1.0}

Confidence reflects how clearly the chosen verdict applies. When in doubt: "none".`

// promptRecurrence is the identity of the recurrence classifier (E04-5).
// Version = the date of the last change of the body: 2026-12-21 turned the
// supersedes line round to "A replaces B", the direction WriteLinks enforces
// (acceptSupersedes: the source A is the newer block, the target B becomes
// the snapshot; issue #605). The body had arrived on 2026-05-06 (510ac577,
// Welle 38b) with the opposite wording, before the Welle-46 convention switch.
var promptRecurrence = prompts.Register(
	"dream.recurrenceSystemPrompt", "2026-12-21", "github.com/GottZ/ctx/internal/dream")

// recurrenceVerdict is the parsed Phase-2 LLM response.
type recurrenceVerdict struct {
	Verdict    string  `json:"verdict"`
	Pattern    string  `json:"pattern"`
	Confidence float64 `json:"confidence"`
	// served is the row that answered: the verdict meets the gates of its
	// model (WriteGates.forRow).
	served *backends.Backend
}

// recurrenceCandidate is one Phase-1 pair: source paired with a target
// that shares dimension+value and title-similarity. TargetSens is the
// floor-adjusted sensitivity for the per-pair Phase-2 chain (the prompt
// carries both block contents).
type recurrenceCandidate struct {
	TargetID    string
	TargetTitle string
	TargetText  string
	// TargetWhole is the target's whole content where TargetText is cut, read
	// for the call archive alone ("" otherwise): no prompt is built from it.
	TargetWhole string
	TitleSim    float64
	TargetSens  backends.Sensitivity
	// Read is the target's text phase 1 read (TargetText is cut).
	Read store.TextVersion
}

// DetectRecurrence is the Welle 38b entry point. Phase 1 (deterministic SQL)
// finds candidates that share a context_temporal dimension+value with the
// source AND have title-similarity above recurrenceTitleSimThreshold. Phase 2
// asks the LLM to confirm each candidate as recurrent/supersedes/none.
//
// Returns []Link with relationship='recurrent' (and rarely 'supersedes')
// suitable for WriteLinks. Empty slice on no candidates or no confirmations.
//
// pool may be nil for the Phase-2 llmlog.Record only — Phase 1 always runs
// against the pool and a nil pool returns no candidates.
func DetectRecurrence(ctx context.Context, pool *pgxpool.Pool, r *Router, opts llm.Options, source BlockInfo) ([]Link, error) {
	if pool == nil {
		return nil, nil
	}

	candidates, err := pickRecurrenceCandidates(ctx, pool, r, source.ID, source.Title, source.Scope)
	if err != nil {
		return nil, fmt.Errorf("dream: recurrence phase 1: %w", err)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	return confirmRecurrences(ctx, pool, r, opts, source, candidates), nil
}

// confirmRecurrences is Phase 2 of DetectRecurrence: each candidate's verdict,
// gated. The decide confirms of the run share one nonce (a decide series —
// the reasoning at evaluateRelationshipsDecide); a pair that takes the
// generating prompt, by mode or as fallback, builds its own with a fresh one.
func confirmRecurrences(ctx context.Context, pool *pgxpool.Pool, r *Router, opts llm.Options, source BlockInfo, candidates []recurrenceCandidate) []Link {
	nonce := promptguard.NewNonce()
	// One series, one home among equal rows (balance.md §2.4), keyed on the
	// source block like the decide series.
	ctx = backends.WithAffinity(ctx, "dream-decide:"+source.ID)
	// One group in the call archive (#677), like the nonce.
	ctx = archiveSeries(ctx)
	gates := r.writeGates()
	read := source.textVersion()
	links := make([]Link, 0, len(candidates))
	for _, c := range candidates {
		var verdict recurrenceVerdict
		var vErr error
		decided := false
		if wantDecide(r, decideStageRecurrence) && decideCapable(r, backends.RoleDream, backends.MaxSensitivity(source.Sensitivity, c.TargetSens)) {
			// Decide mode (dream.decide_mode all): the prefill-only confirm
			// first; a backend without logprobs falls back to the generating
			// prompt for this pair (decide_recurrence.go).
			verdict, vErr = confirmRecurrenceDecide(ctx, pool, r, source, c, nonce)
			decided = vErr == nil
			if errors.Is(vErr, errDecideFallback) {
				slog.Info("dream: recurrence decide unavailable on the serving backend — generating prompt for this pair",
					"source", source.ID, "target", c.TargetID, "error", vErr)
				verdict, vErr = confirmRecurrence(ctx, pool, r, opts, source, c)
			}
		} else {
			verdict, vErr = confirmRecurrence(ctx, pool, r, opts, source, c)
		}
		if vErr != nil {
			// Per-pair non-fatal skip (MW19 pin, design/02 §4.6
			// dream-recurrence row): the verdict is lost, the candidate loop
			// CONTINUES — the next pair call re-acquires and waits regularly
			// in the queue (it is background and never triggers a cancel
			// itself, §4.2.1). A preempt is a scheduling decision, not a
			// failure: INFO instead of WARN, detected exclusively via
			// errors.Is over the returned error chain (§4.2.6).
			if errors.Is(vErr, dispatch.ErrPreempted) {
				slog.Info("dream: recurrence pair preempted by interactive demand — verdict lost, loop continues",
					"source", source.ID, "target", c.TargetID)
			} else {
				slog.Warn("dream: recurrence phase 2 failed (non-fatal)",
					"source", source.ID, "target", c.TargetID, "error", vErr)
			}
			continue
		}
		switch verdict.Verdict {
		case "recurrent", "supersedes":
		default:
			continue
		}
		if gate := gates.forRow(verdict.served).recurrence(decided, verdict.Verdict); !meetsGate(verdict.Confidence, gate) {
			slog.Debug("dream: recurrence verdict does not meet its write gate",
				"source", source.ID, "target", c.TargetID,
				"verdict", verdict.Verdict, "confidence", verdict.Confidence,
				"gate", gate, "decided", decided)
			continue
		}
		links = append(links, Link{
			TargetID:     c.TargetID,
			Relationship: verdict.Verdict,
			Confidence:   verdict.Confidence,
			Read:         LinkRead{Source: read, Target: c.Read},
		})
	}
	return links
}

// pickRecurrenceCandidates is Phase 1 — same dimension+value AND title-sim > threshold.
// Same scope as the source. is_archived blocks excluded. Bounded by MaxRecurrenceCandidates.
// Carries each target's floor-adjusted sensitivity for the Phase-2 chain.
func pickRecurrenceCandidates(ctx context.Context, pool *pgxpool.Pool, r *Router, sourceID, sourceTitle, sourceScope string) ([]recurrenceCandidate, error) {
	rows, err := pool.Query(ctx,
		`SELECT DISTINCT b.id::text, b.title, LEFT(b.content, $4),
		        similarity(b.title, $2) AS title_sim, b.sensitivity, b.scope, b.content_hash,
		        CASE WHEN $7::bool AND char_length(b.content) > $4 THEN b.content ELSE '' END
		 FROM context_temporal a
		 JOIN context_temporal b_t
		   ON a.dimension = b_t.dimension AND a.value = b_t.value AND a.block_id <> b_t.block_id
		 JOIN context_blocks b ON b.id = b_t.block_id
		 WHERE a.block_id = $1::uuid
		   AND NOT b.is_archived
		   AND b.scope = $3
		   AND similarity(b.title, $2) > $5
		 ORDER BY title_sim DESC
		 LIMIT $6`,
		sourceID, sourceTitle, sourceScope, MaxContentLen,
		recurrenceTitleSimThreshold, MaxRecurrenceCandidates, callarchive.Enabled(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []recurrenceCandidate
	for rows.Next() {
		var c recurrenceCandidate
		var sens, scope string
		if err := rows.Scan(&c.TargetID, &c.TargetTitle, &c.TargetText, &c.TitleSim, &sens, &scope, &c.Read.ContentHash, &c.TargetWhole); err != nil {
			return nil, err
		}
		c.Read.Title = c.TargetTitle
		c.TargetSens = r.FloorSens(backends.Sensitivity(sens), scope)
		out = append(out, c)
	}
	return out, rows.Err()
}

// confirmRecurrence is Phase 2 — single LLM-call per pair. Logged via llmlog
// for audit-trail consistency with EvaluateRelationships. The prompt carries
// both block contents, so the chain resolves at max(source, target).
func confirmRecurrence(ctx context.Context, pool *pgxpool.Pool, r *Router, opts llm.Options, source BlockInfo, c recurrenceCandidate) (recurrenceVerdict, error) {
	// The nonce lives inside the pair: system prompt and user prompt are built
	// together so the rule can never name a different id than the markers do.
	nonce := promptguard.NewNonce()
	required := backends.MaxSensitivity(source.Sensitivity, c.TargetSens)
	systemPrompt, userPrompt, rep := buildRecurrencePromptWith(nonce, source, c,
		r.promptBudget(backends.RoleDream, required, promptguard.BudgetDreamEval))
	if userPrompt == "" {
		return recurrenceVerdict{}, fmt.Errorf("%w (%d runes)", errPairNoRoom, rep.Budget)
	}
	warnPairCut("dream-recurrence", source.ID, c.TargetID, rep)

	entry := newDreamEntry("dream-recurrence", systemPrompt, userPrompt, []string{source.ID, c.TargetID},
		promptRecurrence)
	llm.StampBudget(entry, rep)
	defer func() { llmlog.Record(pool, entry.Slimmed(r.Devmode)) }()
	// The call archive (#680): the candidates of phase 1 lie in the source's
	// scope (pickRecurrenceCandidates).
	if callarchive.Enabled() { // the inputs only while the archive records
		ctx = archiveCall(ctx, "dream-recurrence", promptRecurrence, recurrenceInputs(source, c, rep.Budget),
			nonce, archiveScopes(source.Scope), []string{source.ID, c.TargetID}, required, entry)
	}

	start := time.Now()
	resp, served, attempts, err := r.chat(ctx, backends.RoleDream, required,
		systemPrompt, userPrompt, asCaller(opts, "dream-recurrence"), DreamTimeout)
	entry.Duration = time.Since(start)
	entry.Err = err
	r.applyChainTelemetry(entry, backends.RoleDream, required, served, resp, attempts, err)
	if resp != nil {
		entry.ResponseContent = resp.Message.Content
		entry.CompletionTokens = resp.EvalCount
		entry.PromptTokens = resp.PromptTokens
	}
	if err != nil {
		return recurrenceVerdict{}, err
	}

	verdict, parseErr := parseRecurrenceResponse(resp.Message.Content)
	if parseErr != nil {
		entry.Err = fmt.Errorf("parse: %w", parseErr)
		return recurrenceVerdict{}, parseErr
	}
	verdict.served = served
	return verdict, nil
}

// buildRecurrencePrompt formats the per-pair Phase-2 input and returns the
// system prompt that belongs to it.
//
// Two foreign-text blocks with FIXED roles, so exactly ONE nonce binds both
// wraps and the rule that names it (design 04 §4.3, row "zwei Blöcke mit
// fester Rolle"). A second nonce would make Rule() unspeakable — it can name
// one genuine id, not two — which is the H5-b mutation probe.
//
// The block metadata (ids, titles, similarity) stays OUTSIDE the wrap, on a
// header line: a uuid is 36 characters and a title carries spaces, so neither
// survives the marker-attribute clamp of promptguard.Wrap — and it is the
// clamp that keeps the marker line unforgeable. That header is a LINE-BASED
// position, so the title runs through GuardLine, not GuardText: XML escaping
// stops "<block_b" but not a bare newline, and this line needs no "<" to be
// forged. The payloads are pre-neutralised, so the Neutralize inside Wrap is
// a no-op by construction.
//
// It renders at the pipeline's ceiling: the prompt of a call whose rows hold
// it (buildRecurrencePromptWith takes the budget).
func buildRecurrencePrompt(source BlockInfo, c recurrenceCandidate) (system, user string) {
	system, user, _ = buildRecurrencePromptWith(promptguard.NewNonce(), source, c, promptguard.BudgetDreamEval)
	return system, user
}

// buildRecurrencePromptWith is buildRecurrencePrompt with the nonce and the
// budget handed in, and with the verdict of its budget pass: a pure function
// of its arguments, which the call archive keeps as the call's inputs (#680).
func buildRecurrencePromptWith(nonce string, source BlockInfo, c recurrenceCandidate, budget int) (system, user string, rep promptguard.Report) {
	system = recurrenceSystemPrompt + "\n\n" + promptguard.Rule(nonce)
	user, rep = recurrencePair(nonce, system, source, c, budget)
	return system, user, rep
}

// recurrencePair is the user prompt of both recurrence prompts, this one and
// the decide mode's (buildDecideRecurrencePrompt): the header line and the
// content of each block. At its input caps a pair renders below the ceiling
// promptguard.BudgetDreamEval, so its pass cuts only where the budget of the
// call's rows is smaller (promptBudget, #745): the target's content first,
// then the source's. "" when one of the two has no room.
func recurrencePair(nonce, system string, source BlockInfo, c recurrenceCandidate, budget int) (string, promptguard.Report) {
	headA := fmt.Sprintf("block_a: id=%s title=\"%s\" updated=\"%s\"\n",
		source.ID, promptguard.GuardLine(promptTitle(source.Title)), source.UpdatedAt.Format("2006-01-02"))
	headB := fmt.Sprintf("\n\nblock_b: id=%s title=\"%s\" title_sim=\"%.2f\"\n",
		c.TargetID, promptguard.GuardLine(promptTitle(c.TargetTitle)), c.TitleSim)
	items := []promptguard.Item{
		blockItem("block_a", nonce, truncate(source.Content, MaxContentLen)),
		blockItem("block_b", nonce, truncate(c.TargetText, MaxContentLen)),
	}
	fitted, rep := promptguard.Fit(utf8.RuneCountInString(system)+utf8.RuneCountInString(headA)+utf8.RuneCountInString(headB), items, budget)
	if rep.Err != nil || fitted[0].Dropped || fitted[1].Dropped {
		return "", rep
	}
	return headA + items[0].Render(fitted[0].Text) + headB + items[1].Render(fitted[1].Text), rep
}

// parseRecurrenceResponse tolerates code-fence wrapping and whitespace through
// the one shared strip (llm.StripJSONFence). Single object output — no array
// form (Phase 2 evaluates one pair at a time).
//
// Commentary a model appends after the verdict object is dropped
// (llm.LeadingJSONValue): the answer `{...}` followed by a paragraph of
// reasoning, fenced or not, used to fail with "invalid character after
// top-level value" although the verdict was complete. Only that shape is
// tolerated — a second JSON object or fence anywhere after the first (a model
// that reconsiders and gives another verdict), an empty verdict followed by
// text and prose in front of the object stay parse errors. The empty verdict
// is `{}` or any object without a verdict (no field, or ""): it reads as "no
// link" for the pair exactly like "none" does, but it is not an answer the
// prompt offers, so it is not taken out of an answer that goes on. Downstream
// the pair is skipped either way (DetectRecurrence); the difference is that
// the llm log records a parse error instead of a verdict.
//
// Welle T04-13 narrowed the fence tolerance by exactly one case, and that case
// is unchanged: this parser once ran its trims UNCONDITIONALLY and therefore
// also cut a trailing ``` off an answer that never opened a fence. It no
// longer does — those backticks are model content, and
// TestParseRecurrenceResponse_UnopenedTrailingFence pins it.
func parseRecurrenceResponse(raw string) (recurrenceVerdict, error) {
	stripped := llm.StripJSONFence(raw)
	s := llm.LeadingJSONValue(stripped)

	var v recurrenceVerdict
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return recurrenceVerdict{}, fmt.Errorf("recurrence parse: %w", err)
	}
	if s != stripped && strings.TrimSpace(v.Verdict) == "" {
		return recurrenceVerdict{}, fmt.Errorf("recurrence parse: empty verdict followed by commentary")
	}
	return v, nil
}
