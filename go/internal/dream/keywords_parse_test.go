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
	kws, _, err := parseKeywords(raw)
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
	kws, _, err := parseKeywords(raw)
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

	first, _, err := parseKeywords(raw)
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
		again, _, _ := parseKeywords(raw)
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
		kws, _, err := parseKeywords(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if got := strings.Join(kws, "|"); got != "flash attention|KV cache|prompt eviction" {
			t.Errorf("%s -> %q, want the array without its key", raw, kws)
		}
	}
}

// The regex fallback (invalid escapes, issue #604) salvages the strings that
// are values, never the ones followed by a colon. (The valid {"key":"value"}
// no longer reaches it: TestParseKeywords_ObjectWithoutKeywordsIsAParseError.)
func TestParseKeywords_FallbackSkipsKeys(t *testing.T) {
	for raw, want := range map[string]string{
		`{"concepts":["C:\safe\env","KV cache","prompt eviction"]}`:     `C:\safe\env|KV cache|prompt eviction`,
		`{"concepts" : ["C:\safe\env", "KV cache", "prompt eviction"]}`: `C:\safe\env|KV cache|prompt eviction`,
		`["C:\safe\env","a: b","prompt eviction"]`:                      `C:\safe\env|a: b|prompt eviction`,
	} {
		kws, _, err := parseKeywords(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if got := strings.Join(kws, "|"); got != want {
			t.Errorf("%s -> %q, want %q", raw, got, want)
		}
	}
	// The salvage still collapses the valid escapes of a value.
	kws, _, err := parseKeywords(`{"concepts":["tab\there","quote\"d","C:\safe\env"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(kws, "|"), "tab\there|quote\"d|C:\\safe\\env"; got != want {
		t.Errorf("escapes: %q, want %q", got, want)
	}
}

// Issue #604: every dream-keywords row names the shape its answer came in
// (metadata.parse_format), one token per branch of parseKeywords, so the
// answer shapes of a prompt version can be counted. An answer without
// keywords names none.
func TestParseKeywords_FormatToken(t *testing.T) {
	// The tokens as they land in the column, not the constants: a renamed
	// token splits the counts of one shape across two names.
	for _, tc := range []struct{ raw, format, want string }{
		{`["flash attention","KV cache","prompt eviction"]`, "array", "flash attention|KV cache|prompt eviction"},
		{`{"keywords":["flash attention","KV cache","prompt eviction"]}`, "wrapped", "flash attention|KV cache|prompt eviction"},
		{`{"gamma":"G1","alpha":"A1","beta":"B1"}`, "object-values", "A1|B1|G1"},
		{`{"keywords":["C:\safe\env","KV cache","prompt eviction"]}`, "salvage", `C:\safe\env|KV cache|prompt eviction`},
		{`{"concepts":["a1","a2"],"related":["b1"]}`, "object-arrays", "a1|a2|b1"},
		{`{"k":"v1","k":"v2","k":"v3"}`, "object-values", "v1|v2|v3"},
	} {
		kws, format, err := parseKeywords(tc.raw)
		if err != nil {
			t.Fatalf("%s: %v", tc.raw, err)
		}
		if format != tc.format || strings.Join(kws, "|") != tc.want {
			t.Errorf("%s -> %q (%s), want %q (%s)", tc.raw, kws, format, tc.want, tc.format)
		}
	}
	for _, raw := range []string{"", "  ", `{"x":`, `{"key":"value"}`} {
		if kws, format, err := parseKeywords(raw); err == nil || format != "" {
			t.Errorf("%q -> %q (%q, err %v), want an error and no token", raw, kws, format, err)
		}
	}
}

// Issue #604: a valid JSON object that wraps no array of strings and holds
// fewer than MinKeywords non-empty string values is not a keyword answer.
// Before, the regex salvage took its values — "value" of the placeholder the
// prompt used to quote, the message of an error object the model invented, a
// title it echoed — and once every attempt came back like that, fillKeywords stored
// them ahead of the tokenizer terms. Of the 1 044 recorded live answers 41
// are such objects; 39 of them used to give keywords, four were accepted
// with an error message, its type and its code as the keywords.
func TestParseKeywords_ObjectWithoutKeywordsIsAParseError(t *testing.T) {
	for _, raw := range []string{
		`{"key":"value"}`,
		`{"error": "The model's maximum context length is 32768 tokens. Please reduce the length of the input."}`,
		`{"error":{"message":"Your token team does not have permission to view this resource.","type":"invalid_request_error","code":"access_denied"}}`,
		`{"Glacier notes":"Glacier notes"}`,
		`{"homecore Streaming-Subnet v6-Lücke": "Filter-AAAA-Bypass greift nicht"}`,
		`{"concepts":[]}`,
		`{"items":[{"keyword":"a"},{"keyword":"b"},{"keyword":"c"}]}`,
		`{"type":"object","properties":{"concepts":{"type":"array","items":{"type":"string"}},"required":["concepts"]},"additionalProperties":false}`,
		`{"key":"value","a":null,"b":null}`,
		`{"error":"Access denied","type":null,"code":null}`,
		`{"error":"Access denied","type":"","code":""}`,
		`{"key":"value","a":"","b":" "}`,
		// A wrapped list of nothing but keys of the answer: the top-level
		// "required" of an echoed schema, the wrapper's own name.
		`{"type":"object","properties":{"keywords":{"type":"array","items":{"type":"string"}}},"required":["keywords"]}`,
		`{"required":["concepts"],"properties":{"concepts":{}}}`,
		`{"keywords":["keywords"]}`,
	} {
		kws, format, err := parseKeywords(raw)
		if err == nil || kws != nil || format != "" {
			t.Errorf("%s -> %q (%q, err %v), want a parse error and nothing else", raw, kws, format, err)
		}
	}
}

// Issue #604: the objects that do carry keywords beside the single wrapper —
// the strings of their arrays in the order the answer emits them, at any
// depth, and the values of a pair object whose repeated keys the decoded map
// collapses below MinKeywords — keep them, and no key becomes one.
func TestParseKeywords_ObjectArraysAndRepeatedPairs(t *testing.T) {
	for raw, want := range map[string]string{
		`{"related":["b1","b2"],"concepts":["a1","a2"]}`:                                                "b1|b2|a1|a2",
		`{"result":{"concepts":["a1","a2","a3"]}}`:                                                      "a1|a2|a3",
		`{"title":"T","concepts":["a1","a2"],"related":["b1"]}`:                                         "a1|a2|b1",
		`{"keywords":["keywords","search index","Traefik"],"Traefik":{}}`:                               "keywords|search index|Traefik",
		`{"topics":{"Traefik":["Traefik","TLS","ACME","Reverse Proxy"]}}`:                               "Traefik|TLS|ACME|Reverse Proxy",
		`{"Verhältnis-Gates":"VG","covermode":"CA","Verhältnis-Gates":"CPU-Gate","covermode":"atomic"}`: "VG|CA|CPU-Gate|atomic",
		// Repeated keys give their values up to MaxObjectDriftKeywords, as
		// distinct keys do.
		`{"k":"v1","k":"v2","k":"v3","k":"v4","k":"v5","k":"v6","k":"v7","k":"v8","k":"v9","k":"v10"}`: "v1|v2|v3|v4|v5|v6|v7|v8",
	} {
		kws, _, err := parseKeywords(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if got := strings.Join(kws, "|"); got != want {
			t.Errorf("%s -> %q, want %q", raw, got, want)
		}
	}
}

// Issue #604: with dream.json_mode=strict the keyword call carries the JSON-
// mode marker, which forces one object, while the prompt asked for a bare
// array and quoted {"key":"value"} as the wrong form. The production model
// resolved the contradiction by wrapping the array under a key of its choice,
// by answering pairs, or by inventing an error object. The prompt now asks for
// the object the wire forces and names its key; its example is that shape and
// is read as the array, without the key.
func TestKeywordSystemPrompt_AsksForTheKeywordsObject(t *testing.T) {
	if !strings.Contains(keywordSystemPrompt, `Output ONLY a JSON object of the form {"keywords":["..."]}`) {
		t.Errorf("rule 1 does not ask for the object {\"keywords\":[...]}:\n%s", keywordSystemPrompt)
	}
	for _, gone := range []string{"JSON array of strings", "START with [", `{"key":"value"}`, "flat array"} {
		if strings.Contains(keywordSystemPrompt, gone) {
			t.Errorf("the prompt still contains %q, which asks for the array the wire does not allow", gone)
		}
	}
	const lead = "Example output: "
	i := strings.LastIndex(keywordSystemPrompt, lead)
	if i < 0 {
		t.Fatal("the prompt shows no example output")
	}
	kws, format, err := parseKeywords(keywordSystemPrompt[i+len(lead):])
	if err != nil || format != "wrapped" || slices.Contains(kws, "keywords") || len(kws) < MinKeywords {
		t.Errorf("the example parses as %q (%q, err %v), want the wrapped array without its key", kws, format, err)
	}
}
