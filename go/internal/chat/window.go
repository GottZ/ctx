package chat

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
)

// The turn's prompt and the window of the row that gets it (#745).
//
// webchat.tool_result_max_chars bounds one ctx_get window and
// webchat.history_budget_chars the stored history a turn starts with; the
// tool results the turn itself gathers were in no budget, and neither knew a
// window. fitWindow holds the messages of one run to what the window of ITS
// row holds beside the answer and the tool definitions. Per row, not per
// chain, and the rows that hold the turn whole are asked first (wholeFirst): a
// turn is cut only for a row that is asked because no healthy row holds it
// whole, or after those that do have failed.

// cutMarker ends a tool result fitWindow cut.
const cutMarker = "… [cut: the rest does not fit this model's context window]"

// windowBudget is the most runes the messages of a run on row b may carry:
// what its window holds, at the ratio every prompt budget converts with,
// beside the answer (the output bound the run sends, a cap the row pins in
// its extra_body included: an engine counts both against the window) and the
// tool definitions the run sends. The answer reserves half the window at
// most. 0 = no budget: the row declares no window and the operator no
// fallback.
func (e *Engine) windowBudget(b *backends.Backend, opts llm.Options, tools []llm.ToolDef) int {
	opts.CapLocked = true // the harness owns the limit, not the row's params (chatOptions)
	limit := max(opts.NumPredict, llm.OutputCapFor(b, backends.RoleChat, opts))
	w := b.NumCtx
	if w <= 0 {
		w = e.cfg.WindowFallback
	}
	if w <= 0 {
		return 0
	}
	budget := promptguard.RuneBudget(w - min(limit, w/2))
	if len(tools) > 0 {
		if raw, err := json.Marshal(tools); err == nil {
			budget -= utf8.RuneCount(raw)
		}
	}
	return max(budget, 1)
}

// rowKey names a row of a chain.
type rowKey struct{ id, name string }

func keyOf(b *backends.Backend) rowKey { return rowKey{b.ID, b.Name} }

// wholeFirst moves the rows of chain whose window holds msgs whole before the
// ones they would be cut for, within the cooldown state the chain is sorted
// by and otherwise in its order, and returns the first kind. Without it a
// small row at the head of the chain answers on a part of the conversation
// while the row behind it holds all of it; before the turn knew a window, the
// small row's engine refused and the walk went on to that one.
func (e *Engine) wholeFirst(chain []backends.Backend, msgs []llm.ChatMsg, toolsEnabled, closing bool, budgetLeft int) map[rowKey]bool {
	runes := 0
	for _, m := range msgs {
		runes += messageRunes(m)
	}
	whole := make(map[rowKey]bool, len(chain))
	for i := range chain {
		b := &chain[i]
		limit, _ := e.budgetFor(*b, budgetLeft, 0)
		tools, _, _ := e.toolsFor(b, toolsEnabled, closing)
		budget := e.windowBudget(b, e.chatOptions(*b, limit), tools)
		whole[keyOf(b)] = budget == 0 || runes <= budget
	}
	place := func(b *backends.Backend) int {
		n := 0
		if b.Route.Cooled {
			n = 2
		}
		if !whole[keyOf(b)] {
			n++
		}
		return n
	}
	slices.SortStableFunc(chain, func(a, b backends.Backend) int { return place(&a) - place(&b) })
	return whole
}

// ownMessage is the index of the turn's own user message in msgs: the last
// message of its history window, which RunTurn put behind the system prompt;
// outside a turn the last user message.
func ownMessage(ctx context.Context, msgs []llm.ChatMsg) int {
	if ta := turnArchiveFrom(ctx); ta != nil {
		return min(ta.histWire, len(msgs)-1)
	}
	for i := len(msgs) - 1; i > 0; i-- {
		if msgs[i].Role == "user" {
			return i
		}
	}
	return 0
}

// fitRow is fitWindow for a run on row b, with its log line. own is the index
// of the turn's own user message in msgs.
func (e *Engine) fitRow(b *backends.Backend, msgs []llm.ChatMsg, own int, opts llm.Options, tools []llm.ToolDef, sessID string, iter int) ([]llm.ChatMsg, promptguard.Report) {
	budget := e.windowBudget(b, opts, tools)
	if budget == 0 {
		return msgs, promptguard.Report{}
	}
	out, rep := fitWindow(msgs, own, budget)
	switch {
	case rep.Err != nil:
		slog.Warn("chat: the turn's messages do not fit the row's window with everything cut that can be, sent that way",
			"session", sessID, "iteration", iter, "backend", b.Name, "window", b.NumCtx, "budget", budget, "runes", rep.Runes,
			"truncated", rep.Truncated, "left_out", rep.Dropped)
	case rep.Cut():
		slog.Warn("chat: the turn's messages are cut to the row's window",
			"session", sessID, "iteration", iter, "backend", b.Name, "window", b.NumCtx, "budget", budget,
			"truncated", rep.Truncated, "left_out", rep.Dropped)
	}
	return out, rep
}

