package store

// The optional `sensitivity` ceiling of a search. These are the
// statement-level gates — they run without a database, so the SQL the feature
// adds is pinned even where no test container is up.
//
// ORDER (backends/trust.go): public 0, internal 1, personal 2, credentials 3 —
// a HIGHER rank is the STRICTER level. The filter is a CEILING (the strictest
// level the caller accepts), so `sensitivity: "internal"` answers ranks 0 and
// 1 and refuses personal/credentials: a caller asking for public can never be
// handed an internal block, whatever the client does with the answer.
//
// The effective level judged is max(block.sensitivity, floor[scope]). The
// statement carries it as two plain binds — the admitted levels and the
// admitted read scopes — because max(a, b) <= c is a <= c AND b <= c, and
// `sensitivity = ANY($levels)` is a form the indexes on the column can serve
// where a CASE over the column was not.

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

// sensitivityPredicateRE captures the argument index of the ceiling's level
// predicate. Its scope half is the statement's `scope = ANY($1)`.
var sensitivityPredicateRE = regexp.MustCompile(`sensitivity = ANY\(\$(\d+)::text\[\]\)`)

func TestSearchSensitivityFilterSQL_NoFilterIsUnchanged(t *testing.T) {
	// Absent filter = the statement before the feature, byte for byte: same
	// SQL, same args, same arg count. A caller that never sends `sensitivity`
	// must not notice the feature exists.
	p := searchParams{Query: "", ReadScopes: []string{"private"}, Limit: 10, Compact: true}
	sql, args := searchBlocksSQL(p)
	if strings.Contains(sql, "sensitivity = ANY(") {
		t.Fatalf("unfiltered statement carries the sensitivity predicate:\n%s", sql)
	}
	// readScopes, grants, limit.
	if len(args) != 3 {
		t.Fatalf("unfiltered arg count = %d, want 3 (readScopes, grants, limit)", len(args))
	}

	// The full-text path is untouched in the same way.
	pf := searchParams{Query: "needle", ReadScopes: []string{"private"}, Limit: 10}
	sqlF, argsF := searchBlocksSQL(pf)
	if strings.Contains(sqlF, "sensitivity = ANY(") {
		t.Fatalf("unfiltered FTS statement carries the sensitivity predicate:\n%s", sqlF)
	}
	if len(argsF) != 4 { // readScopes, query, grants, limit
		t.Fatalf("unfiltered FTS arg count = %d, want 4", len(argsF))
	}
}

