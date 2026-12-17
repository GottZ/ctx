package blocktype

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/GottZ/ctx/internal/rrf"
)

// Set is an immutable snapshot of one resolved type namespace (analogous to
// *config.Config). Consumers take ONE Set per operation (request, guard
// batch, dream cycle, digest run) and must not mutate returned slices —
// they are shared with every other holder of the same generation.
type Set struct {
	policies    map[string]Policy
	defaultName string

	// Precomputed, name-sorted policy slices — the hot-path accessors return
	// them without allocation.
	visible        []string // retrieval ∈ {full-pass, damped, aggregate-to-parent}
	guardCheck     []string // guard.check
	guardCandidate []string // guard.candidate
	dreamLinkable  []string // dream.linkable
	digestTypes    []string // digest.include
	overviewTypes  []string // overview.include
	aggregate      []string // retrieval == aggregate-to-parent
	untrusted      []string // retrieval.untrusted (foreign-text framing, W02-4)
	damped         []dampedEntry
	classifyOrder  []Policy // sorted by (priority, name)
	classifyFlags  []string // distinct classify.metadata_flags, in classify order
	// structuralClasses is the sorted DISTINCT union of every type's
	// structural_link_classes — the request-snapshot vocabulary for the
	// link_class partition (GB5, design/02 §4.2/§4.5).
	structuralClasses []string
	// guard is the serving model the guard thresholds resolve for
	// (BindGuard, migration 202); zero = none named, as before.
	guard GuardBinding
}

// dampedEntry holds the per-type damping data for DampedTypesFor. Matching
// runs through rrf.MatchesAny — ONE engine for read-side intent lift and
// write-side classification (T4, design/01 §4.5 dual-use decoupling).
type dampedEntry struct {
	name     string
	factor   float64
	patterns []string
}

// NewSet builds an immutable Set from decoded policies. It requires at least
// one policy and exactly one default (the classifier fallback; the 072
// partial unique index guarantees ≤1 per scope in the DB — 0 or 2 after a
// merge is a corrupt-config event and fails loudly).
func NewSet(policies []Policy) (*Set, error) {
	if len(policies) == 0 {
		return nil, fmt.Errorf("blocktype: empty policy set")
	}
	s := &Set{policies: make(map[string]Policy, len(policies))}
	for _, p := range policies {
		if _, dup := s.policies[p.Name]; dup {
			return nil, fmt.Errorf("blocktype: duplicate policy name %q", p.Name)
		}
		s.policies[p.Name] = p
		if p.IsDefault {
			if s.defaultName != "" {
				return nil, fmt.Errorf("blocktype: multiple default types (%q, %q)", s.defaultName, p.Name)
			}
			s.defaultName = p.Name
		}
	}
	if s.defaultName == "" {
		return nil, fmt.Errorf("blocktype: no default type in set")
	}

	names := make([]string, 0, len(s.policies))
	for n := range s.policies {
		names = append(names, n)
	}
	sort.Strings(names)

	structSet := map[string]bool{}
	for _, n := range names {
		p := s.policies[n]
		for _, c := range p.StructuralLinkClasses {
			// Defense-in-depth (split precedence, design/01 §4.6(b)): a dream
			// name can never route into the structural vocabulary. DecodePolicy
			// already rejects reserved names (GA6) — this arm only matters for
			// a hypothetical decode-bypass and is deliberately silent (the
			// loud path is the GA7 tenant-fallback warn).
			if slices.Contains(reservedGraphClasses, c) {
				continue
			}
			structSet[c] = true
		}
		switch p.Retrieval.Kind {
		case RetrievalFullPass, RetrievalDamped, RetrievalAggregateToParent:
			s.visible = append(s.visible, n)
		}
		if p.Retrieval.Kind == RetrievalDamped {
			s.damped = append(s.damped, dampedEntry{name: n, factor: p.Retrieval.DampingFactor, patterns: p.Retrieval.IntentPatterns})
		}
		if p.Retrieval.Kind == RetrievalAggregateToParent {
			s.aggregate = append(s.aggregate, n)
		}
		if p.Retrieval.Untrusted {
			s.untrusted = append(s.untrusted, n)
		}
		if p.Guard.Check {
			s.guardCheck = append(s.guardCheck, n)
		}
		if p.Guard.Candidate {
			s.guardCandidate = append(s.guardCandidate, n)
		}
		if p.Dream.Linkable {
			s.dreamLinkable = append(s.dreamLinkable, n)
		}
		if p.Digest.Include {
			s.digestTypes = append(s.digestTypes, n)
		}
		if p.Overview.Include {
			s.overviewTypes = append(s.overviewTypes, n)
		}
		s.classifyOrder = append(s.classifyOrder, p)
	}
	sort.SliceStable(s.classifyOrder, func(i, j int) bool {
		if s.classifyOrder[i].Classify.Priority != s.classifyOrder[j].Classify.Priority {
			return s.classifyOrder[i].Classify.Priority < s.classifyOrder[j].Classify.Priority
		}
		return s.classifyOrder[i].Name < s.classifyOrder[j].Name
	})
	for _, p := range s.classifyOrder {
		for _, flag := range p.Classify.MetadataFlags {
			if !slices.Contains(s.classifyFlags, flag) {
				s.classifyFlags = append(s.classifyFlags, flag)
			}
		}
	}
	for c := range structSet {
		s.structuralClasses = append(s.structuralClasses, c)
	}
	sort.Strings(s.structuralClasses)
	return s, nil
}

