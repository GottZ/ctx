package backends

import (
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/prompts"
)

// A body with one variant and a body without any, registered by this test
// binary only: the packages that own the real bodies import backends, so this
// package's tests cannot load their register. The validation reads the same
// register either way.
var (
	_ = prompts.Register("backends.variantTestPrompt", "2026-12-14", "github.com/GottZ/ctx/internal/backends")
	_ = prompts.RegisterVariant("backends.variantTestPrompt", "short", "2026-12-14", "github.com/GottZ/ctx/internal/backends")
	_ = prompts.Register("backends.plainTestPrompt", "2026-12-14", "github.com/GottZ/ctx/internal/backends")
)

func promptsRow(picks map[string]string) *Backend {
	b := thinkingRow(nil)
	spec := b.ModelMap["default"]
	spec.Prompts = picks
	b.ModelMap["default"] = spec
	return b
}

// TestValidatePrompts: a pick of a registered variant passes; an unknown
// body, an unknown variant, a body without variants and an empty name are a
// field error on model_map (422 on create and update), on any protocol.
func TestValidatePrompts(t *testing.T) {
	if errs := validatePrompts(promptsRow(map[string]string{"backends.variantTestPrompt": "short"})); len(errs) != 0 {
		t.Fatalf("a registered variant is refused: %v", errs)
	}
	if errs := validatePrompts(promptsRow(nil)); len(errs) != 0 {
		t.Fatalf("a row without prompts is refused: %v", errs)
	}
	ollama := promptsRow(map[string]string{"backends.variantTestPrompt": "short"})
	ollama.Protocol = ProtocolOllama
	if errs := validatePrompts(ollama); len(errs) != 0 {
		t.Fatalf("a variant is text, not a wire field — refused on the ollama wire: %v", errs)
	}
	for _, tc := range []struct {
		name  string
		picks map[string]string
		want  string
	}{
		{"unknown body", map[string]string{"llm.noSuchPrompt": "short"}, `prompts.llm.noSuchPrompt: no prompt body has this id`},
		{"unknown variant", map[string]string{"backends.variantTestPrompt": "long"}, `"long" is no variant of it (variants: short)`},
		{"body without variants", map[string]string{"backends.plainTestPrompt": "short"}, `backends.plainTestPrompt: the body has no variants`},
		{"empty name", map[string]string{"backends.variantTestPrompt": ""}, `"" is no variant of it`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := promptsRow(tc.picks)
			msgs := []string{}
			for _, e := range validatePrompts(b) {
				if e.Field != "model_map" {
					t.Errorf("field %q, want model_map", e.Field)
				}
				msgs = append(msgs, e.Message)
			}
			if !slices.ContainsFunc(msgs, func(m string) bool { return strings.Contains(m, tc.want) }) {
				t.Fatalf("errors %v lack %q", msgs, tc.want)
			}
			if _, all := ValidateBackend(b); !slices.ContainsFunc(all, func(e FieldError) bool { return strings.Contains(e.Message, tc.want) }) {
				t.Fatalf("ValidateBackend misses %q: %v", tc.want, all)
			}
		})
	}
}

// TestParseModelMapKeepsPrompts: the prompts object survives the parse next
// to thinking, and an entry without it parses to nil — the body, byte for
// byte.
func TestParseModelMapKeepsPrompts(t *testing.T) {
	mm, err := ParseModelMap([]byte(`{"default":{"model":"m","params":{"think":false},` +
		`"prompts":{"backends.variantTestPrompt":"short"}},"dream":{"model":"m"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := mm["default"].Prompts["backends.variantTestPrompt"]; got != "short" {
		t.Fatalf("prompts lost in the parse: %+v", mm["default"])
	}
	if mm["dream"].Prompts != nil {
		t.Fatalf("an entry without prompts parsed to %+v", mm["dream"].Prompts)
	}
}
