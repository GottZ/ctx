package dream

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/GottZ/ctx/internal/llm"
)

// Format tokens for parseLinks, persisted in context_llm_log.metadata.parse_format
// to track LLM drift patterns over time. Empty string means "no parseable shape"
// (parse error or empty/sentinel input — distinguishable via the returned error).
const (
	formatArray           = "array"
	formatObject          = "object"
	formatFencedArray     = "fenced-array"
	formatFencedObject    = "fenced-object"
	formatWrapped         = "wrapped"
	formatFencedWrapped   = "fenced-wrapped"
	formatStringMap       = "string-map"
	formatFencedStringMap = "fenced-string-map"

	// formatTailSuffix is appended to the token when the answer carried
	// commentary after its JSON value and the parser dropped it
	// (llm.LeadingJSONValue), e.g. "fenced-array+tail". It keeps such answers
	// countable in parse_format: a model that starts doing this shows up as a
	// drift-form shift instead of disappearing into the plain tokens.
	formatTailSuffix = "+tail"
)

// parseLinks parses the LLM JSON response into Link structs and normalises the
// two identity-bearing fields of every link it returns — see parseLinksRaw for
// the shapes it tolerates and normalizeLinks for what normalisation means.
//
// The split exists so the zero-link contract stays computed on the RAW parse:
// every "entries present, none usable" check inside parseLinksRaw counts what
// the model emitted, and normalisation never adds or removes a link, so the
// error/success verdict is bit-identical to the un-normalised parser.
func parseLinks(raw string) ([]Link, string, error) {
	links, format, err := parseLinksRaw(raw)
	return normalizeLinks(links), format, err
}

// normalizeLinks lower-cases and trims TargetID and Relationship of every link,
// in place. Both fields are matched EXACTLY downstream — filterValidCandidates
// tests TargetID against uuidPattern (lower-case hex only) and against the
// candidate-ID set, and Relationship against validRelationships and the
// per-type write gate, both lower-case keyed — so an upper-cased UUID or a
// capitalised "Topical" from the model parses as a success and is then dropped
// to zero links, which downstream books as a "nothing to link" verdict and
// sends the block into the multi-day inert back-off. That silent loss is the
// bug this closes (issue #27); the string-map form already normalised for the
// same reason (parseStringMapLinks), it just did it alone.
//
// Pure, nil-safe and idempotent — parseWrappedLinks recurses through parseLinks
// (see its array branch), so wrapped links normalise twice, which is a no-op.
// Normalising here rather than per drift form keeps the four remaining forms
// free of the concern and makes a newly added form normalised by construction.
func normalizeLinks(links []Link) []Link {
	for i := range links {
		links[i].TargetID = strings.ToLower(strings.TrimSpace(links[i].TargetID))
		links[i].Relationship = strings.ToLower(strings.TrimSpace(links[i].Relationship))
	}
	return links
}

