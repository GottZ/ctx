package store

import (
	"net"
	"net/url"
	"strings"
	"unicode"

	"github.com/GottZ/ctx/internal/ssrfguard"
)

// ForgeRule names the rule of CheckForgeConfig a forge value breaks.
type ForgeRule int

const (
	// ForgeControlCharacter: a value holds a control character.
	ForgeControlCharacter ForgeRule = iota + 1
	// ForgeOwnerName: owner is no GitHub owner name.
	ForgeOwnerName
	// ForgeRepoName: repo is no GitHub repository name.
	ForgeRepoName
	// ForgeAPIBaseQueryFragment: api_base carries a query or a fragment.
	ForgeAPIBaseQueryFragment
	// ForgeAPIBaseUnparsable: api_base does not parse as a URL.
	ForgeAPIBaseUnparsable
	// ForgeAPIBaseCredentials: api_base carries userinfo.
	ForgeAPIBaseCredentials
	// ForgeAPIBaseScheme: api_base is not https.
	ForgeAPIBaseScheme
	// ForgeAPIBaseNoHost: api_base names no host.
	ForgeAPIBaseNoHost
	// ForgeAPIBaseDeniedHost: api_base names localhost or an IP literal of
	// the SSRF deny-list.
	ForgeAPIBaseDeniedHost
	// ForgeAPIBaseHostForm: the host of api_base is no plain ASCII DNS name
	// and no canonical IP literal.
	ForgeAPIBaseHostForm
)

// ForgeValueError is the refusal of CheckForgeConfig: the rule a value
// breaks, the key it sits under, and a fixed message — the project API's 422
// text, which the sync run's last_error repeats. The message names the key,
// never the value.
type ForgeValueError struct {
	Rule ForgeRule
	Key  string
	msg  string
}

func (e *ForgeValueError) Error() string { return e.msg }

// CheckForgeConfig checks the values of a forge config. The project API
// refuses a write it refuses (create, PATCH, project-provision:
// handler.validateForge), and the sync run refuses a stored row it refuses,
// before its first request (forge.repoRefFromForge) — so a row written before
// a rule existed does not sync either, and what the API stores and what the
// run sends to the forge are checked by the same code (issue #509, review of
// PR #610). It reads nothing from the network: the address a name resolves to
// is the dial-time guard's (internal/ssrfguard, §5.7).
//
// Refused, in this order:
//   - a control character in any value (they reached the row; PostgreSQL
//     refuses a NUL byte in jsonb, the RefuseNUL middleware answers 400 for it
//     in front of the handler);
//   - an owner that is no GitHub owner name and a repo that is no repository
//     name (isForgeOwnerName, isForgeRepoName): the client puts both into the
//     request path, /repos/<owner>/<repo>/…, where a '/', '?', '#', '%', a
//     blank or a dot segment would carry the request — the project's token
//     with it, on a push the issue or comment text — to another path of the
//     forge or into its query;
//   - an api_base with a query or a fragment: the client appends the API path
//     to the string, which would land in the query or the fragment;
//   - an api_base that does not parse as a URL, or carries userinfo — the
//     project row serves its forge config to every member of the scope, and
//     net/http sends userinfo as Basic credentials; the token goes through
//     forge-token-set, sealed (issue #474);
//   - an api_base that is not https, names no host, names localhost or an IP
//     literal of the deny-list (isDeniedHost), or names a host in another
//     form than a plain ASCII DNS name or a canonical IP literal (isPlainHost).
//
// Empty values pass: the API takes a forge config without owner, repo or
// api_base; the run requires owner and repo itself and reads an empty api_base
// as api.github.com.
func CheckForgeConfig(c ForgeConfig) error {
	for _, v := range [...]struct{ key, val string }{{"kind", c.Kind}, {"owner", c.Owner}, {"repo", c.Repo}, {"api_base", c.APIBase}} {
		if strings.IndexFunc(v.val, unicode.IsControl) >= 0 {
			return &ForgeValueError{ForgeControlCharacter, v.key, "forge." + v.key + " must not contain control characters"}
		}
	}
	if c.Owner != "" && !isForgeOwnerName(c.Owner) {
		return &ForgeValueError{ForgeOwnerName, "owner", "forge.owner must be a GitHub owner name: letters, digits, '-' and '_', beginning with a letter or a digit, at most 39 characters"}
	}
	if c.Repo != "" && !isForgeRepoName(c.Repo) {
		return &ForgeValueError{ForgeRepoName, "repo", "forge.repo must be a repository name: letters, digits, '.', '_' and '-', at most 100 characters, not '.' or '..'"}
	}
	if c.APIBase == "" {
		return nil
	}
	return checkForgeAPIBase(c.APIBase)
}

