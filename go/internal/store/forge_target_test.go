package store

import (
	"encoding/json"
	"testing"
)

// TestSameForgeTarget: a forge token belongs to the target it was set for —
// the API base in the client's normal form, owner and repo (forgeTarget).
// Another spelling of the same target keeps it, another target does not.
func TestSameForgeTarget(t *testing.T) {
	const a = `{"kind":"github","owner":"o","repo":"r","api_base":"https://ghe.example.com/api/v3"}`
	for _, c := range []struct {
		name string
		b    string
		same bool
	}{
		{"identical", a, true},
		{"trailing slash", `{"kind":"github","owner":"o","repo":"r","api_base":"https://ghe.example.com/api/v3/"}`, true},
		{"host in upper case", `{"kind":"github","owner":"o","repo":"r","api_base":"https://GHE.example.com/api/v3"}`, true},
		{"scheme in upper case", `{"kind":"github","owner":"o","repo":"r","api_base":"HTTPS://ghe.example.com/api/v3"}`, true},
		{"default port named", `{"kind":"github","owner":"o","repo":"r","api_base":"https://ghe.example.com:443/api/v3"}`, true},
		{"owner and repo in another case", `{"kind":"github","owner":"O","repo":"R","api_base":"https://ghe.example.com/api/v3"}`, true},
		{"kind left out", `{"owner":"o","repo":"r","api_base":"https://ghe.example.com/api/v3"}`, true},
		{"key order", `{"api_base":"https://ghe.example.com/api/v3","repo":"r","owner":"o","kind":"github"}`, true},
		{"another host", `{"kind":"github","owner":"o","repo":"r","api_base":"https://ghe2.example.com/api/v3"}`, false},
		{"a subdomain", `{"kind":"github","owner":"o","repo":"r","api_base":"https://x.ghe.example.com/api/v3"}`, false},
		{"another port", `{"kind":"github","owner":"o","repo":"r","api_base":"https://ghe.example.com:8443/api/v3"}`, false},
		{"another scheme", `{"kind":"github","owner":"o","repo":"r","api_base":"http://ghe.example.com/api/v3"}`, false},
		{"another path", `{"kind":"github","owner":"o","repo":"r","api_base":"https://ghe.example.com/api/v4"}`, false},
		{"path in another case", `{"kind":"github","owner":"o","repo":"r","api_base":"https://ghe.example.com/API/v3"}`, false},
		{"another owner", `{"kind":"github","owner":"p","repo":"r","api_base":"https://ghe.example.com/api/v3"}`, false},
		{"another repo", `{"kind":"github","owner":"o","repo":"s","api_base":"https://ghe.example.com/api/v3"}`, false},
		{"another kind", `{"kind":"gitlab","owner":"o","repo":"r","api_base":"https://ghe.example.com/api/v3"}`, false},
		{"api_base left out", `{"kind":"github","owner":"o","repo":"r"}`, false},
		{"null", `null`, false},
		{"api_base unparsable", `{"kind":"github","owner":"o","repo":"r","api_base":"https://ghe.example.com:x/api/v3"}`, false},
		{"a key in two spellings", `{"kind":"github","owner":"o","repo":"r","api_base":"https://ghe.example.com/api/v3","API_BASE":"https://ghe.example.com/api/v3"}`, false},
	} {
		if got := SameForgeTarget(json.RawMessage(a), json.RawMessage(c.b)); got != c.same {
			t.Errorf("%s: SameForgeTarget = %v, want %v", c.name, got, c.same)
		}
		if got := SameForgeTarget(json.RawMessage(c.b), json.RawMessage(a)); got != c.same {
			t.Errorf("%s (reversed): SameForgeTarget = %v, want %v", c.name, got, c.same)
		}
	}
	// A path net/url escapes: the client trims the raw string, then net/http
	// sends the escaped path of what it parses. A trailing %2F stays on the
	// wire (/x%7C%2F/repos/…, /x%7C/repos/… without it).
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"https://h.example.com/x|%2F", "https://h.example.com/x|", false},
		{"https://h.example.com/x|%2F", "https://h.example.com/x|/", false},
		{"https://h.example.com/x|", "https://h.example.com/x|/", true},
		{"https://h.example.com/x|", "https://h.example.com/x%7C", true},
	} {
		fa := json.RawMessage(`{"owner":"o","repo":"r","api_base":"` + c.a + `"}`)
		fb := json.RawMessage(`{"owner":"o","repo":"r","api_base":"` + c.b + `"}`)
		if got := SameForgeTarget(fa, fb); got != c.same {
			t.Errorf("%s against %s: SameForgeTarget = %v, want %v", c.a, c.b, got, c.same)
		}
	}
	// An absent api_base is api.github.com, as the client reads it.
	if !SameForgeTarget(json.RawMessage(`{"owner":"o","repo":"r"}`), json.RawMessage(`{"owner":"o","repo":"r","api_base":"https://api.github.com/"}`)) {
		t.Error("an absent api_base and https://api.github.com/ are not one target")
	}
}