// parseLinksRaw parses the LLM JSON response into Link structs, verbatim: the
// caller (parseLinks) normalises. Tolerates the drift patterns observed in
// production:
//   - Named-wrapper form (cloud relays, PR #11 review): {"<key>": [ <links> ], ...}
//   - Single flat object form (Welle 49): {"target_id": "...", "type": ..., ...}
//   - Object-map form (audit S25, 2026-05-03): {"<uuid>": {"type": "...", "confidence": <float|string>}, ...}
//   - String-map form (deepseek-v4-flash, PR #12): {"<uuid>": "<type>", ...} — no confidence field
//   - String-encoded confidence labels: "high"|"medium"|"low" → 0.9/0.6/0.3
//
// Commentary after a non-empty JSON value is dropped (llm.LeadingJSONValue) and
// marked in the format token ("+tail"): some models append a "Reasoning"
// section to the link array, fenced or not. The tolerance is deliberately
// narrow — an EMPTY verdict followed by text (`[]`, `{}`, and every other
// shape this parser reads as zero links, such as the lone empty-array wrapper
// `{"relationships": []}`), and a value followed by anything but commentary in
// the sense of llm.LeadingJSONValue (a second JSON value or fence anywhere
// after it, the rest of a list whose opening bracket is missing) stay parse
// errors: the parser does not book links the answer replaced with a second
// value, and an empty verdict does not become "nothing to link" and its inert
// cooldown. A correction written in prose only, without a second JSON value,
// is commentary like any other.
//
// Strips a leading ```json fence if present (43/1481 historical cases). The fence
// presence is detected BEFORE stripping so "fenced-X" / "X" can be distinguished
// in the returned format token.
//
// Returns (links, format, err). format is one of formatArray | formatObject |
// formatWrapped | formatStringMap or their fenced-* variants, with
// formatTailSuffix appended when trailing commentary was dropped;
// empty for empty/sentinel inputs and for parse errors. Map→slice conversion
// sorts by map key for deterministic downstream behavior.
func parseLinksRaw(raw string) ([]Link, string, error) {
	trimmed := strings.TrimSpace(raw)
	wasFenced := strings.HasPrefix(trimmed, "```")
	stripped := llm.StripJSONFence(trimmed)
	body := llm.LeadingJSONValue(stripped)
	links, format, err := parseLinksBody(body, wasFenced)
	if body != stripped && err == nil {
		// Commentary was cut off. An empty verdict in ANY shape this parser
		// reads as one — a lone empty-array wrapper, a whitespace-only array —
		// stays an error here: llm.LeadingJSONValue refuses only the byte
		// forms `[]` and `{}`, and "nothing to link" must not be booked on
		// the strength of an answer that then goes on (PR #603 review).
		if len(links) == 0 {
			return nil, "", fmt.Errorf("parse links: empty verdict (%s) followed by commentary", format)
		}
		format += formatTailSuffix
	}
	return links, format, err
}

