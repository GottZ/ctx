package llm

import (
	"log/slog"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/promptguard"
)

// The window half of a prompt budget outside the synthesis (#745). The
// synthesis resolves its chain, derives the budget from it and then builds
// the prompt (Synthesize). Every other pipeline builds its prompt first, and
// the call resolves the chain: until #745 only the pipeline's constant
// ceiling held the prompt, and a row whose window is smaller than the ceiling
// was sent a prompt it cannot hold. Two steps now:
//
//   - PromptRows reads the windows of the rows the call will walk before the
//     prompt is built, and the prompt is held to the largest of them;
//   - the call leaves out of its walk the rows whose window does not hold the
//     prompt that was built (HoldingRows: ChainCall.Do, dream.Router).
//
// So the row that can show the most decides what a prompt shows, and a small
// row beside it serves the prompts it holds. A prompt without a part a pass
// may cut (a question that is translated, a block that is audited) needs the
// second step alone.

// PromptRows are the rows a call may walk, as its own chain resolution will
// find them: the fields are the ones ChainCall and dream.Router resolve with.
type PromptRows struct {
	Pool     *backends.Pool
	Role     string
	Required backends.Sensitivity
	Tenant   string
	// LocalOnly leaves external rows out, as ChainCall.LocalOnly does.
	LocalOnly bool
	// Quota and QuotaScope are ChainCall's: a tenant whose external budget is
	// spent gets its prompt for the rows that are left.
	Quota      *backends.QuotaAccountant
	QuotaScope string
	// WindowFallback is pool.external_num_ctx_fallback of the caller's
	// configuration: the window a row counts with that declares none (0: the
	// ceiling stands beside such a row, promptguard.WindowBudget).
	WindowFallback int
}

// Budget is the rune budget of the call's prompt: the pipeline's ceiling,
// lowered to what the largest window of the rows holds.
//
// It reads the pool once, before the prompt is built, and the call resolves
// its chain again: a reload between the two can take the largest row away.
// The call then leaves out the rows that do not hold the prompt, and ends
// without one like a call whose rows are all out.
func (r PromptRows) Budget(ceiling int) int {
	if r.Pool == nil {
		return ceiling
	}
	rows := r.Pool.ChainRows(r.Role, r.Required, r.Tenant)
	// A refusal of the quota is the call's own answer (ChainCall.Do).
	if gated, err := GateQuota(r.Quota, r.QuotaScope, rows, r.Role, r.Required); err == nil {
		rows = gated
	}
	var windows []int
	for _, b := range rows {
		// A walk passes a row without a model for the role over.
		if b.ModelFor(r.Role).Model == "" || (r.LocalOnly && b.Locality == backends.LocalityExternal) {
			continue
		}
		windows = append(windows, b.NumCtx)
	}
	return promptguard.WindowBudget(windows, r.WindowFallback, ceiling)
}

// HoldingRows are the rows of a resolved chain whose window holds the prompt
// they would be sent (system and user, or the row's variant of them), at the
// ratio every prompt budget converts with. A row that declares no window
// counts with fallback, and without one it stays: nothing says it cannot. No
// row left is a WindowError over ErrPromptOverWindow that names the largest
// window the prompt does not fit.
func HoldingRows(chain []backends.Backend, role string, fallback int, system, user string, variants *PromptVariants) ([]backends.Backend, error) {
	kept := chain[:0:0]
	largest := 0
	for i := range chain {
		b := &chain[i]
		w := b.NumCtx
		if w <= 0 {
			w = fallback
		}
		sys, usr, _ := variants.pick(b.ModelFor(role), system, user)
		if n := utf8.RuneCountInString(sys) + utf8.RuneCountInString(usr); w > 0 && n > promptguard.RuneBudget(w) {
			slog.Info("llm: the prompt does not fit a row's window, the row is left out of this call",
				"role", role, "backend", b.Name, "window", w, "prompt_runes", n)
			largest = max(largest, w)
			continue
		}
		kept = append(kept, *b)
	}
	if len(kept) == 0 && len(chain) > 0 {
		return nil, &WindowError{Window: largest, Err: ErrPromptOverWindow}
	}
	return kept, nil
}
