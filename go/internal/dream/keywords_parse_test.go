package dream

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestParseKeywords_ObjectDrift pins the object-drift handling (prod
// 2026-08-25, Ornith 1.5): the model answers the array request with a JSON
// OBJECT. The parser must take the VALUES (the concepts) — not the keys,
// which are often long sentence-fragments — and yield >= MinKeywords.
func TestParseKeywords_ObjectDrift(t *testing.T) {
	raw := `{"CTX-Modellwechsel":"Ornith 1.5 35B NVFP4","GLM 4. Flash":"LiteLLM/DGX","Dream-Fixes PR #39":"CapLocked deterministischer Fallback","Tokenize 12h-Cooldown":"MODELLUNABHÄNGIG","dream.num_predict":"Budget"}`
	kws, err := parseKeywords(raw)
	if err != nil {
		t.Fatalf("parseKeywords object-drift failed: %v", err)
	}
	if len(kws) < MinKeywords {
		t.Fatalf("keywords = %v, want >= %d (values of the object)", kws, MinKeywords)
	}
	// Values must be present; keys (long phrases) must NOT leak as keywords.
	for _, k := range kws {
		if k == "CTX-Modellwechsel" {
			t.Errorf("key leaked as keyword: %q", k)
		}
	}
}

// TestParseKeywords_ArrayStillWorks pins that a normal array answer is
// unaffected by the object-drift path.
func TestParseKeywords_ArrayStillWorks(t *testing.T) {
	raw := `["flash attention","KV cache","prompt eviction"]`
	kws, err := parseKeywords(raw)
	if err != nil {
		t.Fatalf("parseKeywords array failed: %v", err)
	}
	if len(kws) != 3 {
		t.Fatalf("keywords = %v, want 3", kws)
	}
}

// TestParseKeywords_ObjectDriftIsCappedAndDeterministic pins the hardening on
// the object-drift path: values are taken in sorted-key order (Go map order is
// randomized) and capped at MaxObjectDriftKeywords — every keyword feeds an
// RRF candidate search.
func TestParseKeywords_ObjectDriftIsCappedAndDeterministic(t *testing.T) {
	raw := `{`
	for i := 19; i >= 0; i-- {
		raw += fmt.Sprintf("%q:%q,", fmt.Sprintf("k%02d", i), fmt.Sprintf("value %02d", i))
	}
	raw = raw[:len(raw)-1] + `}`

	first, err := parseKeywords(raw)
	if err != nil {
		t.Fatalf("parseKeywords: %v", err)
	}
	if len(first) != MaxObjectDriftKeywords {
		t.Fatalf("keywords = %d, want cap %d", len(first), MaxObjectDriftKeywords)
	}
	if first[0] != "value 00" || first[len(first)-1] != fmt.Sprintf("value %02d", MaxObjectDriftKeywords-1) {
		t.Errorf("values not in sorted-key order: %v", first)
	}
	for range 5 {
		again, _ := parseKeywords(raw)
		if !slices.Equal(first, again) {
			t.Fatalf("non-deterministic result: %v vs %v", first, again)
		}
	}
}

// Issue #604: with dream.json_mode=strict the keyword call carries
// response_format json_object, which forces an object; the model wraps the
// array ({"concepts":[...]}), and the regex fallback stored the key as the
// first keyword ("concepts" on 692 of 2609 blocks). The array of a wrapping
// object is the answer, and no key is ever a keyword.
func TestParseKeywords_WrappedArrayTakesTheArrayNotTheKey(t *testing.T) {
	for _, raw := range []string{
		`{"concepts":["flash attention","KV cache","prompt eviction"]}`,
		`{"keywords":["flash attention","KV cache","prompt eviction"]}`,
		` {"concepts": ["flash attention", "KV cache", "prompt eviction"]} `,
		`{"concepts":["flash attention","KV cache","prompt eviction"],"language":"en"}`,
	} {
		kws, err := parseKeywords(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if got := strings.Join(kws, "|"); got != "flash attention|KV cache|prompt eviction" {
			t.Errorf("%s -> %q, want the array without its key", raw, kws)
		}
	}
}

// The regex fallback (invalid escapes, issue #604) salvages the strings that
// are values, never the ones followed by a colon: {"key":"value"} — the
// literal of the prompt that a second model family answered in about 100 of
// 150 cases — yields "value" alone, too few, so the call is retried instead of
// storing "key".
func TestParseKeywords_FallbackSkipsKeys(t *testing.T) {
	for raw, want := range map[string]string{
		`{"key":"value"}`: "value",
		`{"concepts":["C:\safe\env","KV cache","prompt eviction"]}`:   `C:\safe\env|KV cache|prompt eviction`,
		`{"concepts" : ["C:\safe\env", "KV cache", "prompt eviction"]}`: `C:\safe\env|KV cache|prompt eviction`,
		`["C:\safe\env","a: b","prompt eviction"]`:                      `C:\safe\env|a: b|prompt eviction`,
	} {
		kws, err := parseKeywords(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if got := strings.Join(kws, "|"); got != want {
			t.Errorf("%s -> %q, want %q", raw, got, want)
		}
	}
	// The salvage still collapses the valid escapes of a value.
	kws, err := parseKeywords(`{"concepts":["tab\there","quote\"d","C:\safe\env"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(kws, "|"), "tab\there|quote\"d|C:\\safe\\env"; got != want {
		t.Errorf("escapes: %q, want %q", got, want)
	}
}