// parseLinksBody decodes the unwrapped answer body — fence stripped, trailing
// commentary dropped — in every shape parseLinksRaw documents. wasFenced only
// selects the fenced-* variant of the returned format token.
func parseLinksBody(body string, wasFenced bool) ([]Link, string, error) {
	if body == "" || body == "[]" || body == "{}" {
		return nil, "", nil
	}

	var rawArr []struct {
		TargetID   string          `json:"target_id"`
		Type       string          `json:"type"`
		Confidence json.RawMessage `json:"confidence"`
	}
	arrErr := json.Unmarshal([]byte(body), &rawArr)
	if arrErr == nil {
		out := make([]Link, 0, len(rawArr))
		for _, r := range rawArr {
			conf, floored, ok := confidenceOrFloor(r.Confidence, r.Type)
			if !ok {
				continue
			}
			out = append(out, Link{TargetID: r.TargetID, Relationship: r.Type, Confidence: conf, Floored: floored})
		}
		// Zero-link contract: a non-empty structure that yields no usable link
		// is degenerate output, not a "nothing to link" verdict — surface it as
		// a parse error (transient retry) instead of a success that books the
		// multi-day inert cooldown. The empty-array sentinel returned early.
		if len(rawArr) > 0 && len(out) == 0 {
			return nil, "", fmt.Errorf("parse links: %d array entries, none usable", len(rawArr))
		}
		if wasFenced {
			return out, formatFencedArray, nil
		}
		return out, formatArray, nil
	}

	if strings.HasPrefix(body, "{") {
		// Drift form 0 (cloud relays, PR #11 review) — see parseWrappedLinks.
		if links, ok := parseWrappedLinks(body); ok {
			if wasFenced {
				return links, formatFencedWrapped, nil
			}
			return links, formatWrapped, nil
		}

		// Drift form 1 (Welle-49, qwen3.6:27b via OpenRouter): single flat
		// object with top-level target_id/type/confidence fields. LLM emits
		// this when there's exactly one link instead of wrapping it in an
		// array. Tried before the wrapper-map path below, which would
		// mis-interpret `target_id`/`type`/`confidence` as map-keys pointing
		// at nested structs. The wrapper branch above defers to it by key
		// signature for the same reason.
		var single struct {
			TargetID   string          `json:"target_id"`
			Type       string          `json:"type"`
			Confidence json.RawMessage `json:"confidence"`
		}
		if err := json.Unmarshal([]byte(body), &single); err == nil && single.TargetID != "" && single.Type != "" {
			conf, floored, ok := confidenceOrFloor(single.Confidence, single.Type)
			if !ok {
				// Zero-link contract (see array branch): the model named a link
				// but its confidence is unusable — error (retry), not a silent
				// zero-link success that books the inert cooldown.
				return nil, "", fmt.Errorf("parse links: flat single link with unusable confidence: %w", arrErr)
			}
			return []Link{{TargetID: single.TargetID, Relationship: single.Type, Confidence: conf, Floored: floored}}, formatObject, nil
		}

		// Drift form 2 (Welle-25, qwen3.6:27b ollama): wrapper-map with IDs as
		// keys — see parseObjectMapLinks.
		if links, degenerate, ok := parseObjectMapLinks(body); ok {
			// Zero-link contract (see array branch): covers {"<uuid>": null}
			// and maps whose every entry lost its confidence — error (retry),
			// not inert cooldown. The empty-object sentinel returned early.
			if degenerate {
				return nil, "", fmt.Errorf("parse links: object map entries present, none usable: %w", arrErr)
			}
			if wasFenced {
				return links, formatFencedObject, nil
			}
			return links, formatObject, nil
		}

		// Drift form 3 — see parseStringMapLinks. Distinct format token: the
		// whole point of parse_format telemetry is tracking WHICH drift form a
		// model emits; reusing formatObject (already shared by forms 1 and 2)
		// would make this form invisible in the drift log.
		if links, ok := parseStringMapLinks(body); ok {
			if len(links) == 0 {
				return nil, "", fmt.Errorf("parse links: string map has no uuid→relationship entries (prose or degenerate object): %w", arrErr)
			}
			if wasFenced {
				return links, formatFencedStringMap, nil
			}
			return links, formatStringMap, nil
		}
	}

	return nil, "", fmt.Errorf("parse links: %w", arrErr)
}

// parseStringMapLinks handles drift form 3 (deepseek-v4-flash via opencode.ai,
// 2026-08-01): compact string-map with IDs as keys and the relationship type
// as a bare string value, no confidence field — {"<uuid>": "topical", ...}.
// The model emits this when it collapses the array-of-objects into a terse
// id→type map. Tried after the object-map form, whose struct-valued unmarshal
// fails on the bare-string values and falls through to here.
//
// This shape is maximally ambiguous: ANY flat string→string object matches
// map[string]string, including prose/status envelopes like
// {"reasoning": "the blocks are unrelated"} that MUST stay parse errors
// (transient retry) — accepting them as pseudo-links would read downstream as
// "nothing to link" and book the multi-day inert cooldown the
// parseWrappedLinks constraints exist to prevent. So unlike the other drift
// forms, entries are discriminated HERE: the key must look like a block UUID
// and the value must name a known relationship type (both case-normalised so
// the entry clears filterValidCandidates unchanged). Returns ok=false when
// body is not a flat string map at all; ok=true with an empty slice when it
// is one but no entry qualifies — the caller turns that into the hard parse
// error (this is not a link map).
//
// Confidence is ABSENT: the model named a relationship type but gave no
// strength signal. The parser assigns the built-in write gate of that type
// (defaultGenerating: 0.7; 'recurrent' 0.8) as a provisional value and marks
// the link Floored. The OPERATOR decides what a type-only answer is worth:
// applyLinkFloor (evaluate.go) replaces the provisional value with
// dream.link_floor_confidence (default 0.9 — above the RRF graph-expansion
// retrieval gate graph.min_confidence 0.75, so the edges are retrieval-live;
// a floor below that retrieval gate keeps them write-only until a later cycle
// re-classifies them with a real signal), never below the configured write
// gate of the type (dream.min_confidence_<type>).
func parseStringMapLinks(body string) ([]Link, bool) {
	var strMap map[string]string
	if err := json.Unmarshal([]byte(body), &strMap); err != nil {
		return nil, false
	}
	ids := make([]string, 0, len(strMap))
	for id := range strMap {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Link, 0, len(strMap))
	for _, rawID := range ids {
		id := strings.ToLower(strings.TrimSpace(rawID))
		rel := strings.ToLower(strings.TrimSpace(strMap[rawID]))
		if !uuidPattern.MatchString(id) || !validRelationships[rel] {
			continue
		}
		out = append(out, Link{TargetID: id, Relationship: rel, Confidence: defaultGenerating(rel), Floored: true})
	}
	return out, true
}

