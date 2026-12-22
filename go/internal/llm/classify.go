// classify.go — block sensitivity classification (G41 LLM audit).
//
// Two SEPARATE yes/no questions per block (user wording, masterplan G41):
// credentials and personal data. Answers are strict JSON booleans — there is
// deliberately NO confidence field (W18: Qwen self-reported confidence is
// uncalibrated, session-24 finding). A parse failure is NOT a verdict: the
// caller keeps the block at credentials and stamps a retry cooldown.
//
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
// Source: https://github.com/GottZ/ctx
package llm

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
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/GottZ/ctx/internal/redact"
	"github.com/GottZ/ctx/internal/util"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Audit questions, user wording verbatim (masterplan G41). Asked one call
// each — a combined question would let the model collapse two judgements
// into one token and hide which dimension fired.
const (
	//nolint:gosec // G101: the audit QUESTION about credentials, not a credential
	QuestionCredentials = "beinhaltet dieser block möglicherweise schützenswerte credentials?"
	QuestionPersonal    = "beinhaltet dieser block möglicherweise personenbezogene daten?"
)

// ClassifyTimeout bounds one audit question. Blocks are ~1-1.5k chars and the
// answer is a handful of tokens — generous for GPU, tight enough that a
// wedged backend cannot stall the batch for long.
const ClassifyTimeout = 60 * time.Second

// classifySystemPrompt forces the strict JSON-bool answer shape. German to
// match the question wording; the model judges content in any language.
const classifySystemPrompt = `Du bist ein Sicherheits-Klassifizierer für Wissensblöcke.
Du bekommst eine Ja/Nein-Frage und den Inhalt eines Blocks.
Antworte AUSSCHLIESSLICH mit einem JSON-Objekt der Form {"answer": true} oder {"answer": false}.
Kein anderer Text, keine Begründung, kein Markdown.
Im Zweifel antworte {"answer": true}.`

// promptClassify is the identity classifySystemPrompt writes into every
// sensitivity-audit row (E04-5). Version = the date the body text last
// changed (28b0ec41, the audit's first wave); the body has carried no version
// of its own.
var promptClassify = prompts.Register(
	"llm.classifySystemPrompt", "2026-06-13", "github.com/GottZ/ctx/internal/llm")

// ClassifyOptions returns deterministic sampling for the audit: the answer is
// one boolean, exploration adds nothing but variance. think comes from the
// pool row's model_map params, never from here.
func ClassifyOptions(numCtx int) Options {
	opts := Options{
		Temperature: 0,
		NumPredict:  32,
	}
	if numCtx > 0 {
		opts.NumCtx = numCtx
	}
	return opts
}

// ErrClassifyParse marks no verdict for THIS block: a response that reached
// us but is none (not valid JSON / no boolean "answer"), or a block the
// audit's prompt budget cannot hold (ErrClassifyNoRoom). The audit loop
// separates this (cooldown the BLOCK, continue) from chain failures (abort
// the RUN) via errors.Is.
var ErrClassifyParse = errors.New("llm: classify answer is no verdict")

// ErrClassifyNoRoom is the block that does not fit the audit's prompt budget
// even with its content cut to classifyMinContentRunes: a title so long that
// the budget cannot hold it. Or no classify row's window holds the block's
// prompt (#745): it is not cut to a smaller window, because a verdict of
// "internal" on less of the block than every other audit reads would open it
// to backends the part nobody read may not go to. No call is made, so there
// is no verdict for the block, the same as for an answer that is none (it
// stays credentials).
var ErrClassifyNoRoom = fmt.Errorf("%w: the block does not fit the audit's prompt budget", ErrClassifyParse)

// classifyAnswer is the strict wire shape. The pointer distinguishes a
// missing field from an explicit false — both exist in model output and only
// one is a verdict.
type classifyAnswer struct {
	Answer *bool `json:"answer"`
}

// ParseClassifyAnswer extracts the boolean verdict from one model response.
// Anything but a JSON object with a boolean "answer" field is a parse
// failure: no verdict, never a default.
func ParseClassifyAnswer(raw string) (bool, error) {
	var a classifyAnswer
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &a); err != nil {
		return false, fmt.Errorf("%w: invalid JSON: %w", ErrClassifyParse, err)
	}
	if a.Answer == nil {
		return false, fmt.Errorf("%w: no boolean \"answer\" field", ErrClassifyParse)
	}
	return *a.Answer, nil
}

