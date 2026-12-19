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

// TestCeilingWalkChoice pins which statement a search under a ceiling sends
// for each reading of the indexes (ceilingWalk): the level walk below
// `credentials` while the index of migration 206 its arms read stands (the
// one with the category for a listing with a category), the scope walk of
// migration 195 under `credentials`, and searchBlocksSQL's statement, sent
// for a custom plan, wherever a walk could read past its page or its index
// does not stand. Without the field nothing changes with the third index.
func TestCeilingWalkChoice(t *testing.T) {
	all := listIndexes{scope: true, category: true, sensitivity: true, sensitivityCategory: true}
	cluster := "topic"
	ceil := func(max backends.Sensitivity) *SearchSensitivityCeiling {
		return &SearchSensitivityCeiling{Max: max, Floor: map[string]backends.Sensitivity{"floored": backends.SensPersonal}}
	}
	base := searchParams{ReadScopes: []string{"a", "floored"}, Limit: 10, Compact: true, ProbeNext: true}
	with := func(f func(*searchParams)) searchParams {
		p := base
		f(&p)
		return p
	}
	for _, c := range []struct {
		name string
		p    searchParams
		ix   listIndexes
		want int
	}{
		{"public", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPublic) }), all, ceilingLevelsWalk},
		{"personal", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPersonal) }), all, ceilingLevelsWalk},
		{"personal, only the index of 206", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPersonal) }), listIndexes{sensitivity: true}, ceilingLevelsWalk},
		{"personal without the index of 206", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPersonal) }), listIndexes{scope: true, category: true}, ceilingNoWalk},
		{"personal without the index of 206, with its category index", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPersonal) }), listIndexes{scope: true, category: true, sensitivityCategory: true}, ceilingNoWalk},
		{"personal with a category", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPersonal); p.Category = "c" }), all, ceilingLevelsWalk},
		{"public with a category, only its index of 206", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPublic); p.Category = "c" }), listIndexes{sensitivityCategory: true}, ceilingLevelsWalk},
		{"personal with a category, without its index of 206", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPersonal); p.Category = "c" }), listIndexes{scope: true, category: true, sensitivity: true}, ceilingNoWalk},
		{"a category and a type exclusion", with(func(p *searchParams) {
			p.Sensitivity = ceil(backends.SensInternal)
			p.Category = "c"
			p.TypesExclude = []string{"checkpoint"}
		}), all, ceilingLevelsWalk},
		{"credentials", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensCredentials) }), all, ceilingScopeWalk},
		{"credentials, only the indexes of 195", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensCredentials) }), listIndexes{scope: true, category: true}, ceilingScopeWalk},
		{"credentials without the scope index", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensCredentials) }), listIndexes{category: true, sensitivity: true}, ceilingNoWalk},
		{"credentials with a category", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensCredentials); p.Category = "c" }), all, ceilingScopeWalk},
		{"credentials with a category, without its index", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensCredentials); p.Category = "c" }), listIndexes{scope: true, sensitivity: true}, ceilingNoWalk},
		{"a query", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPublic); p.Query = "needle" }), all, ceilingNoWalk},
		{"tags", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPublic); p.Tags = []string{"t"} }), all, ceilingNoWalk},
		{"tags_all", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensCredentials); p.TagsAll = []string{"t"} }), all, ceilingNoWalk},
		{"a type list", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensPublic); p.Types = []string{"knowledge"} }), all, ceilingNoWalk},
		{"the cluster facet", with(func(p *searchParams) { p.Sensitivity = ceil(backends.SensCredentials); p.Cluster = &cluster }), all, ceilingNoWalk},
		{"a type exclusion", with(func(p *searchParams) {
			p.Sensitivity = ceil(backends.SensPublic)
			p.TypesExclude = []string{"checkpoint"}
		}), all, ceilingLevelsWalk},
		{"a level that is none", with(func(p *searchParams) { p.Sensitivity = ceil("secret") }), all, ceilingNoWalk},
	} {
		if got := ceilingWalk(c.p, c.ix); got != c.want {
			t.Errorf("%s: ceilingWalk = %d, want %d", c.name, got, c.want)
			continue
		}
		sql, args := searchStatementFor(c.p, c.ix)
		flat, flatArgs := searchBlocksSQL(c.p)
		switch c.want {
		case ceilingNoWalk:
			if sql != flat || len(args) != len(flatArgs) {
				t.Errorf("%s: without a walk the statement is not searchBlocksSQL's", c.name)
			}
		default:
			if !strings.Contains(sql, "CROSS JOIN LATERAL") || strings.Contains(sql, "sensitivity = ANY(") || strings.Contains(sql, "id = ANY(") {
				t.Errorf("%s: the walk carries the flat predicate or a grant arm, or is no walk:\n%s", c.name, sql)
			}
			byLevel := strings.Contains(sql, "sensitivity = lv.level AND sensitivity <> 'credentials'")
			if inArm := strings.Contains(sql, " AND category = $"); inArm != (c.p.Category != "") {
				t.Errorf("%s: the category in the arm = %v:\n%s", c.name, inArm, sql)
			}
			if byLevel != (c.want == ceilingLevelsWalk) {
				t.Errorf("%s: arms by level = %v:\n%s", c.name, byLevel, sql)
			}
			// $1 is the admitted read scopes: the floored scope is out below
			// its floor and in at or above it.
			scopes, ok := args[0].([]string)
			wantScopes := []string{"a"}
			if c.p.Sensitivity.Max.Rank() >= backends.SensPersonal.Rank() {
				wantScopes = []string{"a", "floored"}
			}
			if !ok || strings.Join(scopes, ",") != strings.Join(wantScopes, ",") {
				t.Errorf("%s: $1 = %v, want the admitted scopes %v", c.name, args[0], wantScopes)
			}
		}
	}

	// Without the field the indexes of 206 change nothing.
	for _, ix := range []listIndexes{{}, {scope: true}, {scope: true, category: true}} {
		withIx := ix
		withIx.sensitivity = true
		withIx.sensitivityCategory = true
		for _, p := range []searchParams{base, with(func(p *searchParams) { p.Category = "c" }), with(func(p *searchParams) { p.Query = "needle" })} {
			a, aArgs := searchStatementFor(p, ix)
			b, bArgs := searchStatementFor(p, withIx)
			if a != b || len(aArgs) != len(bArgs) {
				t.Errorf("without the field the indexes of 206 change the statement (%+v)", ix)
			}
		}
	}
}