// parseWrappedLinks handles drift form 0 (cloud relays via response_format
// json_object, PR #11 review): the OpenAI-style object constraint contradicts
// the prompt's "output a JSON array", and models resolve the conflict by
// wrapping the array under a named key — {"analysis": [...]} (single key) or
// {"reasoning": "prose...", "relationships": [...]} (array plus commentary
// fields). Returns ok=false when body is not such a wrapper, leaving the
// caller on its remaining drift forms. Three hard constraints, each from an
// empirical finding of the PR #11 review:
//
//  1. A top-level `target_id` key means this is drift form 1 (flat single
//     link), whose side arrays (e.g. "evidence") would otherwise be stolen as
//     the link list — 30/30 probes lost the link. Decline outright.
//  2. Keys are scanned in sorted order. Go map iteration is randomised, so an
//     unsorted scan picked a different array per run when several were present
//     (25/30 vs 5/30) — the same reason drift form 2 pins its key order.
//  3. A candidate array only counts when it yields at least one link. An empty
//     or link-less array (a `"warnings": []` sibling was the observed case,
//     28/30 probes returning 0 links) must NOT terminate the scan: reporting
//     success with no links reads downstream as "nothing to link" and books a
//     multi-day dream cooldown on the block, instead of the transient error
//     retry the situation deserves. If no array yields links we decline, and
//     the caller ultimately reaches its hard parse error.
//
// Constraint 3 has ONE exception, from the empty-verdict drift
// (deepseek-v4-flash via opencode.ai, 2026-08-14): when the response's only
// ARRAY-valued top-level key holds an empty array — {"classifications": []},
// {"reasoning": "none", "relationships": []} — no sibling array is left that
// could still hold the links, so nothing can be hidden. That is the same
// verdict as the bare "[]" sentinel and returns ok=true with zero links, which
// books the honest inert cooldown instead of retrying a shape the model will
// reproduce unchanged. Wrappers carrying two or more arrays keep declining
// even when every one of them is empty, and the keys are counted on the raw
// TEXT so duplicate keys count separately — see isLoneEmptyArrayWrapper. The
// emptiness itself is decided structurally, not by a byte compare against
// "[]" — see isEmptyJSONArray.
func parseWrappedLinks(body string) ([]Link, bool) {
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &wrapper); err != nil || len(wrapper) == 0 {
		return nil, false
	}
	if _, isFlatSingle := wrapper["target_id"]; isFlatSingle {
		return nil, false
	}
	keys := make([]string, 0, len(wrapper))
	for k := range wrapper {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val := strings.TrimSpace(string(wrapper[k]))
		if !strings.HasPrefix(val, "[") {
			continue
		}
		links, _, err := parseLinks(val)
		if err != nil || len(links) == 0 {
			continue
		}
		return links, true
	}
	// Lone empty-array wrapper, e.g. {"classifications": []} or
	// {"reasoning": "none", "relationships": []}: the model explicitly says
	// "nothing to link" — the same verdict as the bare "[]" sentinel, which
	// parseLinks accepts at its head. The scan above already declined (no
	// array yielded a link), and when the response carries exactly ONE array
	// there is no sibling array left that could hold the links constraint 3
	// protects. Two or more arrays keep declining, so {"warnings": [],
	// "notes": []} stays the transient error it has to be.
	if isLoneEmptyArrayWrapper(body) {
		return nil, true
	}
	return nil, false
}

