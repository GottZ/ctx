package dream

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/jackc/pgx/v5/pgxpool"
)

// decideRecurrenceSystemPrompt is the recurrence confirm as a letter
// contract: the type definitions of recurrenceSystemPrompt verbatim, the JSON
// output line replaced. Phase 2 was already one call per pair, so the request
// count does not change — only its answer shrinks to one token.
const decideRecurrenceSystemPrompt = `Classify whether two knowledge blocks form a recurring pattern.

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

When in doubt: none.
Answer with exactly one letter and nothing else: A = recurrent, B = supersedes, C = none.`

// promptDecideRecurrence is the identity of the decide-mode recurrence confirm.
// 2026-12-21 turned the supersedes line round to "A replaces B", like the
// generating prompt's (promptRecurrence).
var promptDecideRecurrence = prompts.Register(
	"dream.decideRecurrenceSystemPrompt", "2026-12-21", "github.com/GottZ/ctx/internal/dream")

var (
	decideRecurrenceLabels = []string{"A", "B", "C"}
	decideRecurrenceNames  = map[string]string{
		"A": "recurrent",
		"B": "supersedes",
		"C": "none",
	}
	decideRecurrenceNone = "C"
)

// The decided verdicts meet the decide write gates (WriteGates.decided):
// recurrent on 1 − P(none) against dream.decide_min_confidence_recurrent
// (built-in 0.5, its calibration is on WriteGates.DecideRecurrent), supersedes
// on P(supersedes) against dream.decide_min_confidence_supersedes (built-in
// 0.7): it retires the target block (WriteLinks snapshot marking), the
// recurrent evidence says nothing about it, and the gold set holds 10
// supersedes pairs of which the decide prompt finds 2 — no basis to lower a
// destructive gate by default.
//
// Retrieval is a separate gate: graph.min_confidence_recurrent (default 0.8)
// filters traversal on the stored raw confidence, so at the built-in gates a
// decided recurrent link with 1 − P(none) in [0.5, 0.8) is written and shown but not expanded until
// an operator lowers that key. The two gates were tuned to the same
// self-reported scale; only the write side moved for decided verdicts.

// buildDecideRecurrencePrompt is buildRecurrencePrompt under the letter
// contract: identical header lines, wraps and caps; nonce is the decide
// series' of the source block's recurrence run (confirmRecurrences — the
// reasoning at evaluateRelationshipsDecide).
func buildDecideRecurrencePrompt(source BlockInfo, c recurrenceCandidate, nonce string) (system, user string) {
	var b strings.Builder
	fmt.Fprintf(&b, "block_a: id=%s title=\"%s\" updated=\"%s\"\n",
		source.ID, promptguard.GuardLine(promptTitle(source.Title)), source.UpdatedAt.Format("2006-01-02"))
	b.WriteString(promptguard.Wrap(nonce, "block_a",
		promptguard.GuardText(truncate(source.Content, MaxContentLen))))
	b.WriteString("\n\n")
	fmt.Fprintf(&b, "block_b: id=%s title=\"%s\" title_sim=\"%.2f\"\n",
		c.TargetID, promptguard.GuardLine(promptTitle(c.TargetTitle)), c.TitleSim)
	b.WriteString(promptguard.Wrap(nonce, "block_b",
		promptguard.GuardText(truncate(c.TargetText, MaxContentLen))))

	return decideRecurrenceSystemPrompt + "\n\n" + promptguard.Rule(nonce), b.String()
}

// decisionToRecurrenceVerdict maps the decision to the verdict shape the
// DetectRecurrence loop already consumes. Mirrors decisionToLink: when the
// most probable answer is none the verdict is none; otherwise the verdict is
// the more probable of recurrent/supersedes. A recurrent verdict carries the
// probability that a pattern link exists at all, 1 − P(none); a supersedes
// verdict carries P(supersedes) itself, because it retires the target block
// (see the decide write gates above). Pattern is not derivable from a three-way
// answer and is never persisted anyway.
func decisionToRecurrenceVerdict(d llm.Decision) recurrenceVerdict {
	pNone := d.Probs[decideRecurrenceNone]
	if d.Best == decideRecurrenceNone || d.Best == "" {
		return recurrenceVerdict{Verdict: "none", Confidence: 1 - pNone}
	}
	if d.Probs["B"] > d.Probs["A"] {
		return recurrenceVerdict{Verdict: "supersedes", Confidence: d.Probs["B"]}
	}
	return recurrenceVerdict{Verdict: "recurrent", Confidence: 1 - pNone}
}

// confirmRecurrenceDecide is confirmRecurrence's decide-mode twin: one plain
// wire call with DecideOptions, one dream-recurrence llmlog row, the answer
// read from the top-logprobs. A fallback signal (no logprobs, no label mass)
// returns errDecideFallback so the loop can re-ask the generating prompt for
// the same pair.
//
// CONTRACT, which the run's shared nonce rests on (confirmRecurrences): the
// prompt is built from source and c as handed in — the candidate texts phase 1
// read before the run's first confirm — and nothing here reads block text
// from the store; pool is for the llmlog row only
// (TestDecideSeriesReadsNoBlockTextAfterItsFirstCall).
func confirmRecurrenceDecide(ctx context.Context, pool *pgxpool.Pool, r *Router, source BlockInfo, c recurrenceCandidate, nonce string) (recurrenceVerdict, error) {
	system, user := buildDecideRecurrencePrompt(source, c, nonce)
	required := backends.MaxSensitivity(source.Sensitivity, c.TargetSens)

	entry := newDreamEntry("dream-recurrence", system, user, []string{source.ID, c.TargetID}, promptDecideRecurrence)
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	entry.Metadata["decide"] = true
	defer func() { llmlog.Record(pool, entry.Slimmed(r.Devmode)) }()
	// The candidates of phase 1 lie in the source's scope
	// (pickRecurrenceCandidates).
	ctx = archiveCall(ctx, "dream-recurrence", promptDecideRecurrence,
		decideRecurrenceInputs{Source: decideInput(source), TargetID: c.TargetID,
			TargetTitle: c.TargetTitle, TargetText: c.TargetText, TitleSim: c.TitleSim},
		nonce, archiveScopes(source.Scope), []string{source.ID, c.TargetID}, required, entry)

	start := time.Now()
	resp, served, attempts, err := r.chatPlain(ctx, backends.RoleDream, required,
		system, user, llm.DecideOptions(), DreamTimeout)
	entry.Duration = time.Since(start)
	entry.Err = err
	r.applyChainTelemetry(entry, backends.RoleDream, required, served, resp, attempts, err)
	if resp != nil {
		entry.ResponseContent = resp.Message.Content
		entry.CompletionTokens = resp.EvalCount
		entry.PromptTokens = resp.PromptTokens
		if resp.FinishReason != "" {
			entry.Metadata["finish_reason"] = resp.FinishReason
		}
	}
	if err != nil {
		return recurrenceVerdict{}, err
	}

	d, err := llm.Decide(resp, decideRecurrenceLabels)
	if err != nil {
		entry.Err = fmt.Errorf("decide: %w", err)
		if llm.IsDecideFallback(err) {
			entry.Metadata["decide_fallback"] = err.Error()
			noteDecideIncapable(served, err)
			return recurrenceVerdict{}, fmt.Errorf("%w: %w (backend %s)", errDecideFallback, err, backendName(served))
		}
		return recurrenceVerdict{}, err
	}
	stampDecision(entry, d, decideRecurrenceNames)
	entry.Metadata["parse_format"] = "decide"
	return decisionToRecurrenceVerdict(d), nil
}
