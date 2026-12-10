// Issue #509 (the comment of 2026-11-23 on forge.api_base): validateForge took
// host forms net/http reads as another address, an api_base whose fragment or
// query swallows the API path the client appends, and control characters in a
// forge value (a NUL byte failed the jsonb write with 500 in the handler; the
// RefuseNUL middleware of issue #519 answers 400 for it in front).
//
//	go test ./internal/handler/ -run 'TestValidateForge' -count=1 -v
package handler

import (
	"encoding/json"
	"strings"
	"testing"
)

func forgeJSON(t *testing.T, owner, repo, apiBase string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"kind": "github", "owner": owner, "repo": repo, "api_base": apiBase})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestValidateForgeRefusesHostFormsAnotherReaderMapsElsewhere(t *testing.T) {
	for _, ab := range []string{
		"https://１２７．０．０．１/api/v3",          // fullwidth digits and dots: IDNA maps them to 127.0.0.1
		"https://%EF%BC%91%EF%BC%92%EF%BC%97.0.0.1/", // the same, percent-encoded
		"https://ｌｏｃａｌｈｏｓｔ/api/v3",              // fullwidth localhost
		"https://ghé.example.com/api/v3",             // any other non-ASCII name: its xn-- form is the one to configure
		"https://[fe80::1%25eth0]/api/v3",            // an IPv6 literal with a zone
		"https://2130706433/api/v3",                  // inet_aton forms of 127.0.0.1
		"https://0x7f.0.0.1/api/v3",
		"https://0x7f000001/api/v3",
		"https://127.1/api/v3",
		"https://0177.0.0.1/api/v3",
		"https://localhost./api/v3", // a trailing dot
		"https://ghe.example.com./api/v3",
		"https://ghe..example.com/api/v3",
		"https://ghe_example.com/api/v3",
		"https://-ghe.example.com/api/v3",
		"https://ghe-.example.com/api/v3",
		"https://" + strings.Repeat("a", 64) + ".example.com/api/v3",
	} {
		_, msg := validateForge(forgeJSON(t, "o", "r", ab))
		if !strings.Contains(msg, "plain ASCII DNS name or a canonical IP literal") {
			t.Errorf("api_base %q: %q, want the refusal of a host that is no plain DNS name or canonical IP literal", ab, msg)
		}
	}
}

func TestValidateForgeRefusesQueryAndFragment(t *testing.T) {
	for _, ab := range []string{
		"https://ghe.example.com#x",
		"https://ghe.example.com/api/v3#",
		"https://ghe.example.com?x=",
		"https://ghe.example.com/api/v3?",
		"https://ghe.example.com/api/v3?per_page=100",
	} {
		_, msg := validateForge(forgeJSON(t, "o", "r", ab))
		if !strings.Contains(msg, "query or a fragment") {
			t.Errorf("api_base %q: %q, want the refusal of a query or a fragment", ab, msg)
		}
	}
}

func TestValidateForgeRefusesControlCharacters(t *testing.T) {
	for _, tc := range []struct{ key, owner, repo, apiBase string }{
		{"owner", "o\x00", "r", ""},
		{"owner", "o\x7f", "r", ""},
		{"repo", "o", "r\n", ""},
		{"repo", "o", "r\u0085", ""}, // C1 control (NEL)
		{"api_base", "o", "r", "https://ghe.example.com/api/v3\x00"},
		{"api_base", "o", "r", "https://ghe.example.com/api/v3\t"},
	} {
		_, msg := validateForge(forgeJSON(t, tc.owner, tc.repo, tc.apiBase))
		if want := "forge." + tc.key + " must not contain control characters"; msg != want {
			t.Errorf("%s=%q/%q/%q: %q, want %q", tc.key, tc.owner, tc.repo, tc.apiBase, msg, want)
		}
	}
	raw, _ := json.Marshal(map[string]string{"kind": "git\x00hub", "owner": "o", "repo": "r"})
	if _, msg := validateForge(raw); msg != "forge.kind must not contain control characters" {
		t.Errorf("kind with a NUL byte: %q, want the control-character refusal", msg)
	}
}

func TestValidateForgeKeepsPlainHosts(t *testing.T) {
	for _, ab := range []string{
		"",
		"https://api.github.com",
		"https://ghe.example.com/api/v3",
		"https://ghe.example.com/api/v3/",
		"https://GHE.Example.COM:8443/api/v3",
		"https://xn--gh-bja.example.com/api/v3",
		"https://git-hub.example.com/api/v3",
		"https://123.example.com/api/v3",
		"https://0x1.example.com/api/v3",
		"https://8.8.8.8/api/v3",
		"https://[2606:4700:4700::1111]/api/v3",
	} {
		stored, msg := validateForge(forgeJSON(t, "o", "r", ab))
		if msg != "" || stored == nil {
			t.Errorf("api_base %q: %q, want it accepted", ab, msg)
		}
	}
	// The deny-list keeps its own message for the forms it always refused.
	for _, ab := range []string{"https://localhost/api/v3", "https://LOCALHOST/", "https://127.0.0.1/", "https://[::1]/", "https://10.0.0.1/"} {
		if _, msg := validateForge(forgeJSON(t, "o", "r", ab)); !strings.Contains(msg, "private, loopback or link-local") {
			t.Errorf("api_base %q: %q, want the deny-list refusal", ab, msg)
		}
	}
}