// isLoneEmptyArrayWrapper reports whether the wrapper's only ARRAY-valued
// top-level key holds an empty array — the unambiguous "nothing to link"
// verdict. Prose keys are ignored on purpose: the canonical json_object relay
// shape with nothing to report is {"reasoning": "...", "relationships": []},
// and a commentary string can never be the array constraint 3 defends. What
// the constraint rules out is a SECOND array that might still hold links, so
// the count that decides is the number of array-valued keys, not of keys.
//
// Keys are counted on the TEXT (topLevelValues), not on the decoded map: Go
// keeps the last of duplicate JSON keys, so a repeated key would otherwise
// collapse two emitted arrays into one and re-open exactly the hole this
// guards.
func isLoneEmptyArrayWrapper(body string) bool {
	vals, ok := topLevelValues(body)
	if !ok {
		return false
	}
	arrays, empty := 0, false
	for _, val := range vals {
		if !strings.HasPrefix(strings.TrimSpace(string(val)), "[") {
			continue
		}
		arrays++
		if arrays > 1 {
			return false
		}
		empty = isEmptyJSONArray(val)
	}
	return arrays == 1 && empty
}

// topLevelValues returns the value of every key that textually appears at the
// top level of a JSON object, in emission order, DUPLICATES INCLUDED. It exists
// because len(map) lies about the wrapper's shape: encoding/json keeps the last
// of duplicate keys, so {"relationships":[<link>],"relationships":[]} decodes
// into a one-entry map holding the empty array — the lone-key verdict would
// book it as an inert "nothing to link" although the raw text carried a usable
// link. Walking the tokens counts what the model actually emitted. Returns
// ok=false for anything that is not a well-formed top-level object; the caller
// then declines and the hard parse error (transient retry) stays reachable.
func topLevelValues(body string) ([]json.RawMessage, bool) {
	dec := json.NewDecoder(strings.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if delim, isDelim := tok.(json.Delim); !isDelim || delim != '{' {
		return nil, false
	}
	out := make([]json.RawMessage, 0, 4)
	for dec.More() {
		if _, err := dec.Token(); err != nil { // the key
			return nil, false
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, false
		}
		out = append(out, val)
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return nil, false
	}
	return out, true
}

// isEmptyJSONArray reports whether v holds a JSON array with no elements.
// The test is structural rather than a byte compare against "[]": a
// json.RawMessage keeps the interior bytes verbatim, so the whitespace drift
// models actually emit — "[ ]", "[\n  ]", any pretty-printed variant — would
// slip past a literal compare and land back on the hard unmarshal error. The
// "[" prefix guard is load-bearing: JSON null unmarshals into a nil slice of
// length 0, so without it {"<uuid>": null} would flip from the transient
// parse error the zero-link contract demands into an inert zero-link success.
func isEmptyJSONArray(v json.RawMessage) bool {
	s := strings.TrimSpace(string(v))
	if !strings.HasPrefix(s, "[") {
		return false
	}
	var arr []json.RawMessage
	return json.Unmarshal([]byte(s), &arr) == nil && len(arr) == 0
}

// parseObjectMapLinks handles drift form 2 (Welle-25, qwen3.6:27b ollama):
// wrapper-map with IDs as keys and {type, confidence} struct values.
// Returns ok=false when body is not such a map; degenerate=true when it IS
// one with entries but none was usable (the caller surfaces that as a parse
// error under the zero-link contract). Map→slice conversion sorts by map key
// for deterministic downstream behavior.
//
// The entry value carries its own target_id whenever the model emits one —
// live dream-eval rows show both {"<uuid>": {"target_id": "<same uuid>", ...}}
// (the id duplicated) and {"link1": {"target_id": "<uuid>", ...}}, where the
// key is a mere LABEL and the inner field is the model's actual answer.
// Reading only the key silently turned the labelled shape into a link to
// "link1", which filterValidCandidates then dropped — a zero-link success that
// books the inert back-off instead of the link the model named (issue #27).
// See objectMapTarget for which of the two wins.
func parseObjectMapLinks(body string) (links []Link, degenerate, ok bool) {
	var obj map[string]struct {
		TargetID   string          `json:"target_id"`
		Type       string          `json:"type"`
		Confidence json.RawMessage `json:"confidence"`
	}
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		return nil, false, false
	}
	ids := make([]string, 0, len(obj))
	for id := range obj {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Link, 0, len(obj))
	for _, id := range ids {
		v := obj[id]
		conf, floored, confOK := confidenceOrFloor(v.Confidence, v.Type)
		if !confOK {
			continue
		}
		out = append(out, Link{TargetID: objectMapTarget(id, v.TargetID), Relationship: v.Type, Confidence: conf, Floored: floored})
	}
	return out, len(obj) > 0 && len(out) == 0, true
}