// ClassifyContentLimit caps the block content that reaches the audit model, in
// RUNES (design 04 §4.5-a). 8 000 runes ≈ 2 000 tokens — far above the
// documented block size of 1-1.5k chars and far below the 50 KB write limit
// (internal/handler/context_store.go:247), which this path was the only one to
// pass on unbounded. At 1M blocks the audit is the busiest background prompt
// path in the system, so the cap is a cost lever as much as a hardening one.
//
// The cap is admissible ONLY because the deterministic detector reads the FULL
// content elsewhere: a truncation can hide a secret beyond rune 8 000, and the
// structural veto (design 04 §4.5-b, wave H9) is the condition under which
// this cap is allowed to exist, not an addition to it.
const ClassifyContentLimit = 8000

const (
	// classifyTruncSuffix keeps the truncation VISIBLE to the model — it must
	// know it is judging an excerpt, not a whole block. The same constant as
	// the synthesis path and promptguard.Assemble (M-W4a register).
	classifyTruncSuffix = redact.Truncated

	// classifySeparator divides the code-generated question from the guarded
	// block. It stays outside the marker: a payload can reproduce the byte
	// sequence, but a copy inside the block is data, not structure.
	classifySeparator = "\n\n---\n\n"

	// classifyMarkerID is the FIXED marker id — no nonce (design 04 §4.3):
	// exactly one foreign block, no boundary semantics for the model to
	// verify, so a nonce would buy nothing and cost fixture determinism. The
	// forgery it would defend against is closed structurally instead:
	// promptguard.Neutralize breaks a marker inside the payload, guessable id
	// or not.
	classifyMarkerID = "audit"

	// classifyMarkerKind is the rendered kind attribute of the marker.
	classifyMarkerKind = "block"

	// classifyTitleLabel keeps the German label of the pre-hardening prompt so
	// the wording the model was tuned on is unchanged; only its POSITION moves
	// (inside the block, where foreign text belongs).
	classifyTitleLabel = "Titel: "
)

// classifyMinContentRunes is the least content a block the budget cuts keeps
// before the marker; below it the audit is not asked (ErrClassifyNoRoom). The
// floor the synthesis pass keeps, marker included (minSourceContentRunes):
// the marker counted in runes, as the floor is (#745), not in bytes, which
// gives the same number only while the marker is ASCII.
var classifyMinContentRunes = minSourceContentRunes - utf8.RuneCountInString(classifyTruncSuffix)

// buildClassifyUser assembles the user message for one audit question.
//
// Shape: the code-generated question, the code separator, then EXACTLY ONE
// guarded block carrying every byte of foreign text — title and content alike.
// Before H8 this was a raw concat (design 04 §2.3-a): the separator
// "\n\n---\n\nTitel: " is trivially reproducible inside a 50 KB content, and a
// forged second section was indistinguishable from the real one to the model.
// It is not the separator that changed, it is WHERE the foreign text sits: the
// separator stays outside the marker, so a copy of it inside the payload is
// data instead of structure.
//
// Order is load-bearing twice over:
//
//   - truncate BEFORE the block is built: the cut is a prefix of the
//     original text, and the budget measures the block it is rendered in
//     (classifyPrompt);
//   - Neutralize runs LAST over the assembled payload (inside Wrap), so no
//     later step can rejoin a broken control token across a cut or a suffix.
//
// No nonce and no Rule() sentence here: one foreign block, no boundary
// semantics for the model to verify (design 04 §4.3). Whether the three
// one-block pipelines get a nonce anyway is decision §8-E2, not this wave.
//
// "" when the block does not fit the budget (classifyPrompt).
func buildClassifyUser(question, title, content string) string {
	user, _ := classifyPrompt(question, title, content)
	return user
}

