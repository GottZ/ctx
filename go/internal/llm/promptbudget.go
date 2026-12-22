package llm

import (
	"log/slog"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/promptguard"
)

// The window half of a prompt budget outside the synthesis (#745). The
// synthesis resolves its chain, derives the budget from it and then builds
// the prompt (Synthesize). Every other pipeline builds its prompt first, and
// the call resolves the chain: until #745 only the pipeline's constant
// ceiling held the prompt, and a row whose window is smaller than the ceiling
// was sent a prompt it cannot hold. PromptRows reads the windows of the rows
// the call will walk before the prompt is built; a prompt that is sent whole
// or not at all leaves the rows that cannot hold it out of the walk
// (ChainCall.Whole).

// PromptRows are the rows a call may walk, as its own chain resolution will
// find them: the fields are the ones ChainCall and dream.Router resolve with.
type PromptRows struct {
	Pool     *backends.Pool
	Role     string
	Required backends.Sensitivity
	Tenant   string
	// LocalOnly leaves external rows out, as ChainCall.LocalOnly does.
	LocalOnly bool
	// WindowFallback is pool.external_num_ctx_fallback of the caller's
	// configuration: the window a row counts with that declares none (0: such
	// a row says nothing about the budget, promptguard.WindowBudget).
	WindowFallback int
}

// Budget is the rune budget of the call's prompt: the pipeline's ceiling,
// lowered to what the smallest declared window of the rows holds.
//
// It reads the pool once, before the prompt is built, and the call resolves
// its chain again: a reload between the two can bring in a row with a smaller
// window, whose engine then answers for a prompt over its window, as every
// row's did before the budget knew one. A tenant quota that drops external
// rows (GateQuota) is not asked: their windows then lower the budget of a
// prompt they are not sent.
func (r PromptRows) Budget(ceiling int) int {
	if r.Pool == nil {
		return ceiling
	}
	var windows []int
	for _, b := range r.Pool.ChainRows(r.Role, r.Required, r.Tenant) {
		// A walk passes a row without a model for the role over.
		if b.ModelFor(r.Role).Model == "" || (r.LocalOnly && b.Locality == backends.LocalityExternal) {
			continue
		}
		windows = append(windows, b.NumCtx)
	}
	return promptguard.WindowBudget(windows, r.WindowFallback, ceiling)
}

// rowsHolding leaves out of a resolved chain the rows whose window cannot
// hold the prompt they would get (runes renders it per row: a row's variant
// has a system prompt of its own), at the ratio every prompt budget converts
// with. A row that declares no window counts with fallback, and without one
// it stays: nothing says it cannot. No row left is a WindowError over
// ErrPromptOverWindow that names the largest window the prompt does not fit.
func rowsHolding(chain []backends.Backend, role string, fallback int, runes func(*backends.Backend) int) ([]backends.Backend, error) {
	kept := chain[:0:0]
	largest := 0
	for i := range chain {
		b := &chain[i]
		w := b.NumCtx
		if w <= 0 {
			w = fallback
		}
		if n := runes(b); w > 0 && n > promptguard.RuneBudget(w) {
			slog.Info("llm: the prompt does not fit a row's window, the row is left out of this call",
				"role", role, "backend", b.Name, "window", w, "prompt_runes", n)
			largest = max(largest, w)
			continue
		}
		kept = append(kept, *b)
	}
	if len(kept) == 0 {
		return nil, &WindowError{Window: largest, Err: ErrPromptOverWindow}
	}
	return kept, nil
}
