package llm

import (
	"slices"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/prompts"
)

// PromptVariants is a call's prompt once per variant of its body
// (prompts.RegisterVariant): the whole system prompt — and, where the user
// prompt depends on it, the user prompt — the call sends to a row whose
// model_map entry picks that variant (backends.ModelSpec.Prompts[ID]).
// ChatChainVia resolves it per attempt, after the row is chosen, exactly like
// the thinking stage (Options.ApplyThinking): a call that falls from a row
// with a variant to a row without one sends that row the call's own prompt,
// built once, byte for byte as before.
//
// The caller renders every variant it carries with the same nonce and the
// same steps as its own prompt — only the body differs — so what decides the
// wording is the row and nothing else. Whatever the caller derives from the
// text it sent (a budget pass, the chunks a prompt kept, the citation ordinals
// of its sources) it reads back per variant through ChatResponse.PromptVariant
// or SentVariant.
type PromptVariants struct {
	// ID is the registry id of the body the call's system prompt is built
	// from (prompts.Identity.ID).
	ID string
	// Systems maps a variant name to the system prompt the call sends with it.
	Systems map[string]string
	// Users maps a variant name to its own user prompt — only for a call whose
	// user prompt is cut to a budget that charges the system prompt (the
	// synthesis, distill) and only where the cut came out different. Absent:
	// the call's user prompt.
	Users map[string]string
	// BlockIDs maps a variant name to the block ids its rendering carries —
	// only for a call whose budget pass can drop a whole block (distill) and
	// only where the variant's pass came out different from the call's
	// (ChainCall.BlockIDs). Absent: the call's ids. The row's ids follow
	// the renderings sent (walkBlockIDs).
	BlockIDs map[string][]string
}

// pick is the prompt an attempt on the row of spec sends: the variant the
// entry picks for v's body, when the call carries it, else the call's own
// prompt (variant ""). A pick the call does not carry — a row written past the
// validation, or a variant this call has no rendering of — gets the call's own
// prompt as well: the body is always a valid answer to the task.
func (v *PromptVariants) pick(spec backends.ModelSpec, system, user string) (string, string, string) {
	if v == nil {
		return system, user, ""
	}
	name, ok := spec.Prompts[v.ID]
	if !ok {
		return system, user, ""
	}
	sys, ok := v.Systems[name]
	if !ok {
		return system, user, ""
	}
	if u, ok := v.Users[name]; ok {
		user = u
	}
	return sys, user, name
}

// RenderVariants is the PromptVariants of the body id whose variant bodies,
// by name, are bodies: each rendered by render — the step that turns the
// body into the call's system prompt (a nonce rule appended, nothing at all).
func RenderVariants(id string, bodies map[string]string, render func(body string) string) *PromptVariants {
	v := &PromptVariants{ID: id, Systems: make(map[string]string, len(bodies))}
	for name, body := range bodies {
		v.Systems[name] = render(body)
	}
	return v
}

// SentVariant is the variant the row-defining attempt of a walk sent — the
// last attempt that reached a row (a no_model pseudo-attempt reached none),
// the same attempt applyDispatchTelemetry defines the row by: the answering
// one on success, the last tried on failure. "" for the body itself and for
// a walk without wire contact.
func SentVariant(attempts []ChainAttempt) string {
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].Class == "no_model" {
			continue
		}
		return attempts[i].PromptVariant
	}
	return ""
}

// StampSentVariant restamps entry for the variant of v's body that the
// row-defining attempt sent (SentVariant): the variant's identity — its name
// and its own version next to the body's id (llmlog.Entry.StampPrompt) — and,
// on a row that carries the bodies, the prompt actually sent. No variant sent,
// or no v: the entry stays as the caller stamped it, byte for byte.
func StampSentVariant(entry *llmlog.Entry, v *PromptVariants, attempts []ChainAttempt) {
	name := SentVariant(attempts)
	if v == nil || name == "" {
		return
	}
	if ident, ok := prompts.LookupVariant(v.ID, name); ok {
		entry.StampPrompt(ident)
	}
	if sys, ok := v.Systems[name]; ok && entry.RequestSystem != "" {
		entry.RequestSystem = sys
	}
	if u, ok := v.Users[name]; ok && entry.RequestUser != "" {
		entry.RequestUser = u
	}
}

// walkBlockIDs are the block ids of a walk's row for a call whose renderings
// can carry different blocks (v.BlockIDs): the row-defining attempt's
// rendering first, in its order, then what only another attempt's rendering
// that reached a row carried — the synthesis's rule (wireBlockIDs). A
// credentials row keeps no prompt text (llmlog.Entry.Slimmed), so the ids are
// its egress trace: they name no block a sent prompt did not carry, and a
// fallback between renderings drops none an earlier attempt sent. body are
// the call's own ids (its body's rendering); without v, or without a variant
// that carries ids of its own, the row gets body, as before.
func walkBlockIDs(body []string, v *PromptVariants, attempts []ChainAttempt) []string {
	if v == nil || len(v.BlockIDs) == 0 {
		return body
	}
	of := func(name string) []string {
		if ids, ok := v.BlockIDs[name]; ok {
			return ids
		}
		return body
	}
	ids := slices.Clone(of(SentVariant(attempts)))
	seen := make(map[string]bool, len(body))
	for _, id := range ids {
		seen[id] = true
	}
	for _, a := range attempts {
		if a.Class == "no_model" {
			continue
		}
		for _, id := range of(a.PromptVariant) {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// SelectedVariants lists, sorted and once each, the variants of the body id
// that the rows of chain pick for role — the variants a walk over chain can
// send. A name the register does not know (a row written past the
// validation) is left out: pick sends the body there.
func SelectedVariants(chain []backends.Backend, role, id string) []string {
	var out []string
	for i := range chain {
		name, ok := chain[i].ModelFor(role).Prompts[id]
		if !ok || slices.Contains(out, name) {
			continue
		}
		if _, known := prompts.LookupVariant(id, name); !known {
			continue
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}