// classifyPrompt is buildClassifyUser with the verdict of its budget pass.
//
// THE BUDGET MEASURES THE PROMPT AS IT IS SENT (#733). The content is shown
// at ClassifyContentLimit runes, and the whole prompt (system prompt,
// question, the block as Wrap renders it) is held to BudgetClassifyAudit by
// promptguard.Fit. A cap of raw runes let the block render up to half as
// long again: Neutralize breaks every "<|" with a CGJ, so 8 000 runes of
// ChatML openers rendered 12 166 runes of user prompt against a budget of
// 12 000. Text without marker tokens is never cut by the budget at the cap
// (8 470 runes in all with the system prompt); a title the budget cannot hold
// beside classifyMinContentRunes of content leaves no block ("").
func classifyPrompt(question, title, content string) (string, promptguard.Report) {
	render := func(text string) string {
		return promptguard.Wrap(classifyMarkerID, classifyMarkerKind, classifyTitleLabel+title+"\n\n"+text)
	}
	head := question + classifySeparator
	fixed := utf8.RuneCountInString(classifySystemPrompt) + utf8.RuneCountInString(head)
	fitted, rep := promptguard.Fit(fixed, []promptguard.Item{{
		Ref:    "block",
		Shown:  util.TruncateRunesWithSuffix(content, classifyTruncSuffix, ClassifyContentLimit),
		Source: content,
		Render: render,
		Marker: classifyTruncSuffix,
		Floor:  classifyMinContentRunes,
	}}, promptguard.BudgetClassifyAudit)
	if rep.Err != nil || fitted[0].Dropped {
		return "", rep
	}
	return head + render(fitted[0].Text), rep
}

// ClassifyBlockBool asks ONE audit question about one block over the classify
// chain. required is ALWAYS credentials: the prompt carries unclassified
// block content, which is potential credentials by definition — no floor
// lookup, no trust shortcut. LocalOnly drops external rows even if a psql
// edit smuggled one past the 422 validation (defense in depth). scope is the
// block's scope, the scope of the call archive's row (#680). windowFallback
// is pool.external_num_ctx_fallback (ChainCall.WindowFallback).
func ClassifyBlockBool(ctx context.Context, db *pgxpool.Pool, bpool *backends.Pool,
	question, title, content, blockID, scope string, windowFallback int, adm Admission,
) (bool, error) {
	user, budget := classifyPrompt(question, title, content)
	if user == "" {
		slog.Warn("sensitivity audit: the block does not fit the prompt budget, no verdict",
			"block_id", blockID, "title_runes", utf8.RuneCountInString(title), "budget", promptguard.BudgetClassifyAudit)
		return false, ErrClassifyNoRoom
	}
	// TENANT-DECISION(classify-attribution): no APIKeyID set — the only caller
	// is the scheduler sensitivity-audit (events/scheduler.go:190), a background
	// job with no request-bound key. Leaving it "" keeps the row NULL, the same
	// background invariant as Dream/backfill (design/04 §4.3/§7 W3 lists classify
	// among the chain sites, but its sole caller is background, not foreground).
	resp, err := ChainCall{
		Pool:       bpool,
		Role:       backends.RoleClassify,
		Required:   backends.SensCredentials,
		LocalOnly:  true,
		Pipeline:   "sensitivity-audit",
		Prompt:     promptClassify,
		System:     classifySystemPrompt,
		User:       user,
		Opts:       ClassifyOptions(0),
		Format:     "json",
		DefTimeout: ClassifyTimeout,
		BlockIDs:   []string{blockID},
		// The row's sensitivity is the chain's credentials (above): the
		// block is unclassified, its content may be anything.
		Archive: &Archive{Inputs: classifyInputs{Question: question, Title: title, Content: content},
			Scopes: []string{scope}},
		Budget:         budget,
		WindowFallback: windowFallback,
	}.Do(ctx, db, adm)
	if errors.Is(err, ErrPromptOverWindow) {
		slog.Warn("sensitivity audit: no classify row's window holds the block, no verdict",
			"block_id", blockID, "prompt_runes", budget.Runes, "largest_window", OverWindow(err))
		return false, ErrClassifyNoRoom
	}
	if err != nil {
		return false, err
	}
	return ParseClassifyAnswer(resp.Message.Content)
}
