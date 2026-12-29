package handler

// Achse 02 C-3: the parts of keyset-provision that need no database — the
// shape of a set (size bounds, one label per key, the form of replace_ids and
// client_ref) and the resolution of its scope names to the tenant's full scope names.
//
//	go test -short -run 'TestKeyset' ./internal/handler/

import (
	"fmt"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
)

func ksSpecKey(label, home string, allowed, write []string) keysetKeySpec {
	return keysetKeySpec{Label: label, HomeScope: home, AllowedScopes: allowed, WriteScopes: write}
}

func TestKeysetShapeBoundsAndLabels(t *testing.T) {
	keys := func(n int) []keysetKeySpec {
		out := make([]keysetKeySpec, n)
		for i := range out {
			out[i] = ksSpecKey(fmt.Sprintf("k%02d", i), "a", nil, nil)
		}
		return out
	}
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("s%02d", i)
		}
		return out
	}
	const id = "0195b0a0-0000-7000-8000-000000000601"
	one := func(k keysetKeySpec) keysetProvisionSpec {
		k.Label = "x"
		return keysetProvisionSpec{Keys: []keysetKeySpec{k}}
	}
	for _, tc := range []struct {
		what string
		spec keysetProvisionSpec
		want string // substring of the refusal; "" = accepted
	}{
		{"replace_ids", one(keysetKeySpec{ReplaceIDs: []string{id, strings.ToUpper(id)}}), ""},
		{"replace_ids beside replace_label", one(keysetKeySpec{ReplaceIDs: []string{id}, ReplaceLabel: true}), "not both"},
		{"an empty list beside replace_label", one(keysetKeySpec{ReplaceIDs: []string{}, ReplaceLabel: true}), ""},
		{"no id", one(keysetKeySpec{ReplaceIDs: []string{id, "x"}}), "keys[0]: replace_ids[1] is not a key id"},
		{"an id in another notation", one(keysetKeySpec{ReplaceIDs: []string{"{" + id + "}"}}), "replace_ids[0]"},
		{"label of 100 characters", keysetProvisionSpec{Keys: []keysetKeySpec{ksSpecKey(strings.Repeat("ü", 100), "a", nil, nil)}}, ""},
		{"label of 100 characters and a blank", keysetProvisionSpec{Keys: []keysetKeySpec{ksSpecKey(strings.Repeat("x", 100)+" ", "a", nil, nil)}}, "keys[0]: label is longer than 100 characters"},
		{"client_ref of 64 characters", one(keysetKeySpec{ClientRef: strings.Repeat("ü", 64)}), ""},
		{"client_ref of 65 characters", one(keysetKeySpec{ClientRef: strings.Repeat("ü", 65)}), "longer than 64 characters"},
		{"64 keys", keysetProvisionSpec{Keys: keys(64)}, ""},
		{"65 keys", keysetProvisionSpec{Keys: keys(65)}, "at most 64 keys"},
		{"64 scopes", keysetProvisionSpec{Scopes: names(64)}, ""},
		{"65 scopes", keysetProvisionSpec{Scopes: names(65)}, "at most 64 scopes"},
		{"empty", keysetProvisionSpec{}, "scopes or keys"},
		{"no label", keysetProvisionSpec{Keys: []keysetKeySpec{ksSpecKey("", "a", nil, nil)}}, "label is required"},
		{"label twice", keysetProvisionSpec{Keys: []keysetKeySpec{ksSpecKey("x", "a", nil, nil), ksSpecKey("x", "b", nil, nil)}}, "named twice"},
	} {
		got := checkKeysetShape(tc.spec)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.what, got, tc.want)
		}
	}
}

func TestKeysetNamesResolveToTheTenantsScopes(t *testing.T) {
	spec := keysetProvisionSpec{
		Scopes: []string{"k", "members"},
		Keys: []keysetKeySpec{
			ksSpecKey("m", "members", []string{"k", "acme:main"}, []string{"k"}),
			{Label: "o", HomeScope: "acme:mods", AllowedScopes: []string{"other:x"}, ScopeNarrowing: auth.ScopeNarrowingRequired, ReplaceLabel: true, ClientRef: "ref"},
			{Label: "r", HomeScope: "mods", ReplaceIDs: []string{"id-1"}},
		},
	}
	scopes, keys, msg := resolveKeysetNames("acme", spec)
	if msg != "" {
		t.Fatalf("refused: %s", msg)
	}
	if got := fmt.Sprint(scopes); got != "[acme:k acme:members]" {
		t.Errorf("scopes %s", got)
	}
	got := fmt.Sprintf("%+v", keys)
	want := "[{Label:m HomeScope:acme:members AllowedScopes:[acme:k acme:main] WriteScopes:[acme:k] ScopeNarrowing:required ReplaceLabel:false ReplaceIDs:[] ClientRef:} " +
		"{Label:o HomeScope:acme:mods AllowedScopes:[other:x] WriteScopes:[] ScopeNarrowing:required ReplaceLabel:true ReplaceIDs:[] ClientRef:ref} " +
		"{Label:r HomeScope:acme:mods AllowedScopes:[] WriteScopes:[] ScopeNarrowing:required ReplaceLabel:false ReplaceIDs:[id-1] ClientRef:}]"
	if got != want {
		t.Errorf("keys\n got %s\nwant %s", got, want)
	}

	for _, tc := range []struct {
		what string
		spec keysetProvisionSpec
		want string
	}{
		{"full name in the scope list", keysetProvisionSpec{Scopes: []string{"acme:k"}}, "scopes[0]"},
		{"scope twice", keysetProvisionSpec{Scopes: []string{"k", "k"}}, "named twice"},
		{"upper case", keysetProvisionSpec{Scopes: []string{"K"}}, "scopes[0]"},
		{"underscore", keysetProvisionSpec{Keys: []keysetKeySpec{ksSpecKey("x", "a_b", nil, nil)}}, "keys[0]"},
		{"no home", keysetProvisionSpec{Keys: []keysetKeySpec{ksSpecKey("x", "", nil, nil)}}, "keys[0]"},
		{"reserved", keysetProvisionSpec{Keys: []keysetKeySpec{ksSpecKey("x", "_global", nil, nil)}}, "keys[0]"},
		{"bad allowed", keysetProvisionSpec{Keys: []keysetKeySpec{ksSpecKey("x", "a", []string{"B"}, nil)}}, "keys[0]"},
		{"bad write", keysetProvisionSpec{Keys: []keysetKeySpec{ksSpecKey("x", "a", []string{"a"}, []string{"-a"})}}, "keys[0]"},
	} {
		if _, _, msg := resolveKeysetNames("acme", tc.spec); !strings.Contains(msg, tc.want) || msg == "" {
			t.Errorf("%s: %q, want a refusal naming %q", tc.what, msg, tc.want)
		}
	}
}
