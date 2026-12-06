package handler

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
)

// narrowKey is a key with every field a narrowing may or may not touch set.
func narrowKey() *auth.AuthResult {
	return &auth.AuthResult{
		ApiKeyID:      "11111111-1111-1111-1111-111111111111",
		HomeScope:     "work",
		AllowedScopes: []string{"shared", "default:k"},
		ReadScopes:    []string{"work", "shared", "default:k", "two:main"},
		IsValid:       true,
		IsAdmin:       true,
		TenantID:      "00000000-0000-0000-0000-0000000d3fa0",
		TenantRole:    auth.RoleOwner,
		WriteScopes:   []string{"default:k"},
		ConfirmWrites: true,
		PrincipalID:   "22222222-2222-2222-2222-222222222222",
	}
}

func narrowReq(method, target, read, write string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	if read != "" {
		r.Header.Set(HeaderReadScopes, read)
	}
	if write != "" {
		r.Header.Set(HeaderWriteScope, write)
	}
	return r
}

// TestNarrowAuthLeavesTheKeyAlone: an unnarrowed request runs with the key's
// own AuthResult (the same pointer); a narrowed one gets a copy in which only
// the read set, the admin tier and the tenant role change — home scope,
// allowed and write scopes, tenant, principal and key id stay the key's
// (backend chain, quota, settings overlay and the #555 recheck hang on them)
// — and the key's AuthResult itself is not modified.
func TestNarrowAuthLeavesTheKeyAlone(t *testing.T) {
	ar := narrowKey()
	got, rej := narrowAuth(narrowReq(http.MethodPost, "/api/search", "", ""), ar)
	if rej != nil || got != ar {
		t.Fatalf("unnarrowed: got %p (rej %v), want the key's own AuthResult %p", got, rej, ar)
	}

	got, rej = narrowAuth(narrowReq(http.MethodPost, "/api/store", "two:main,default:k", "default:k"), ar)
	if rej != nil {
		t.Fatalf("narrowed: refused %+v", rej)
	}
	if got == ar {
		t.Fatal("narrowed: the key's own AuthResult came back")
	}
	if !slices.Equal(got.ReadScopes, []string{"two:main", "default:k"}) || got.IsAdmin || got.TenantRole != auth.RoleMember {
		t.Errorf("narrowed: read %v admin %v role %q, want [two:main default:k] false member", got.ReadScopes, got.IsAdmin, got.TenantRole)
	}
	if got.HomeScope != "work" || !slices.Equal(got.AllowedScopes, ar.AllowedScopes) || !slices.Equal(got.WriteScopes, ar.WriteScopes) ||
		got.TenantID != ar.TenantID || got.PrincipalID != ar.PrincipalID || got.ApiKeyID != ar.ApiKeyID || !got.ConfirmWrites || !got.IsValid {
		t.Errorf("narrowed: a field of the key changed: %+v", got)
	}
	n := got.Narrowed
	if n == nil || !slices.Equal(n.Read, []string{"two:main", "default:k"}) || n.Write != "default:k" || !slices.Equal(n.Writable, []string{"default:k"}) {
		t.Errorf("narrowed: Narrowed %+v, want read [two:main default:k], write default:k, writable [default:k]", n)
	}
	if want := narrowKey(); !slices.Equal(ar.ReadScopes, want.ReadScopes) || !ar.IsAdmin || ar.TenantRole != auth.RoleOwner || ar.Narrowed != nil {
		t.Errorf("the key's AuthResult was modified: %+v", ar)
	}
}

// TestNarrowAuthRefusesAnEscapedPath: the route rule compares the request
// path byte for byte, and a path sent with percent escapes is refused — the
// router matches the escaped form (chi routes on RawPath), so a decoded path
// that reads like a listed route does not say which handler runs.
func TestNarrowAuthRefusesAnEscapedPath(t *testing.T) {
	for _, target := range []string{"/api/who%61mi", "/api/%73earch", "/api%2Fsearch"} {
		r := narrowReq(http.MethodPost, target, "work", "")
		if target == "/api/who%61mi" {
			r.Method = http.MethodGet
		}
		if r.URL.RawPath == "" {
			t.Fatalf("premise: %s parses without RawPath", target)
		}
		_, rej := narrowAuth(r, narrowKey())
		if rej == nil || rej.Status != http.StatusForbidden || rej.Code != "scope_narrowing_route" {
			t.Errorf("%s narrowed: %+v, want 403 scope_narrowing_route", target, rej)
		}
	}
	// The method is part of the rule.
	if _, rej := narrowAuth(narrowReq(http.MethodHead, "/api/whoami", "work", ""), narrowKey()); rej == nil || rej.Code != "scope_narrowing_route" {
		t.Errorf("HEAD /api/whoami narrowed: %+v, want 403 scope_narrowing_route", rej)
	}
}