// fitWindow holds msgs to budget runes. It is a pure function of its
// arguments: the call archive keeps them and renders a cut call again
// (chatInputs.WindowBudget).
//
// What is given up, in this order: the tool results of the stored history,
// the oldest first; the oldest turns of the history, whole; the tool results
// of this turn, the oldest first. The system prompt, the turn's own user
// message (msgs[own]) and the model's tool calls are never cut, and no tool
// message goes missing beside the call it answers: a result without room
// keeps its marker. Messages that do not fit with all of that cut come back
// cut all the same, with Report.Err set: the ratio of the budget is the
// densest text measured, so the row's engine may still take them, and it is
// asked for the shortest prompt there is.
//
// Report counts the results cut (Truncated) and what is left out (Dropped):
// results, history messages, and the ProviderBlocks of a message. A changed
// prompt carries none of those: the anthropic wire accepts a thinking block
// only behind the messages it was produced under, and a request without any
// stays valid (llm.ChatMsg).
func fitWindow(msgs []llm.ChatMsg, own, budget int) ([]llm.ChatMsg, promptguard.Report) {
	total := 0
	for _, m := range msgs {
		total += messageRunes(m)
	}
	if total <= budget {
		return msgs, promptguard.Report{Budget: budget, Runes: total}
	}
	first := 0
	if len(msgs) > 0 && msgs[0].Role == "system" {
		first = 1
	}
	out, rep := msgs, promptguard.Report{Budget: budget, Runes: total, Err: promptguard.ErrRuleOverBudget}
	for from := first; rep.Err != nil && from <= own && from < len(msgs); from = nextUser(msgs, from, own) {
		end := own
		if from == own {
			end = len(msgs)
		}
		out, rep = cutToolResults(msgs, first, from, end, budget)
		rep.Dropped += from - first
	}
	return out, rep
}

// nextUser is the index of the next user message after from, own at the
// latest; past own once from is own.
func nextUser(msgs []llm.ChatMsg, from, own int) int {
	for i := from + 1; i < own; i++ {
		if msgs[i].Role == "user" {
			return i
		}
	}
	return max(own, from+1)
}

// cutToolResults fits msgs[:first] and msgs[from:] by cutting the tool
// results in msgs[from:end], the oldest first, each to what the others leave
// it and at most down to its marker; Report.Err is ErrRuleOverBudget when that
// is not enough. The text of a result is what the prompt carries (the executor
// guarded and encoded it), so its runes are its rendering.
func cutToolResults(msgs []llm.ChatMsg, first, from, end, budget int) ([]llm.ChatMsg, promptguard.Report) {
	out := append(append(make([]llm.ChatMsg, 0, len(msgs)), msgs[:first]...), msgs[from:]...)
	rep := promptguard.Report{Budget: budget}
	for i := range out {
		if out[i].ProviderBlocks != nil {
			out[i].ProviderBlocks = nil
			rep.Dropped++
		}
		rep.Runes += messageRunes(out[i])
	}
	marker := utf8.RuneCountInString(cutMarker)
	for i := first; i < first+end-from && rep.Runes > budget; i++ {
		runes := []rune(out[i].Content)
		if out[i].Role != "tool" || len(runes) <= marker {
			continue
		}
		keep := max(len(runes)-(rep.Runes-budget)-marker, 0)
		out[i].Content = string(runes[:keep]) + cutMarker
		rep.Runes -= len(runes) - keep - marker
		if keep == 0 {
			rep.Dropped++
		} else {
			rep.Truncated++
		}
	}
	if rep.Runes > budget {
		rep.Err = promptguard.ErrRuleOverBudget
	}
	return out, rep
}

// messageRunes is what a message carries into the prompt: its text and its
// tool calls, or the provider's own blocks where it replays them (they hold
// both, and the thinking).
func messageRunes(m llm.ChatMsg) int {
	if len(m.ProviderBlocks) > 0 {
		n := 0
		for _, b := range m.ProviderBlocks {
			n += utf8.RuneCount(b)
		}
		return n
	}
	n := utf8.RuneCountInString(m.Content)
	for _, c := range m.ToolCalls {
		n += utf8.RuneCountInString(c.Function.Name) + utf8.RuneCount(c.Function.Arguments)
	}
	return n
}
