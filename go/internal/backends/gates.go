package backends

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// WriteGateKeys are the dream write gates a model_map entry may set for the
// model it names (ModelSpec.Gates), sorted: the settings keys themselves, so
// a value measured for a model goes unchanged into the settings, a row or
// ctx-goldbench -write-gates. The dream package gives each its field
// (dream.WriteGates.Set; a test there holds the two sets equal).
var WriteGateKeys = []string{
	"dream.decide_min_confidence_link", "dream.decide_min_confidence_recurrent", "dream.decide_min_confidence_supersedes",
	"dream.min_confidence_causal", "dream.min_confidence_factual", "dream.min_confidence_recurrent",
	"dream.min_confidence_supersedes", "dream.min_confidence_topical",
}

// WriteGateOverrides is the gates object of a model_map entry: write gate
// (WriteGateKeys) to confidence. Decoding refuses what is no gate — an
// unknown key, a value outside [0,1], and null, which a plain map would read
// as the gate 0 that lets everything through. The API's parse answers with
// that text; a stored row's read drops the object and says so (ReadModelMap).
type WriteGateOverrides map[string]float64

// UnmarshalJSON implements json.Unmarshaler.
func (g *WriteGateOverrides) UnmarshalJSON(raw []byte) error {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return &WriteGateError{"gates: no object of write gate to number"}
	}
	out := make(WriteGateOverrides, len(in))
	for _, key := range slices.Sorted(maps.Keys(in)) {
		if !slices.Contains(WriteGateKeys, key) {
			return &WriteGateError{fmt.Sprintf("gates: %q is no write gate a row can set (%s)", key, strings.Join(WriteGateKeys, ", "))}
		}
		var v *float64
		if err := json.Unmarshal(in[key], &v); err != nil || v == nil {
			return &WriteGateError{fmt.Sprintf("gates.%s must be a number — leave the key out for the setting's value", key)}
		}
		if !(*v >= 0 && *v <= 1) {
			return &WriteGateError{fmt.Sprintf("gates.%s: %v must be a confidence within [0,1]", key, *v)}
		}
		out[key] = *v
	}
	if len(out) == 0 {
		out = nil
	}
	*g = out
	return nil
}

// WriteGateError is a gates object the decode refuses; its text names the key.
type WriteGateError struct{ Reason string }

func (e *WriteGateError) Error() string { return e.Reason }

// gatesUnread warns about gates no call reads: they belong to role dream, so
// an entry of another role has none to set, and default's do not reach a row
// whose dream entry of its own leaves them out (ModelFor takes an entry
// whole, as for prompts). Warnings, not a 422: the row works, at the
// settings' values.
func gatesUnread(b *Backend) (warnings []string) {
	if !slices.Contains(b.Roles, RoleDream) {
		for _, role := range slices.Sorted(maps.Keys(b.ModelMap)) {
			if len(b.ModelMap[role].Gates) > 0 {
				warnings = append(warnings, fmt.Sprintf("model_map: role %q sets write gates, which only the calls of role %q read, "+
					"and the row does not serve it", role, RoleDream))
			}
		}
		return warnings
	}
	own, hasOwn := b.ModelMap[RoleDream]
	for _, role := range slices.Sorted(maps.Keys(b.ModelMap)) {
		spec := b.ModelMap[role]
		if role == RoleDream || len(spec.Gates) == 0 {
			continue
		}
		if role != "default" {
			warnings = append(warnings, fmt.Sprintf("model_map: role %q sets write gates, which only the calls of role %q read", role, RoleDream))
			continue
		}
		if !hasOwn {
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(spec.Gates)) {
			if _, ok := own.Gates[key]; !ok {
				warnings = append(warnings, fmt.Sprintf("model_map: role %q has an entry of its own, which replaces default whole — "+
					"default's gates.%s does not reach it, so its calls are gated at the setting; repeat it in the role's entry if it should hold there", RoleDream, key))
			}
		}
	}
	return warnings
}
