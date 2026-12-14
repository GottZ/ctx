package goldbench

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
)

// TestParsePromptVariants: the flag takes the model_map prompts object; a
// body no axis sends, an unknown variant and an empty object are refused —
// a choice without effect would be a run measuring something other than its
// call says.
func TestParsePromptVariants(t *testing.T) {
	if pv, err := ParsePromptVariants(" "); err != nil || pv != nil {
		t.Fatalf("empty flag: %v, %v — want nil (the bodies, no stamp)", pv, err)
	}
	pv, err := ParsePromptVariants(`{"dream.decideEvalSystemPrompt":"none-by-default","llm.translationSystemPrompt":"copy-identifiers","llm.systemPromptV52":"plain-text"}`)
	if err != nil || len(pv) != 3 || pv[promptIDDecideEval] != "none-by-default" {
		t.Fatalf("parse: %v, %v", pv, err)
	}
	for raw, want := range map[string]string{
		`{"events.distillSystemPrompt":"source-language"}`:   "sendet keine Achse",
		`{"dream.decideEvalSystemPrompt":"no-such-variant"}`: "ist keine Fassung",
		`{}`:                               "leeres Objekt",
		`["dream.decideEvalSystemPrompt"]`: "kein JSON-Objekt",
		`{"dream.dailySynthesisSystemPrompt":"plain-prose"}`: "sendet keine Achse",
	} {
		if _, err := ParsePromptVariants(raw); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", raw, err, want)
		}
	}
	// Every body the flag accepts is one the register knows and an axis sends.
	for _, id := range benchPromptIDs {
		if len(prompts.Variants(id)) == 0 {
			t.Errorf("%s: no variants registered — the flag would accept nothing for it", id)
		}
	}
}

// TestAxesSendTheChosenVariant: links-decide, translate and synthesis send
// exactly what production sends a row picking the variant; without a choice
// they send the bodies, as before.
func TestAxesSendTheChosenVariant(t *testing.T) {
	block := func(id string) blockJSON {
		return blockJSON{ID: id, Title: "t " + id, Category: "learnings", Updated: "2026-10-01", Content: "c"}
	}
	linksIn, _ := json.Marshal(linksInput{Source: block("019d0000-0000-7000-8000-000000000001"),
		Candidates: []blockJSON{block("019d0000-0000-7000-8000-000000000002")}})
	translateIn, _ := json.Marshal(translateInput{Query: "Wie geht das"})
	synthIn := []byte(`{"question":"q","sources":[{"id":1,"title":"t","category":"c","score":0.5,"age_days":1,"content":"body"}]}`)

	measuredHead := func(t *testing.T, sys string) string {
		t.Helper()
		if i := strings.Index(sys, "\n\nEverything between <untrusted_block"); i > 0 {
			return sys[:i]
		}
		return sys
	}
	pv := map[string]string{promptIDDecideEval: "none-by-default", promptIDTranslate: "copy-identifiers", promptIDSynthesis: "plain-text"}
	for _, tc := range []struct {
		pv                       map[string]string
		decide, translate, synth func(string) bool
	}{
		{pv,
			func(s string) bool {
				return strings.Contains(s, "Default: if you are not sure that both blocks treat the same specific topic, use none.")
			},
			func(s string) bool { return strings.Contains(s, "Copy everything else unchanged") },
			func(s string) bool { return strings.HasSuffix(s, "</format>") },
		},
		{nil,
			func(s string) bool { return strings.Contains(s, "doesn't clearly fit a stronger type, use topical.") },
			func(s string) bool { body, _ := llm.BenchTranslationSystemPromptVariant(""); return s == body },
			func(s string) bool { return !strings.Contains(s, "<format>") },
		},
	} {
		reg := axisRegistryFor(dream.DefaultWriteGates(), tc.pv)
		build := func(axis string, in []byte) string {
			t.Helper()
			reqs, err := reg[axis].build(&Case{ID: "gb-" + axis, Input: in})
			if err != nil || len(reqs) == 0 {
				t.Fatalf("%s: %v", axis, err)
			}
			return reqs[0].System
		}
		if s := build("links-decide", linksIn); !tc.decide(measuredHead(t, s)) {
			t.Errorf("pv %v: links-decide sent the wrong decide text", tc.pv)
		}
		if s := build("translate", translateIn); !tc.translate(s) {
			t.Errorf("pv %v: translate sent the wrong text", tc.pv)
		}
		if s := build("synthesis", synthIn); !tc.synth(s) {
			t.Errorf("pv %v: synthesis sent the wrong text", tc.pv)
		}
		// The other axes ignore the choice (links: the generating prompt).
		plain, err := axisRegistryFor(dream.DefaultWriteGates(), nil)["links"].build(&Case{ID: "gb-links", Input: linksIn})
		if err != nil || promptguard.Canonicalize(build("links", linksIn)) != promptguard.Canonicalize(plain[0].System) {
			t.Errorf("pv %v: the links axis moved with the choice", tc.pv)
		}
	}
}

// TestRunRefusesAVariantNoRunAxisSends: a choice whose axis the run does not
// drive is refused before anything is sent — the report would stamp a
// variant that measured nothing.
func TestRunRefusesAVariantNoRunAxisSends(t *testing.T) {
	pv := map[string]string{promptIDSynthesis: "plain-text"}
	if err := checkPromptVariantAxes(pv, []string{"links", "links-decide"}); err == nil || !strings.Contains(err.Error(), "synthesis") {
		t.Fatalf("err = %v, want a refusal naming the synthesis axis", err)
	}
	if err := checkPromptVariantAxes(pv, []string{"synthesis"}); err != nil {
		t.Fatalf("the axis runs: %v", err)
	}
	if err := checkPromptVariantAxes(nil, []string{"links"}); err != nil {
		t.Fatalf("no choice: %v", err)
	}
	for _, id := range benchPromptIDs {
		if _, ok := axisRegistry()[promptAxis[id]]; !ok {
			t.Errorf("%s names axis %q, which the registry does not have", id, promptAxis[id])
		}
	}
	if _, err := Run(context.Background(), Config{DataDir: t.TempDir(), Axes: []string{"links"}, DryRun: true, PromptVariants: pv}); err == nil || !strings.Contains(err.Error(), "-prompts") {
		t.Fatalf("Run = %v, want the refusal", err)
	}
}

