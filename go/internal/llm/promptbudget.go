package llm

import (
	"log/slog"
	"slices"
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
// row beside it serves the prompts it holds. A row in cooldown decides only
// where every row is, or where the pipeline would rather wait for it
// (PromptRows.AwaitCooled). A prompt without a part a pass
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
	// AwaitCooled counts a row in cooldown like any other. Without it such a
	// row counts only where every row is in cooldown: the walk asks it last,
	// and a prompt built for it would keep the healthy smaller row from being
	// asked at all. With it the prompt keeps the length of the largest row,
	// and a call that finds that row still failing fails like any other: for
	// a pipeline whose answer stands for long (the dream's links, the guard's
	// verdict), a run that comes back beats a decision on less.
	AwaitCooled bool
}

// Budget is the rune budget of the call's prompt: the pipeline's ceiling,
// lowered to what the largest window of the rows holds (AwaitCooled: which of
// them count).
//
// It reads the pool once, before the prompt is built, and the call resolves
// its chain again: a reload between the two can take the largest row away.
// The call then leaves out the rows that do not hold the prompt, and ends
// without one like a call whose rows are all out.
func (r PromptRows) Budget(ceiling int) int {
	if r.Pool == nil {
		return ceiling
	}
	var windows, cooled []int
	for _, b := range r.rows() {
		if b.Route.Cooled && !r.AwaitCooled {
			cooled = append(cooled, b.NumCtx)
			continue
		}
		windows = append(windows, b.NumCtx)
	}
	if len(windows) == 0 {
		windows = cooled
	}
	return promptguard.WindowBudget(windows, r.WindowFallback, ceiling)
}

// Sent are the renderings of a prompt the rows of the call would be sent, by
// the variant's name ("" for system and user themselves): each row's own, and
// none of a row whose window does not hold it (HoldingRows). For a pipeline
// that has to know what every rendering it sends shows.
func (r PromptRows) Sent(system, user string, variants *PromptVariants) []string {
	if r.Pool == nil {
		return []string{""}
	}
	var names []string
	for _, b := range r.rows() {
		if _, _, holds := rowHolds(&b, r.Role, r.WindowFallback, system, user, variants); holds {
			_, _, name := variants.pick(b.ModelFor(r.Role), system, user)
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// rows are the rows the walk can attempt.
func (r PromptRows) rows() []backends.Backend {
	rows := r.Pool.ChainRows(r.Role, r.Required, r.Tenant)
	// A refusal of the quota is the call's own answer (ChainCall.Do).
	if gated, err := GateQuota(r.Quota, r.QuotaScope, rows, r.Role, r.Required); err == nil {
		rows = gated
	}
	return slices.DeleteFunc(rows, func(b backends.Backend) bool {
		// A walk passes a row without a model for the role over.
		return b.ModelFor(r.Role).Model == "" || (r.LocalOnly && b.Locality == backends.LocalityExternal)
	})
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
		w, n, holds := rowHolds(&chain[i], role, fallback, system, user, variants)
		if !holds {
			slog.Info("llm: the prompt does not fit a row's window, the row is left out of this call",
				"role", role, "backend", chain[i].Name, "window", w, "prompt_runes", n)
			largest = max(largest, w)
			continue
		}
		kept = append(kept, chain[i])
	}
	if len(kept) == 0 && len(chain) > 0 {
		return nil, &WindowError{Window: largest, Err: ErrPromptOverWindow}
	}
	return kept, nil
}

// rowHolds reports whether the window w that b counts with holds the n runes
// of the prompt it would be sent (HoldingRows).
func rowHolds(b *backends.Backend, role string, fallback int, system, user string, variants *PromptVariants) (w, n int, holds bool) {
	if w = b.NumCtx; w <= 0 {
		w = fallback
	}
	system, user, _ = variants.pick(b.ModelFor(role), system, user)
	n = utf8.RuneCountInString(system) + utf8.RuneCountInString(user)
	return w, n, w <= 0 || n <= promptguard.RuneBudget(w)
}
