package backends

import (
	"bytes"
	"encoding/json"
	"log/slog"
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

// TestReadModelMapDropsATypeWrongPrompts: a stored row whose prompts has the
// wrong JSON type (written with psql past the validation) loses that object —
// its rows are sent the body — with a warning that names the row, instead of
// failing the row's read and, with it, the pool's Reload for every row; a
// release without the field ignored the same value. The API's parse stays
// strict, and the entry's thinking survives the drop.
func TestReadModelMapDropsATypeWrongPrompts(t *testing.T) {
	for _, raw := range []string{
		`{"default":{"model":"m","params":{"think":false},"prompts":"none-by-default"}}`,
		`{"default":{"model":"m","params":{"think":false},"prompts":{"backends.variantTestPrompt":7}}}`,
		`{"default":{"model":"m","params":{"think":false},"prompts":["short"]}}`,
		`{"default":{"model":"m","params":{"think":false},"Prompts":true}}`,
	} {
		mm, err := ReadModelMap("spark2-chat", []byte(raw))
		if err != nil {
			t.Errorf("%s: the row read fails: %v", raw, err)
			continue
		}
		if d := mm["default"]; d.Model != "m" || d.Params["think"] != false || d.Prompts != nil {
			t.Errorf("%s: read %+v, want model and params with no prompts", raw, d)
		}
		if _, err := ParseModelMap([]byte(raw)); err == nil {
			t.Errorf("%s: the API's parse accepts it", raw)
		}
	}
	// A bad prompts and a bad thinking in one entry: both dropped, model kept;
	// a good thinking next to a bad prompts stays.
	mm, err := ReadModelMap("r", []byte(`{"chat":{"model":"a","prompts":"x","thinking":"low"},`+
		`"dream":{"model":"b","prompts":1,"thinking":{"levels":{"off":{},"low":{"reasoning_effort":"low"}},"callers":{"dream-eval":"low"}}}}`))
	if err != nil || mm["chat"].Model != "a" || mm["chat"].Prompts != nil || mm["chat"].Thinking != nil ||
		mm["dream"].Prompts != nil || mm["dream"].Thinking == nil || mm["dream"].Thinking.Callers["dream-eval"] != "low" {
		t.Fatalf("read %+v err %v, want both fields dropped on chat and dream's thinking kept", mm, err)
	}
}

// TestValidatePromptsWarnsWhereARoleEntryShadowsDefault: a role's own
// model_map entry replaces default whole (ModelFor), so a pick in default's
// prompts does not reach a role the row serves with an entry of its own that
// lacks it — a warning in the success response, not a 422 (the row may mean
// it). An entry that repeats or changes the pick, an entry of a role the row
// does not serve and a default without prompts stay silent.
func TestValidatePromptsWarnsWhereARoleEntryShadowsDefault(t *testing.T) {
	warns := func(b *Backend) []string {
		t.Helper()
		w, errs := ValidateBackend(b)
		if len(errs) != 0 {
			t.Fatalf("errors %v", errs)
		}
		var out []string
		for _, s := range w {
			if strings.Contains(s, "prompts") {
				out = append(out, s)
			}
		}
		return out
	}
	b := promptsRow(map[string]string{"backends.variantTestPrompt": "short"})
	b.Roles = []string{"chat", "digest"}
	b.ModelMap["digest"] = ModelSpec{Model: "m"}
	w := warns(b)
	if len(w) != 1 || !strings.Contains(w[0], `role "digest"`) || !strings.Contains(w[0], "backends.variantTestPrompt") {
		t.Fatalf("warnings %v, want one naming the role and the body", w)
	}
	b.ModelMap["digest"] = ModelSpec{Model: "m", Prompts: map[string]string{"backends.variantTestPrompt": "short"}}
	if w := warns(b); len(w) != 0 {
		t.Errorf("an entry repeating the pick warns: %v", w)
	}
	b.ModelMap["digest"] = ModelSpec{Model: "m"}
	b.Roles = []string{"chat"}
	if w := warns(b); len(w) != 0 {
		t.Errorf("an entry of a role the row does not serve warns: %v", w)
	}
	b = promptsRow(nil)
	b.Roles = []string{"chat", "digest"}
	b.ModelMap["digest"] = ModelSpec{Model: "m"}
	if w := warns(b); len(w) != 0 {
		t.Errorf("a default without prompts warns: %v", w)
	}
}

// TestWarnUnresolvedPrompts: a pick the register cannot resolve — a body id
// it does not know, or a variant the body does not have (a row written with
// psql, or a variant a later release removed) — is sent the body without a
// word at call time (llm's pick, SelectedVariants), so the pool's read of the
// row says it once: one WARN per pick, naming the row, the role, the body and
// the variant. A pick the register resolves says nothing.
func TestWarnUnresolvedPrompts(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	b := promptsRow(map[string]string{"backends.variantTestPrompt": "short", "backends.noSuchPrompt": "short"})
	b.ModelMap["chat"] = ModelSpec{Model: "m", Prompts: map[string]string{
		"backends.variantTestPrompt": "removed",
		"backends.plainTestPrompt":   "short",
	}}
	warnUnresolvedPrompts(log, b)
	type line struct{ Level, Backend, Role, Prompt, Variant string }
	var got []line
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		var x line
		if err := json.Unmarshal([]byte(l), &x); err != nil {
			t.Fatalf("log line %q: %v", l, err)
		}
		got = append(got, x)
	}
	want := []line{
		{"WARN", b.Name, "chat", "backends.plainTestPrompt", "short"},
		{"WARN", b.Name, "chat", "backends.variantTestPrompt", "removed"},
		{"WARN", b.Name, "default", "backends.noSuchPrompt", "short"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("warnings %+v, want %+v", got, want)
	}
	buf.Reset()
	warnUnresolvedPrompts(log, promptsRow(map[string]string{"backends.variantTestPrompt": "short"}))
	warnUnresolvedPrompts(log, promptsRow(nil))
	if buf.Len() != 0 {
		t.Errorf("a resolvable pick or none warns: %s", buf.String())
	}
}
