// CheckForgeConfig is the one check of a forge config's values (issue #509,
// PR #610): the project API's writes and the sync run's reading of a stored
// row both call it. testdata/forge_values.json is the table every reader is
// held to — this file, handler.validateForge (project_forge_forms_test.go) and
// forge.repoRefFromForge (sync_test.go) each send every row through and
// expect the same verdict, so the two readers agree with each other.
//
//	go test ./internal/store/ -run 'TestCheckForgeConfig|TestIsDeniedHost' -count=1 -v
package store

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

// forgeValueRow is one row of testdata/forge_values.json: a forge config of
// kind github and whether a reader takes it.
type forgeValueRow struct {
	Why     string `json:"why"`
	Owner   string `json:"owner"`
	Repo    string `json:"repo"`
	APIBase string `json:"api_base"`
	Accept  bool   `json:"accept"`
}

func readForgeValueTable(t *testing.T) []forgeValueRow {
	t.Helper()
	b, err := os.ReadFile("testdata/forge_values.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []forgeValueRow
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) < 100 {
		t.Fatalf("the forge value table holds %d rows, want the full table", len(rows))
	}
	return rows
}

func TestCheckForgeConfigTable(t *testing.T) {
	for _, r := range readForgeValueTable(t) {
		err := CheckForgeConfig(ForgeConfig{Kind: "github", Owner: r.Owner, Repo: r.Repo, APIBase: r.APIBase})
		if got := err == nil; got != r.Accept {
			t.Errorf("%s (owner %q, repo %q, api_base %q): err %v, want accept=%v", r.Why, r.Owner, r.Repo, r.APIBase, err, r.Accept)
		}
		var fe *ForgeValueError
		if err != nil && !errors.As(err, &fe) {
			t.Errorf("%s: %T, want a *ForgeValueError", r.Why, err)
		}
	}
}

// A refusal names the key and the rule, and its message carries nothing of
// the value: the project API answers with it, the sync run's last_error
// names it.
func TestCheckForgeConfigNamesKeyAndRule(t *testing.T) {
	for _, tc := range []struct {
		c    ForgeConfig
		key  string
		rule ForgeRule
	}{
		{ForgeConfig{Kind: "git\x00hub"}, "kind", ForgeControlCharacter},
		{ForgeConfig{Owner: "o\u0085x"}, "owner", ForgeControlCharacter},
		{ForgeConfig{Owner: "o#secret"}, "owner", ForgeOwnerName},
		{ForgeConfig{Owner: "o", Repo: "secret?x="}, "repo", ForgeRepoName},
		{ForgeConfig{APIBase: "https://ghe.example.com/secret?x="}, "api_base", ForgeAPIBaseQueryFragment},
		{ForgeConfig{APIBase: "https://ghe.example.com%zz/secret"}, "api_base", ForgeAPIBaseUnparsable},
		{ForgeConfig{APIBase: "https://user:secret@ghe.example.com/"}, "api_base", ForgeAPIBaseCredentials},
		{ForgeConfig{APIBase: "http://secret.example.com/"}, "api_base", ForgeAPIBaseScheme},
		{ForgeConfig{APIBase: "https:secret.example.com"}, "api_base", ForgeAPIBaseNoHost},
		{ForgeConfig{APIBase: "https://:443/secret"}, "api_base", ForgeAPIBaseNoHost},
		{ForgeConfig{APIBase: "https://169.254.169.254/secret"}, "api_base", ForgeAPIBaseDeniedHost},
		{ForgeConfig{APIBase: "https://secret.example.com./"}, "api_base", ForgeAPIBaseHostForm},
	} {
		var fe *ForgeValueError
		if err := CheckForgeConfig(tc.c); !errors.As(err, &fe) {
			t.Errorf("%+v: %v, want a *ForgeValueError", tc.c, err)
			continue
		}
		if fe.Key != tc.key || fe.Rule != tc.rule {
			t.Errorf("%+v: key %q rule %d, want key %q rule %d", tc.c, fe.Key, fe.Rule, tc.key, tc.rule)
		}
		if !strings.HasPrefix(fe.Error(), "forge."+tc.key+" ") || strings.Contains(fe.Error(), "secret") {
			t.Errorf("%+v: message %q, want it to name forge.%s and nothing of the value", tc.c, fe.Error(), tc.key)
		}
	}
	// Empty values pass: the API takes a forge config without them, and the
	// sync run requires owner and repo itself.
	if err := CheckForgeConfig(ForgeConfig{}); err != nil {
		t.Errorf("an empty forge config: %v, want it accepted", err)
	}
}

// TestIsDeniedHost probes the validate-time host string check (moved here
// from internal/handler with isDeniedHost). It has no dialer, so the
// dial-time mutation cannot reach it. Its own branch is the literal
// 'localhost' — the IP branch delegates to ssrfguard.IsDeniedIP, tested in
// that package; dropping the strings.EqualFold(host, "localhost") branch
// turns 'localhost' and its case variants red.
func TestIsDeniedHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
		why  string
	}{
		// The own branch: the literal name, case-insensitively, and the empty
		// host (a URL without an authority is never a valid api_base).
		{"localhost", true, "literal localhost"},
		{"LOCALHOST", true, "localhost is case-insensitive"},
		{"LocalHost", true, "localhost is case-insensitive"},
		{"", true, "empty host"},
		// The delegating branch: IP literals across every denied range.
		{"127.0.0.1", true, "IPv4 loopback"},
		{"127.13.37.1", true, "IPv4 loopback, whole /8"},
		{"::1", true, "IPv6 loopback"},
		{"10.0.0.1", true, "RFC1918 10/8"},
		{"172.16.0.1", true, "RFC1918 172.16/12"},
		{"192.168.1.1", true, "RFC1918 192.168/16"},
		{"fd00::1", true, "IPv6 unique local"},
		{"169.254.169.254", true, "link-local, the cloud metadata endpoint"},
		{"fe80::1", true, "IPv6 link-local"},
		{"0.0.0.0", true, "unspecified"},
		{"::", true, "IPv6 unspecified"},
		// Public targets pass — a validator that denies everything is useless.
		{"api.github.com", false, "public hostname"},
		{"8.8.8.8", false, "public IPv4"},
		{"2606:4700:4700::1111", false, "public IPv6"},
		// A hostname that RESOLVES privately still passes here by design: the
		// string check cannot see DNS. The dial-time guard re-checks it.
		{"internal.corp.example", false, "non-IP hostname, deferred to the dial-time guard"},
	}
	for _, tc := range cases {
		if got := isDeniedHost(tc.host); got != tc.want {
			t.Errorf("isDeniedHost(%q) = %v, want %v (%s)", tc.host, got, tc.want, tc.why)
		}
	}
}
