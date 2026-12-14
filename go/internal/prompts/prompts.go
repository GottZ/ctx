// Package prompts is the identity register of the prompt bodies this tree
// sends to a model: ID -> {Version, Owner}, plus the named variants of a body
// (RegisterVariant: ID, variant -> {Version, Owner}), and nothing else. It holds no
// prompt TEXT (E04-5 option A, design/04 §8): every body stays a constant in
// the package whose parser reads its answer, because the binding between a
// prompt and the code that decodes its output is a compile-time one
// (events/distill_extract.go's DisallowUnknownFields is the sharpest example —
// a body an operator could edit at runtime would leave that parser silently
// empty). What was missing was not a home for the text, it was an ANSWER to
// "which prompt stand produced this context_llm_log row" — thirty days of rows
// and no way to say which of them came from which prompt generation.
//
// Each body declares itself next to its own text:
//
//	var promptClassify = prompts.Register(
//		"llm.classifySystemPrompt", "2026-06-13", "github.com/GottZ/ctx/internal/llm")
//
// and the pipeline that sends it stamps the returned Identity into
// llmlog.Entry.Metadata (prompt_id / prompt_version, jsonb — no migration).
// The ID is <package>.<identifier>, so a row names a place in the tree rather
// than a label someone has to look up; Owner is the full import path, which
// the registry test verifies against the package the Register call lives in.
//
// Registration happens during package initialisation and a duplicate ID
// PANICS: two bodies under one id would make every row carrying it
// unattributable, and a process that cannot say what it sent should not start.
//
// Stdlib-only by construction (the leaf doctrine of design/01; the depguard
// rule that enforces it lands in T06-7): a package that every prompt-carrying
// package imports must not be able to import any of them back.
package prompts

import (
	"fmt"
	"sort"
	"sync"
)

// Identity is what a row can say about the prompt that produced it: which
// body (ID), which generation of it (Version), and which package owns the
// text (Owner, the full import path).
//
// Version is the body's own vocabulary where the code already has one — the
// synthesis pair carries v5.2/v6, the two values config key
// query.prompt_version accepts — and the ISO date of the commit that last
// changed the body text everywhere else. Those dates are AUTHOR dates
// (git log --format=%as), because that is when the wording was written; a
// cherry-pick moves the committer date and would silently renumber a body
// nobody touched. It is a LABEL, not a checksum: the body-hash pin in this
// package's tests is what keeps an edited body from keeping its old version.
//
// Variant names a variant of the body (RegisterVariant): "" for the body
// itself, the one every call sends unless a backend row picks a variant.
type Identity struct {
	ID      string
	Version string
	Owner   string
	Variant string
}

var (
	mu       sync.Mutex
	registry = map[string]Identity{}
	// variants is keyed by body id, then by variant name.
	variants = map[string]map[string]Identity{}
)

// Register records one prompt body and returns its Identity, so the call site
// can keep the value in a package-level var and hand it to the pipeline that
// sends the body.
//
// It panics on an empty field and on a duplicate ID. Both are init-time
// programmer errors — the alternative, a zero Identity travelling into an
// llmlog row, is a row that claims a provenance it does not have.
func Register(id, version, owner string) Identity {
	if id == "" || version == "" || owner == "" {
		panic(fmt.Sprintf("prompts: incomplete registration id=%q version=%q owner=%q", id, version, owner))
	}
	mu.Lock()
	defer mu.Unlock()
	if prev, ok := registry[id]; ok {
		panic(fmt.Sprintf("prompts: duplicate id %q (already registered as version %q by %s)", id, prev.Version, prev.Owner))
	}
	ident := Identity{ID: id, Version: version, Owner: owner}
	registry[id] = ident
	return ident
}

// All returns every registered identity, sorted by ID. The order is fixed so
// a gate can compare two runs, and the slice is a copy: the register is
// written once, during init, and read for the rest of the process.
func All() []Identity {
	mu.Lock()
	defer mu.Unlock()
	out := make([]Identity, 0, len(registry))
	for _, ident := range registry {
		out = append(out, ident)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Lookup returns the identity registered under id.
func Lookup(id string) (Identity, bool) {
	mu.Lock()
	defer mu.Unlock()
	ident, ok := registry[id]
	return ident, ok
}

// RegisterVariant records a named variant of the body registered (or about to
// be registered — init order across files is not this function's business)
// under id: a second text for the same task, measured for something the body
// does not do on some model. A backend row picks it per model_map entry
// (backends.ModelSpec.Prompts, id -> variant), so which model gets which text
// is row data; the code only names what the text does. The body itself stays
// the default every row without a pick gets.
//
// A variant is an identity of its own: its Version dates its own text, and a
// row that sent it says prompt_variant next to prompt_id (llmlog.StampPrompt),
// so a month of rows can be read back per text actually sent.
//
// It panics on an empty field, on a variant name outside [a-z0-9-] (it is a
// JSON key's value an operator types) and on a duplicate (id, variant) — the
// reasons Register gives.
func RegisterVariant(id, variant, version, owner string) Identity {
	if id == "" || variant == "" || version == "" || owner == "" {
		panic(fmt.Sprintf("prompts: incomplete variant registration id=%q variant=%q version=%q owner=%q", id, variant, version, owner))
	}
	for _, r := range variant {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			panic(fmt.Sprintf("prompts: variant name %q of %q: only a-z, 0-9 and -", variant, id))
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if prev, ok := variants[id][variant]; ok {
		panic(fmt.Sprintf("prompts: duplicate variant %q of %q (already registered as version %q by %s)", variant, id, prev.Version, prev.Owner))
	}
	if variants[id] == nil {
		variants[id] = map[string]Identity{}
	}
	ident := Identity{ID: id, Version: version, Owner: owner, Variant: variant}
	variants[id][variant] = ident
	return ident
}

// LookupVariant returns the identity of variant of the body id; false when
// the body has no such variant (or is not registered at all).
func LookupVariant(id, variant string) (Identity, bool) {
	mu.Lock()
	defer mu.Unlock()
	if _, ok := registry[id]; !ok {
		return Identity{}, false
	}
	ident, ok := variants[id][variant]
	return ident, ok
}

// Variants returns the variants of the body id, sorted by name (nil: none).
func Variants(id string) []Identity {
	mu.Lock()
	defer mu.Unlock()
	return sortedVariants(variants[id])
}

// AllVariants returns every registered variant, sorted by body id, then by
// variant name.
func AllVariants() []Identity {
	mu.Lock()
	defer mu.Unlock()
	var out []Identity
	for _, byName := range variants {
		out = append(out, sortedVariants(byName)...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Variant < out[j].Variant
	})
	return out
}

func sortedVariants(byName map[string]Identity) []Identity {
	if len(byName) == 0 {
		return nil
	}
	out := make([]Identity, 0, len(byName))
	for _, ident := range byName {
		out = append(out, ident)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Variant < out[j].Variant })
	return out
}
