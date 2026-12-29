package backends

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// TestParseModelMapGates: the gates object of an entry (issue #625) parses
// into the entry and survives a round trip; the API's parse refuses, with a
// text that names the key, a key that is no gate, a value outside [0,1] and
// null, which would read as the gate 0. The write is then a client error, not
// a row whose answers meet no gate.
func TestParseModelMapGates(t *testing.T) {
	mm, err := ParseModelMap([]byte(`{"default":{"model":"m","gates":{"dream.min_confidence_topical":0.55,"dream.decide_min_confidence_link":0}},"dream":{"model":"n","gates":{}},"chat":{"model":"c","gates":null}}`))
	if err != nil {
		t.Fatal(err)
	}
	if g := mm["default"].Gates; len(g) != 2 || g["dream.min_confidence_topical"] != 0.55 {
		t.Errorf("gates %v", g)
	}
	if mm["dream"].Gates != nil || mm["chat"].Gates != nil {
		t.Errorf("empty and null gates read %v, %v, want none", mm["dream"].Gates, mm["chat"].Gates)
	}
	out, err := json.Marshal(mm)
	if err != nil {
		t.Fatal(err)
	}
	if back, err := ParseModelMap(out); err != nil || back["default"].Gates["dream.min_confidence_topical"] != 0.55 {
		t.Errorf("round trip %s: %v, %v", out, back, err)
	}
	if strings.Contains(string(out), `"chat":{"model":"c","gates"`) {
		t.Errorf("an entry without gates carries the field: %s", out)
	}
	for _, tc := range []struct{ name, gates, want string }{
		{"unknown key", `{"dream.link_floor_confidence":0.5}`, `"dream.link_floor_confidence" is no write gate`},
		{"null", `{"dream.min_confidence_causal":null}`, "gates.dream.min_confidence_causal must be a number"},
		{"above one", `{"dream.min_confidence_causal":1.01}`, "gates.dream.min_confidence_causal: 1.01 must be a confidence within [0,1]"},
		{"negative", `{"dream.min_confidence_causal":-0.1}`, "within [0,1]"},
		{"a string", `{"dream.min_confidence_causal":"0.5"}`, "gates.dream.min_confidence_causal must be a number"},
		{"a list", `[0.5]`, "no object of write gate to number"},
		{"a number", `0.5`, "no object of write gate to number"},
	} {
		raw := `{"default":{"model":"m","params":{"think":false},"gates":` + tc.gates + `}}`
		if _, err := ParseModelMap([]byte(raw)); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), `role "default"`) {
			t.Errorf("%s: %v, want an error naming %q", tc.name, err, tc.want)
		}
		// A stored row keeps everything else of its entry.
		mm, err := ReadModelMap("row", []byte(raw))
		if d := mm["default"]; err != nil || d.Model != "m" || d.Params["think"] != false || d.Gates != nil {
			t.Errorf("%s: stored row reads %+v, %v; want model and params without gates", tc.name, mm, err)
		}
	}
	// Good gates next to another bad field stay.
	mm, err = ReadModelMap("row", []byte(`{"default":{"model":"m","prompts":1,"gates":{"dream.min_confidence_topical":0.5}}}`))
	if d := mm["default"]; err != nil || d.Prompts != nil || d.Gates["dream.min_confidence_topical"] != 0.5 {
		t.Errorf("read %+v, %v; want the gates kept next to a dropped prompts", mm, err)
	}
	if !slices.IsSorted(WriteGateKeys) {
		t.Error("WriteGateKeys is not sorted")
	}
}

// TestValidateBackendNamesGatesNoCallReads: gates are read on role dream's
// entry alone. An entry whose gates no call reads is a warning in the success
// answer, by key where default's are shadowed; a row that is read is silent.
func TestValidateBackendNamesGatesNoCallReads(t *testing.T) {
	topical := WriteGateOverrides{"dream.min_confidence_topical": 0.5}
	for _, tc := range []struct {
		name  string
		roles []string
		mm    map[string]ModelSpec
		want  []string // one part per warning
	}{
		{"on default, dream served", []string{"dream", "chat"}, map[string]ModelSpec{"default": {Model: "m", Gates: topical}}, nil},
		{"on dream", []string{"dream"}, map[string]ModelSpec{"dream": {Model: "m", Gates: topical}}, nil},
		{"no gates", []string{"dream", "chat"}, map[string]ModelSpec{"default": {Model: "m"}, "chat": {Model: "c"}}, nil},
		{"dream repeats default's", []string{"dream"}, map[string]ModelSpec{"default": {Model: "m", Gates: topical}, "dream": {Model: "n", Gates: WriteGateOverrides{"dream.min_confidence_topical": 0.6}}}, nil},
		{"dream lacks default's", []string{"dream"}, map[string]ModelSpec{"default": {Model: "m", Gates: topical}, "dream": {Model: "n"}},
			[]string{"default's gates.dream.min_confidence_topical does not reach it"}},
		{"on another role", []string{"dream", "chat"}, map[string]ModelSpec{"default": {Model: "m"}, "chat": {Model: "c", Gates: topical}},
			[]string{`role "chat" sets write gates, which only the calls of role "dream" read`}},
		{"row without dream", []string{"chat"}, map[string]ModelSpec{"default": {Model: "m", Gates: topical}}, []string{"the row does not serve it"}},
	} {
		b := thinkingRow(nil)
		b.Roles, b.ModelMap = tc.roles, tc.mm
		warnings, errs := ValidateBackend(b)
		if len(errs) != 0 {
			t.Fatalf("%s: errors %v", tc.name, errs)
		}
		var got []string
		for _, w := range warnings {
			if strings.Contains(w, "gates") {
				got = append(got, w)
			}
		}
		if len(got) != len(tc.want) {
			t.Errorf("%s: warnings %q, want %d", tc.name, got, len(tc.want))
			continue
		}
		for i := range got {
			if !strings.Contains(got[i], tc.want[i]) {
				t.Errorf("%s: %q lacks %q", tc.name, got[i], tc.want[i])
			}
		}
	}
}
