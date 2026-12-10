// Issue #509 (the comment of 2026-11-23 on forge.api_base): validateForge took
// host forms net/http reads as another address, an api_base whose fragment or
// query swallows the API path the client appends, and control characters in a
// forge value (a NUL byte failed the jsonb write with 500 in the handler; the
// RefuseNUL middleware of issue #519 answers 400 for it in front). Owner and
// repo had no rule of their own; the client puts them into the request path
// (review of PR #610). The rules are store.CheckForgeConfig's, which the sync
// run applies to a stored row as well.
//
//	go test ./internal/handler/ -run 'TestValidateForge' -count=1 -v
package handler

import (
	"encoding/json"
	"os"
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
		{"api_base", "o", "r", "https://ghe.example.com/api\u0085"}, // C1 control (NEL): url.Parse takes it, the client sent it as %C2%85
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

// The client puts owner and repo into the request path (/repos/<owner>/<repo>/…):
// a '/', '?', '#', '%', a blank or a dot segment there moves the request, the
// project's token with it, to another path of the forge or into its query.
// Owner and repo take what GitHub takes as an owner and a repository name.
func TestValidateForgeRefusesOwnerRepoThatChangeTheURL(t *testing.T) {
	ownerMsg := "forge.owner must be a GitHub owner name"
	repoMsg := "forge.repo must be a repository name"
	for _, tc := range []struct{ owner, repo, want string }{
		{"o#", "r", ownerMsg},
		{"o", "r?x=", repoMsg},
		{"..", "r", ownerMsg},
		{".", "r", ownerMsg},
		{"o", "..", repoMsg},
		{"o", ".", repoMsg},
		{"o/x", "r", ownerMsg},
		{"o", "r/issues", repoMsg},
		{"o/../../x", "r", ownerMsg},
		{"o", "r/issues/1/comments#", repoMsg},
		{"o%2Fx", "r", ownerMsg},
		{"o", "%2e%2e", repoMsg},
		{"o x", "r", ownerMsg},
		{"o", "r\\x", repoMsg},
		{"-o", "r", ownerMsg},
		{"o.x", "r", ownerMsg},
		{strings.Repeat("a", 40), "r", ownerMsg},
		{"o", strings.Repeat("r", 101), repoMsg},
		{"o\u202e", "r", ownerMsg}, // a bidi override is a format character, not a control character
		{"o", "ré", repoMsg},
	} {
		_, msg := validateForge(forgeJSON(t, tc.owner, tc.repo, ""))
		if !strings.HasPrefix(msg, tc.want) {
			t.Errorf("owner %q, repo %q: %q, want %q…", tc.owner, tc.repo, msg, tc.want)
		}
	}
	for _, tc := range []struct{ owner, repo string }{
		{"my-org", "repo.name_1"},
		{"mona-cat_octo", ".github"}, // a managed user: GitHub appends _<shortcode>
		{"O-1", "r.git"},
		{strings.Repeat("a", 39), strings.Repeat("r", 100)},
		{"", ""}, // the API takes a forge config without them; the sync requires both
	} {
		if stored, msg := validateForge(forgeJSON(t, tc.owner, tc.repo, "https://ghe.example.com/api/v3")); msg != "" || stored == nil {
			t.Errorf("owner %q, repo %q: %q, want it accepted", tc.owner, tc.repo, msg)
		}
	}
}

// An api_base without a host was refused with the deny-list's message
// (isDeniedHost("") is true): right refusal, wrong reason.
func TestValidateForgeNamesAMissingHost(t *testing.T) {
	for _, ab := range []string{"https:ghe.example.com", `https:\\ghe.example.com/`, "https:///api/v3", "https://:443/api/v3"} {
		if _, msg := validateForge(forgeJSON(t, "o", "r", ab)); msg != "forge.api_base must name a host (https://host[:port]/path)" {
			t.Errorf("api_base %q: %q, want the refusal of an api_base without a host", ab, msg)
		}
	}
}

// TestValidateForgeReadsTheSharedForgeTable holds the API's check to the
// table the sync run's reading of a stored row is held to as well
// (forge.TestRepoRefFromForgeReadsTheSharedForgeTable): what the API refuses,
// the run refuses, row for row.
func TestValidateForgeReadsTheSharedForgeTable(t *testing.T) {
	b, err := os.ReadFile("../store/testdata/forge_values.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Why     string `json:"why"`
		Owner   string `json:"owner"`
		Repo    string `json:"repo"`
		APIBase string `json:"api_base"`
		Accept  bool   `json:"accept"`
	}
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) < 100 {
		t.Fatalf("the forge value table holds %d rows, want the full table", len(rows))
	}
	for _, r := range rows {
		_, msg := validateForge(forgeJSON(t, r.Owner, r.Repo, r.APIBase))
		if got := msg == ""; got != r.Accept {
			t.Errorf("%s (owner %q, repo %q, api_base %q): %q, want accept=%v", r.Why, r.Owner, r.Repo, r.APIBase, msg, r.Accept)
		}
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