func checkForgeAPIBase(s string) error {
	refuse := func(rule ForgeRule, msg string) error { return &ForgeValueError{rule, "api_base", msg} }
	if strings.ContainsAny(s, "?#") {
		return refuse(ForgeAPIBaseQueryFragment, "forge.api_base must not carry a query or a fragment — the client appends the API path to it, which would land in the query or the fragment")
	}
	u, err := url.Parse(s)
	switch {
	case err != nil:
		return refuse(ForgeAPIBaseUnparsable, "forge.api_base is not a valid URL")
	case u.User != nil:
		return refuse(ForgeAPIBaseCredentials, "forge.api_base must not carry credentials (user:password@) — they would be served to every member of the scope; set the token with forge-token-set instead")
	case u.Scheme != "https":
		return refuse(ForgeAPIBaseScheme, "forge.api_base must be https")
	case u.Hostname() == "":
		return refuse(ForgeAPIBaseNoHost, "forge.api_base must name a host (https://host[:port]/path)")
	case isDeniedHost(u.Hostname()):
		return refuse(ForgeAPIBaseDeniedHost, "forge.api_base must not target a private, loopback or link-local address")
	case !isPlainHost(u.Hostname()):
		return refuse(ForgeAPIBaseHostForm, "forge.api_base host must be a plain ASCII DNS name or a canonical IP literal (an internationalised name in its xn-- form)")
	}
	return nil
}

// isForgeOwnerName reports whether s is a name GitHub gives a user or an
// organisation: ASCII letters, digits and '-', beginning with a letter or a
// digit, at most 39 characters — and '_', which GitHub puts between the name
// of a managed user and its enterprise's short code (mona-cat_octo). Every
// one of these characters is unreserved in a URL path (RFC 3986 §2.3), and no
// such name is a dot segment.
func isForgeOwnerName(s string) bool {
	if s == "" || len(s) > 39 || !isASCIIAlnum(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if c := s[i]; !isASCIIAlnum(c) && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// isForgeRepoName reports whether s is a name GitHub gives a repository:
// ASCII letters, digits, '.', '_' and '-', at most 100 characters — not '.'
// or '..', which GitHub does not take as a name and a URL path reads as a dot
// segment (RFC 3986 §5.2.4). A name that begins with a dot (.github) is one.
func isForgeRepoName(s string) bool {
	if s == "" || len(s) > 100 || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !isASCIIAlnum(c) && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func isASCIIAlnum(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

// isPlainHost reports whether host reads as the same address to every reader:
// a canonical IP literal (net.ParseIP: dotted decimal without leading zeros, or
// IPv6 without a zone), or an ASCII DNS name — labels of letters, digits and
// inner hyphens, no empty label (so no trailing dot), and not every label a
// number as inet_aton reads one. isDeniedHost only recognises the canonical
// forms; net/http maps fullwidth digits and names through IDNA, and resolvers
// accept 127.1, 2130706433 or 0x7f.0.0.1 as 127.0.0.1 (issue #509). The
// dial-time guard refuses all of those dials as well; this keeps the API check
// from naming an address it did not recognise.
func isPlainHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	if host == "" || len(host) > 253 {
		return false
	}
	numeric := true
	for _, label := range strings.Split(host, ".") {
		if !isDNSLabel(label) {
			return false
		}
		numeric = numeric && isInetAtonPart(label)
	}
	return !numeric
}

func isDNSLabel(label string) bool {
	return label != "" && len(label) <= 63 && label[0] != '-' && label[len(label)-1] != '-' &&
		strings.Trim(label, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-") == ""
}

// isInetAtonPart reports whether label is one part of an IPv4 address as
// inet_aton reads it: decimal, octal (leading 0) or hexadecimal (0x).
func isInetAtonPart(label string) bool {
	if len(label) >= 2 && label[0] == '0' && (label[1] == 'x' || label[1] == 'X') {
		return strings.Trim(label[2:], "0123456789abcdefABCDEF") == ""
	}
	return strings.Trim(label, "0123456789") == ""
}

// isDeniedHost reports whether host is a forbidden SSRF target: empty, the
// literal 'localhost', or an IP literal in a private / loopback / link-local /
// unspecified range. The IP branch delegates to ssrfguard.IsDeniedIP — the
// classifier the dial-time guard uses — so the two agree on every canonical IP
// literal (design 07-camo §5, D8). They agree on nothing else: a host that
// names an address in another form — an inet_aton form such as 127.1, a name
// net/http maps through IDNA, an IPv6 zone — is no IP literal to net.ParseIP
// and passes here as a name. CheckForgeConfig refuses those forms with
// isPlainHost after this check (issue #509); without it this check would take
// an address the deny-list did not recognise. A plain name passes; the
// dial-time guard checks the address it resolves to (§5.7).
func isDeniedHost(host string) bool {
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ssrfguard.IsDeniedIP(ip)
}