func TestSearchSensitivityFilterSQL_PredicateAndBinds(t *testing.T) {
	after := &SearchCursor{UpdatedAt: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC), ID: "11111111-1111-4111-8111-111111111111"}
	p := searchParams{
		Query: "", ReadScopes: []string{"plain", "floored-internal", "floored-personal"},
		Category: "learnings", Limit: 10, Compact: true,
		After: after,
		Sensitivity: &SearchSensitivityCeiling{
			Max: backends.SensInternal,
			Floor: map[string]backends.Sensitivity{
				"floored-personal": backends.SensPersonal,
				"floored-internal": backends.SensInternal,
				// A floor for a scope the caller does not read admits nothing.
				"not-read": backends.SensPublic,
			},
		},
	}
	sql, args := searchBlocksSQL(p)

	m := sensitivityPredicateRE.FindStringSubmatch(sql)
	if m == nil {
		t.Fatalf("no sensitivity predicate in:\n%s", sql)
	}
	if strings.Contains(sql, "CASE sensitivity") || strings.Contains(sql, "array_position(") {
		t.Errorf("the ceiling computes a rank per row again — no index on sensitivity can serve that:\n%s", sql)
	}
	levelsIdx, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatalf("parse levels arg index %q: %v", m[1], err)
	}
	levels, ok := args[levelsIdx-1].([]string)
	if !ok {
		t.Fatalf("levels arg $%d = %T, want []string", levelsIdx, args[levelsIdx-1])
	}
	// The admitted read scopes take the place of the read scopes in $1, and
	// the visibility clause is that one conjunct: no grant arm, no second
	// scope predicate.
	scopes, ok := args[0].([]string)
	if !ok {
		t.Fatalf("$1 = %T, want []string", args[0])
	}
	if !strings.Contains(sql, "AND scope = ANY($1::text[])") || strings.Contains(sql, "OR id = ANY(") {
		t.Errorf("under a ceiling the visibility clause is the plain scope conjunct, without the grant arm:\n%s", sql)
	}
	if n := strings.Count(sql, "scope = ANY("); n != 1 {
		t.Errorf("scope predicates = %d, want 1:\n%s", n, sql)
	}
	if strings.Join(levels, ",") != "public,internal" {
		t.Errorf("levels = %v, want [public internal] (every level at or below the ceiling)", levels)
	}
	// The scope floored to personal is above an internal ceiling and falls
	// out; the one floored to exactly internal stays; a scope without a floor
	// stays. The order is the read scopes', so one input is one statement.
	if strings.Join(scopes, ",") != "plain,floored-internal" {
		t.Errorf("scopes = %v, want [plain floored-internal]", scopes)
	}

	// The keyset cursor survives next to the filter: exactly one row-value
	// comparison, and its two args still carry the cursor's position.
	if n := strings.Count(sql, "(updated_at, id) <"); n != 1 {
		t.Fatalf("keyset comparison count = %d, want 1:\n%s", n, sql)
	}
	if !containsArg(args, after.ID) {
		t.Errorf("cursor id is not bound among %v", args)
	}
	if !containsArg(args, after.UpdatedAt) {
		t.Errorf("cursor timestamp is not bound among %v", args)
	}
}

func TestCeilingBinds(t *testing.T) {
	read := []string{"a", "b"}
	for _, tc := range []struct {
		name       string
		c          SearchSensitivityCeiling
		wantLevels string
		wantScopes string
	}{
		{"public", SearchSensitivityCeiling{Max: backends.SensPublic}, "public", "a,b"},
		{"credentials admits every level", SearchSensitivityCeiling{Max: backends.SensCredentials}, "public,internal,personal,credentials", "a,b"},
		{"a floor above the ceiling takes its scope out",
			SearchSensitivityCeiling{Max: backends.SensPublic, Floor: map[string]backends.Sensitivity{"a": backends.SensInternal}}, "public", "b"},
		{"a credentials floor stays under a credentials ceiling",
			SearchSensitivityCeiling{Max: backends.SensCredentials, Floor: map[string]backends.Sensitivity{"a": backends.SensCredentials}}, "public,internal,personal,credentials", "a,b"},
		{"a floor value that is no level ranks as credentials",
			SearchSensitivityCeiling{Max: backends.SensPersonal, Floor: map[string]backends.Sensitivity{"b": "nonsense"}}, "public,internal,personal", "a"},
		// Sensitivity.Rank reads an unknown name as credentials; as a ceiling
		// that would admit everything.
		{"a ceiling that is no level admits nothing", SearchSensitivityCeiling{Max: "nonsense"}, "", ""},
		{"the zero ceiling admits nothing", SearchSensitivityCeiling{}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			levels, scopes := tc.c.ceilingBinds(read)
			if levels == nil || scopes == nil {
				t.Fatalf("binds = %v / %v: a nil slice binds NULL, and `= ANY(NULL)` is not the empty set by construction", levels, scopes)
			}
			if got := strings.Join(levels, ","); got != tc.wantLevels {
				t.Errorf("levels = %q, want %q", got, tc.wantLevels)
			}
			if got := strings.Join(scopes, ","); got != tc.wantScopes {
				t.Errorf("scopes = %q, want %q", got, tc.wantScopes)
			}
		})
	}
}

// containsArg reports whether v is among args (identity by value equality for
// the scalars the keyset binds).
func containsArg(args []any, v any) bool {
	for _, a := range args {
		if a == v {
			return true
		}
	}
	return false
}
