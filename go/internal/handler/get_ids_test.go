package handler

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// TestDecodeGetIDs: ids absent or null is no list (get reads its id as
// before); an empty list is a list (and refused for its count); anything but a
// list of strings is an error.
func TestDecodeGetIDs(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		given bool
		n     int
		err   bool
	}{
		{"", false, 0, false},
		{"null", false, 0, false},
		{"[]", true, 0, false},
		{`["a","b"]`, true, 2, false},
		{`"a"`, true, 0, true},
		{`[1]`, true, 0, true},
		{`{"a":1}`, true, 0, true},
		{`[null]`, true, 0, true},
		{`["a",null]`, true, 0, true},
	} {
		ids, given, err := decodeGetIDs(json.RawMessage(tc.raw))
		if given != tc.given || len(ids) != tc.n || (err != nil) != tc.err {
			t.Errorf("decodeGetIDs(%s) = %v, %v, %v; want %d ids, given %v, error %v", tc.raw, ids, given, err, tc.n, tc.given, tc.err)
		}
	}
}

// TestGetIDsRefusal: the bound is 1 to 16 ids; id beside ids, include_archived
// and a list that did not decode are refused; a well-formed request is not.
func TestGetIDsRefusal(t *testing.T) {
	n := func(k int) []string { return make([]string, k) }
	for _, tc := range []struct {
		name string
		req  manageRequest
		ids  []string
		err  error
		want string
	}{
		{"one", manageRequest{}, n(1), nil, ""},
		{"sixteen", manageRequest{}, n(16), nil, ""},
		{"none", manageRequest{}, n(0), nil, "1 to 16"},
		{"seventeen", manageRequest{}, n(17), nil, "1 to 16"},
		{"id beside ids", manageRequest{ID: "x"}, n(1), nil, "exclude"},
		{"include_archived", manageRequest{IncludeArchived: true}, n(1), nil, "include_archived"},
		{"not a list", manageRequest{}, nil, errors.New(getIDsListMsg), "list"},
	} {
		got := getIDsRefusal(tc.req, tc.ids, tc.err)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: refusal %q, want %q", tc.name, got, tc.want)
		}
	}
}