// objectMapTarget resolves drift form 2's two competing id sources: the inner
// target_id wins when it is UUID-shaped after normalisation, otherwise the map
// key stays the target.
//
// The precedence is deliberately keyed on the SHAPE, not on non-emptiness. A
// model that fills the field with prose ("target_id": "see key") next to a
// UUID key would otherwise lose a link that parses today, which is exactly the
// silent-drop failure mode this fix exists to remove — so the rule can only
// ever add links, never take one away. Where both are UUIDs and they disagree,
// the inner one is the model's answer and the key its bookkeeping; picking the
// inner one costs nothing, because filterValidCandidates remains the
// authoritative gate and admits neither id unless it is in the candidate set.
func objectMapTarget(key, inner string) string {
	if uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(inner))) {
		return inner
	}
	return key
}

// confidenceOrFloor resolves an entry's confidence. A present value goes
// through coerceConfidence unchanged (floored=false). An ABSENT one (missing
// key or JSON null) falls back to the built-in write gate of the type
// (defaultGenerating, provisional) when the type names a known relationship —
// the model committed to a relationship but gave no strength signal, the same
// doctrine the string-map form applies (PR #12); such entries report
// floored=true so applyLinkFloor can set them to the configured
// dream.link_floor_confidence, never below the configured write gate of the
// type. Present-but-unparseable values stay dropped (the model DID emit a
// strength signal, it is just unreadable — retry may fix it), and absent
// values with an unknown type cannot be floored.
func confidenceOrFloor(raw json.RawMessage, rel string) (conf float64, floored, ok bool) {
	if len(raw) == 0 || string(raw) == "null" {
		if validRelationships[rel] {
			return defaultGenerating(rel), true, true
		}
		return 0, false, false
	}
	conf, ok = coerceConfidence(raw)
	return conf, false, ok
}

// coerceConfidence accepts a json.RawMessage and returns a float64 confidence.
// Tolerates float (canonical) and string labels emitted under format drift.
// Mapping: "high"=0.9, "medium"=0.6, "low"=0.3 — chosen so that "medium"/"low"
// land below the built-in 0.7 write gate and get dropped downstream rather
// than synthesising a bogus pass-through value. Unparseable input returns
// ok=false so the caller can drop the entry.
func coerceConfidence(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return f, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "high":
			return 0.9, true
		case "medium":
			return 0.6, true
		case "low":
			return 0.3, true
		}
	}
	return 0, false
}