// StructuralClasses returns the sorted distinct union of every registered
// type's structural_link_classes — the accepted structural vocabulary for the
// link_class partition (GB5). Precomputed, no allocation on the hot path.
func (s *Set) StructuralClasses() []string { return s.structuralClasses }

// ClassifyMetadataFlags returns the distinct metadata flag keys of every
// type's classify rules, in classify order: with "source" they are all the
// metadata keys Classify reads (store.ClassifyBlockAfterUpsert writes a
// verdict only while the block still holds those inputs, issue #426).
// Precomputed, no allocation on the hot path.
func (s *Set) ClassifyMetadataFlags() []string { return s.classifyFlags }

// Resolve returns the policy for name. ok=false means the name is not
// registered — callers treat that fail-closed (§5.1: invisible, no
// candidate, no dream, no digest).
func (s *Set) Resolve(name string) (Policy, bool) {
	p, ok := s.policies[name]
	return p, ok
}

// Default returns the is_default policy (seed: knowledge) — the classifier
// fallback when no rule matches.
func (s *Set) Default() Policy {
	return s.policies[s.defaultName]
}

// Names returns all registered type names, sorted. (Orphan sweep + tests.)
func (s *Set) Names() []string {
	names := make([]string, 0, len(s.policies))
	for n := range s.policies {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// VisibleTypes returns the retrieval allowlist: every type whose policy is
// full-pass, damped or aggregate-to-parent. This slice becomes ctx_rrf's
// p_types_visible (T5) — NULL/empty means 0 hits by design (fail-closed).
func (s *Set) VisibleTypes() []string { return s.visible }

// GraphVisible reports whether a block of the given type can be the focus of
// the graph ego route. It is membership in the retrieval allowlist — the very
// list VisibleTypes hands the ego route — so it stays the same list, not just
// the same condition, whatever retrieval kinds are added later. A type that is
// searchable but excluded from retrieval (system-meta, checkpoint, the derived
// layers) is NOT graph-focusable, and the graph UI must not offer a focus link
// for it. Unknown/empty names answer false (fail-closed, byte-identical to
// `type_name = ANY($types)` in hydrateFocus).
func (s *Set) GraphVisible(name string) bool {
	_, found := slices.BinarySearch(s.visible, name)
	return found
}

// DampedTypesFor returns the parallel (types, factors) arrays for the query:
// damped types whose intent patterns do NOT match the query. An intent match
// lifts the type out of the arrays (factor 1.0 downstream) — generalizes the
// former rrf.AuditTrailFactor; matching is rrf.MatchesAny (the shared engine).
func (s *Set) DampedTypesFor(query string) ([]string, []float64) {
	if len(s.damped) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(s.damped))
	factors := make([]float64, 0, len(s.damped))
	for _, d := range s.damped {
		if rrf.MatchesAny(query, d.patterns) {
			continue // intent lift: type leaves the damping arrays
		}
		names = append(names, d.name)
		factors = append(factors, d.factor)
	}
	return names, factors
}

// UntrustedTypes returns the types carrying retrieval.untrusted, sorted —
// the foreign-text classes whose blocks the synthesis prompt frames as
// observation data (W02-4). Derived at NewSet like every other list here;
// callers must not mutate it.
func (s *Set) UntrustedTypes() []string { return s.untrusted }

// IsUntrusted reports whether blocks of this type are foreign text and must be
// framed as observation data in the synthesis prompt. This is the per-source
// lookup behind llm.Source.Untrusted (handler/query.go, step 7).
//
// An unknown name resolves to false, mirroring GuardSameScopeOnly rather than
// the fail-closed visibility line, and the two reasons are different in kind:
// an unregistered name cannot reach a prompt at all (VisibleTypes comes from
// the SAME snapshot, and RRF's allowlist is fail-closed), while the EMPTY name
// is the real caller — a Source built outside the registry path carries no
// type, and defaulting that to true would splice the rule into prompts nothing
// asked to reframe.
//
// M-W2 note: the first half of that argument — "an unregistered name cannot
// reach a prompt at all" — rests on the retrieval allowlist coming from this
// same snapshot. The shadow seam widens that allowlist from the REQUEST, so the
// invariant now holds because gate G4 refuses a name that is not a key of
// s.policies BEFORE any policy is consulted (design/05 §4.2, changelog F-10).
// Without G4 a typo'd shadow type would arrive here as "not untrusted" — the
// fail-open answer to a question the caller had no right to ask.
func (s *Set) IsUntrusted(name string) bool {
	p, ok := s.policies[name]
	return ok && p.Retrieval.Untrusted
}

// IsShadowMeasurable reports whether the type may be named in a `shadow_types`
// measurement request (design/05 §4.2, gate G5). Unknown name ⇒ false, and this
// one is fail-CLOSED on purpose, the opposite decision from IsUntrusted above:
// there the empty name is the real caller, here every caller is a request body
// asking for visibility it does not otherwise have.
//
// Deliberately no precomputed list beside visible/untrusted/…: a set of shadow
// types would be a second thing to keep in sync, and the only consumer is a
// per-name lookup on a request that already failed six other gates if it got
// this far.
func (s *Set) IsShadowMeasurable(name string) bool {
	p, ok := s.policies[name]
	return ok && p.Retrieval.ShadowMeasurable
}

// GuardCheckTypes returns the types whose blocks enter the guard batch.
func (s *Set) GuardCheckTypes() []string { return s.guardCheck }

// GuardCandidateTypes returns the types admissible as guard match candidates.
func (s *Set) GuardCandidateTypes() []string { return s.guardCandidate }

// GuardThresholds resolves the per-type guard thresholds.
//
// On a Set no model is bound to (BindGuard; also a binding without a model:
// no serving pointer) null config fields and unknown names fall back to the
// global 0.98/0.92 defaults — the behaviour before migration 202.
//
// Bound to a model, the thresholds are cosines of that model's space
// (migration 202): the model's calibration answers — its value for the type,
// else its default — and a type's own threshold overrides it only when the
// row was stamped with this model (GuardPolicy.ThresholdsModel), field by
// field. A threshold set under another model, or before any was named, does
// not count: after a cutover the new model's values apply, after a rollback
// the old model's own again, without a write in between. A model without
// calibration resolves to uncalibratedThreshold (GuardCalibrated is false).
func (s *Set) GuardThresholds(name string) (dup, review float64) {
	p, ok := s.policies[name]
	if s.guard.Model == "" {
		dup, review = DefaultThresholdDuplicate, DefaultThresholdReview
		if ok && p.Guard.ThresholdDuplicate != nil {
			dup = *p.Guard.ThresholdDuplicate
		}
		if ok && p.Guard.ThresholdReview != nil {
			review = *p.Guard.ThresholdReview
		}
		return dup, review
	}
	c := s.guard.Calibration
	if c == nil {
		return uncalibratedThreshold, uncalibratedThreshold
	}
	dup, review = c.ThresholdDuplicate, c.ThresholdReview
	if t, has := c.Types[name]; has {
		if t.ThresholdDuplicate != nil {
			dup = *t.ThresholdDuplicate
		}
		if t.ThresholdReview != nil {
			review = *t.ThresholdReview
		}
	}
	if ok && p.Guard.ThresholdsModel == s.guard.Model {
		if p.Guard.ThresholdDuplicate != nil {
			dup = *p.Guard.ThresholdDuplicate
		}
		if p.Guard.ThresholdReview != nil {
			review = *p.Guard.ThresholdReview
		}
	}
	return dup, review
}

// GuardMode resolves the per-type guard persist mode for a near_duplicate
// finding (GuardModeArchive | GuardModeFlag). Unknown names fall back to the
// archive bestand (design/02 §4.7). guard.go passes the resolved mode into
// applyDecision so a flag-mode type is NEVER auto-archived.
func (s *Set) GuardMode(name string) string {
	p, ok := s.policies[name]
	if !ok {
		return GuardModeArchive
	}
	return p.Guard.Mode
}

// GuardSameScopeOnly reports whether the type's guard candidate set is
// restricted to the checked block's own scope (guard.candidates=same-scope).
// Unknown names fall back to false (cross-scope bestand). guard.go passes the
// resolved value EXPLICITLY as p_same_scope_only at the ctx_guard_check call
// site — never relying on the SQL default (design/02 §4.7/§5.3).
func (s *Set) GuardSameScopeOnly(name string) bool {
	p, ok := s.policies[name]
	if !ok {
		return false
	}
	return p.Guard.Candidates == GuardCandidatesSameScope
}

// ParentMode resolves the type's parent.mode (ParentModeNone|Optional|Required,
// unlocked in Achse 02 Welle I-D). Unknown names and the zero value fall back to
// ParentModeNone (no parent).
//
// The CLAIM CHAIN consults it (T02-11, design/02 §8 E02-4):
// handler.parentRequiredReject — the fourth gate of handler.claimReject in
// stage_gates.go — refuses a CLIENT-NAMED type with parent.mode=required unless
// the write CARRIES a parent. Exactly one surface can (REST /api/store's
// parent_id, NZ-3 point 8); on both MCP store arms, on manage-update and on the
// confirm of a staged card the refusal stays total, because their shapes have no
// parent field; so on the MCP update tool, which carries a `type` since issue
// #203 and no parent. (The chat stage runner and /api/ingest reach the same
// function but pass no type at all, so the gate is inert there — a write
// without a `type` is untouched everywhere.) parent.mode=required
// therefore means what it says: a block of that type is never CREATED orphaned
// through a generic write (orphan prevention, design/01 §9.1a). Until T02-11
// this method had ZERO production callers and the promise was configuration
// without a mechanism.
//
// The parent-bearing path is the type's own domain path and does NOT run that
// chain: for `comment`, store.InsertCommentBlock, which mandates parent_id
// itself (store.ErrCommentParentRequired) and stays the first refusal there.
func (s *Set) ParentMode(name string) string {
	p, ok := s.policies[name]
	if !ok || p.Parent.Mode == "" {
		return ParentModeNone
	}
	return p.Parent.Mode
}

// DreamLinkableTypes returns the types admitted to the dream loop — BOTH
// sides: pick eligibility and candidate/target sieve (§3.3 R1).
func (s *Set) DreamLinkableTypes() []string { return s.dreamLinkable }

// DigestTypes returns the types included in the topic-map source.
func (s *Set) DigestTypes() []string { return s.digestTypes }

// OverviewTypes returns the types included in the overview clustering.
func (s *Set) OverviewTypes() []string { return s.overviewTypes }

// AggregateTypes returns the types with retrieval=aggregate-to-parent — the
// input to the WF T11 query-handler fold (QueryHandler.foldAggregates). NOT
// empty on the builtin set: the comment type carries
// RetrievalAggregateToParent since the I-E era (builtin.go, migration 085
// flipped it from retrieval=excluded). What keeps the fold a zero-DB no-op is
// therefore the corpus, not the type list — it stays still only while no
// aggregate-typed block exists in the queried scope, and starts folding the
// moment one is written.
func (s *Set) AggregateTypes() []string { return s.aggregate }

// Classify runs every type's classify rules in (priority, name) order,
// first match wins. No match returns the default type name with
// matched=false. Semantics mirror the pre-T4 store.ClassifyBlockAfterUpsert
// decision tree (metadata flag → source prefix → title pattern, per type) —
// pinned by the T4 golden corpus (store/classify_golden_test.go) that was
// generated against the old tree BEFORE it was replaced.
//
// Source prefixes match as PROPER prefixes: the source must carry a payload
// after the prefix (old tree: len(src) > 6 && src[:6] == "dream-" — a source
// that IS the bare prefix, e.g. exactly "dream-", never matched and still
// does not). Title patterns run through rrf.MatchesAny (shared engine, §4.5).
func (s *Set) Classify(title string, metadata map[string]any) (string, bool) {
	source, _ := metadata["source"].(string)
	for _, p := range s.classifyOrder {
		for _, flag := range p.Classify.MetadataFlags {
			if v, ok := metadata[flag].(bool); ok && v {
				return p.Name, true
			}
		}
		for _, prefix := range p.Classify.SourcePrefixes {
			if prefix != "" && len(source) > len(prefix) && strings.HasPrefix(source, prefix) {
				return p.Name, true
			}
		}
		if rrf.MatchesAny(title, p.Classify.TitlePatterns) {
			return p.Name, true
		}
	}
	return s.defaultName, false
}