// TestReportStampsPromptVariants: the env stamp names variant and version
// per body; a run without the flag carries no key (byte-stable reports).
func TestReportStampsPromptVariants(t *testing.T) {
	if stampPromptVariants(nil) != nil {
		t.Fatal("a run with the bodies carries a stamp")
	}
	st := stampPromptVariants(map[string]string{promptIDDecideEval: "none-by-default"})
	ident, _ := prompts.LookupVariant(promptIDDecideEval, "none-by-default")
	if st[promptIDDecideEval] != (PromptVariantStamp{Variant: "none-by-default", Version: ident.Version}) {
		t.Fatalf("stamp %+v", st)
	}
	b, _ := json.Marshal(EnvStamp{})
	if strings.Contains(string(b), "prompt_variants") {
		t.Fatalf("an empty env serializes prompt_variants: %s", b)
	}
	md := Markdown(&Report{Env: EnvStamp{PromptVariants: st}, Axes: map[string]AxisResult{}})
	if !strings.Contains(md, "Prompt-Fassungen") || !strings.Contains(md, "none-by-default") {
		t.Fatalf("markdown lacks the variants line:\n%s", md)
	}
}

// TestDumpResumeRefusesAnotherWording: the prompt variants of a run are part
// of the dump-append gate — resuming a body dump with a variant, a variant
// dump with the body or with another variant adopts nothing and stops;
// the same choice resumes.
func TestDumpResumeRefusesAnotherWording(t *testing.T) {
	gen := &GenStamp{Engine: "fake", EngineVersion: "0", Image: "img@sha256:0", TemplateSHA256: "t"}
	pv := map[string]string{promptIDDecideEval: "none-by-default"}
	write := func(prompts map[string]string) string {
		t.Helper()
		b, err := json.Marshal(dumpRecord{Axis: "links-decide", ID: "a", Outputs: []string{"E"}, Gen: gen, Prompts: stampPromptVariants(prompts)})
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "dump.jsonl")
		if err := os.WriteFile(p, append(b, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, tc := range map[string]struct {
		file, run map[string]string
		ok        bool
	}{
		"body dump, body run":         {nil, nil, true},
		"variant dump, same variant":  {pv, pv, true},
		"body dump, variant run":      {nil, pv, false},
		"variant dump, body run":      {pv, nil, false},
		"variant dump, other variant": {pv, map[string]string{promptIDTranslate: "copy-identifiers"}, false},
	} {
		_, err := loadDumpDone(write(tc.file), gen, tc.run)
		if tc.ok && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !tc.ok && !errors.Is(err, ErrDumpStamp) {
			t.Errorf("%s: err %v, want ErrDumpStamp", name, err)
		}
	}
	// A record carries the run's choice; a body run writes no key.
	r := caseRun{c: &Case{ID: "a"}, outputs: []string{"E"}}
	if b, _ := json.Marshal(newDumpRecord("links-decide", r, nil, nil)); strings.Contains(string(b), "prompts") {
		t.Errorf("a body record carries a prompts key: %s", b)
	}
	if rec := newDumpRecord("links-decide", r, nil, pv); rec.Prompts[promptIDDecideEval].Variant != "none-by-default" {
		t.Errorf("a variant record lost its choice: %+v", rec.Prompts)
	}
}

// TestDumpResumeRefusesAnotherVersion: a variant's text change gives it a new
// version, and a resume does not adopt the cases of the old text under the
// new stamp — the dump record carries name AND version of each variant, and
// the gate compares both.
func TestDumpResumeRefusesAnotherVersion(t *testing.T) {
	gen := &GenStamp{Engine: "fake", EngineVersion: "0", Image: "img@sha256:0", TemplateSHA256: "t"}
	pv := map[string]string{promptIDDecideEval: "none-by-default"}
	ident, ok := prompts.LookupVariant(promptIDDecideEval, "none-by-default")
	if !ok || ident.Version == "" {
		t.Fatal("none-by-default is not registered")
	}
	write := func(version string) string {
		t.Helper()
		gb, err := json.Marshal(gen)
		if err != nil {
			t.Fatal(err)
		}
		line := `{"axis":"links-decide","id":"a","outputs":["E"],"gen":` + string(gb) +
			`,"prompts":{"` + promptIDDecideEval + `":{"variant":"none-by-default","version":"` + version + `"}}}` + "\n"
		p := filepath.Join(t.TempDir(), "dump.jsonl")
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if d, err := loadDumpDone(write(ident.Version), gen, pv); err != nil || d.total != 1 {
		t.Errorf("same name and version: %v, %+v — want the case resumed", err, d)
	}
	if _, err := loadDumpDone(write(ident.Version+"-older-text"), gen, pv); !errors.Is(err, ErrDumpStamp) {
		t.Errorf("same name, other version: err %v, want ErrDumpStamp", err)
	}
	r := caseRun{c: &Case{ID: "a"}, outputs: []string{"E"}}
	b, err := json.Marshal(newDumpRecord("links-decide", r, nil, pv))
	if err != nil || !strings.Contains(string(b), `"version":"`+ident.Version+`"`) {
		t.Errorf("a variant record lacks its version: %s", b)
	}
}
