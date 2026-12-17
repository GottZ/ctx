package store

// The optional `sensitivity` ceiling of a
// search. These are the statement-level gates — they run without a database,
// so the SQL the feature adds is pinned even where no test container is up.
//
// ORDER (derived from the code, not guessed): backends/trust.go ranks the
// four levels public 0, internal 1, personal 2, credentials 3 — a HIGHER rank
// is the STRICTER level. The filter is a CEILING (the strictest level the
// caller accepts), so `sensitivity: "internal"` answers ranks 0 and 1 and
// refuses personal/credentials. That is the reading the only consumer needs
// (`ctx pack export --sensitivity public` — "Default: public, härter
// geht nicht" — public is the tightest ceiling, nothing stricter exists), and
// it is the fail-closed direction: a caller asking for public can never be
// handed an internal block, whatever the client does with the answer.
//
// The effective level compared is max(block.sensitivity, floor[scope]) — the
// rule of config.ScopeFloor.Apply, applied in SQL because the floor has to
// decide the page, not a post-filter over rows already paginated.

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

// sensitivityPredicateRE captures the ceiling argument index of the predicate
// (the LAST `<= $n` of the GREATEST(...) clause).
var sensitivityPredicateRE = regexp.MustCompile(`GREATEST\(.*\) <= \$(\d+)`)

func TestSearchSensitivityFilterSQL_NoFilterIsUnchanged(t *testing.T) {
	// Absent filter = today's statement, byte for byte: same SQL, same args,
	// same arg count. A caller that never sends `sensitivity` must not notice
	// the feature exists.
	p := searchParams{Query: "", ReadScopes: []string{"private"}, Limit: 10, Compact: true}
	sql, args := searchBlocksSQL(p)
	if strings.Contains(sql, "array_position(") {
		t.Fatalf("unfiltered statement carries the sensitivity predicate:\n%s", sql)
	}
	// readScopes, grants, limit.
	if len(args) != 3 {
		t.Fatalf("unfiltered arg count = %d, want 3 (readScopes, grants, limit)", len(args))
	}

	// The full-text path is untouched in the same way.
	pf := searchParams{Query: "needle", ReadScopes: []string{"private"}, Limit: 10}
	sqlF, argsF := searchBlocksSQL(pf)
	// The FTS statement has a GREATEST of its own (the ts_rank_cd fold in the
	// ORDER BY); the ceiling predicate is recognisable by the floor array lookup.
	if strings.Contains(sqlF, "array_position(") {
		t.Fatalf("unfiltered FTS statement carries the sensitivity predicate:\n%s", sqlF)
	}
	if len(argsF) != 4 { // readScopes, query, grants, limit
		t.Fatalf("unfiltered FTS arg count = %d, want 4", len(argsF))
	}
}

func TestSearchSensitivityFilterSQL_PredicateAndBinds(t *testing.T) {
	after := &SearchCursor{UpdatedAt: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC), ID: "11111111-1111-4111-8111-111111111111"}
	p := searchParams{
		Query: "", ReadScopes: []string{"a"}, Category: "learnings", Limit: 10, Compact: true,
		After: after,
		Sensitivity: &SearchSensitivityCeiling{
			Max: backends.SensInternal,
			// Deliberately unsorted: the binds must be deterministic anyway.
			Floor: map[string]backends.Sensitivity{"z-floored": backends.SensPersonal, "a-floored": backends.SensInternal},
		},
	}
	sql, args := searchBlocksSQL(p)

	m := sensitivityPredicateRE.FindStringSubmatch(sql)
	if m == nil {
		t.Fatalf("no sensitivity predicate in:\n%s", sql)
	}
	ceilIdx, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatalf("parse ceiling arg index %q: %v", m[1], err)
	}
	// The predicate binds three args: floor scopes, floor levels, ceiling rank.
	if got := args[ceilIdx-1]; got != backends.SensInternal.Rank() {
		t.Errorf("ceiling arg $%d = %v, want rank %d (internal)", ceilIdx, got, backends.SensInternal.Rank())
	}
	scopes, ok := args[ceilIdx-3].([]string)
	if !ok {
		t.Fatalf("floor scope arg $%d = %T, want []string", ceilIdx-2, args[ceilIdx-3])
	}
	levels, ok := args[ceilIdx-2].([]string)
	if !ok {
		t.Fatalf("floor level arg $%d = %T, want []string", ceilIdx-1, args[ceilIdx-2])
	}
	// Sorted scopes, levels in the same order — one statement per floor map,
	// whatever order the map iterated in.
	if strings.Join(scopes, ",") != "a-floored,z-floored" {
		t.Errorf("floor scopes = %v, want [a-floored z-floored] (sorted)", scopes)
	}
	if strings.Join(levels, ",") != "internal,personal" {
		t.Errorf("floor levels = %v, want [internal personal] (paired to the sorted scopes)", levels)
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

func TestFloorArrays(t *testing.T) {
	if scopes, levels := floorArrays(nil); len(scopes) != 0 || len(levels) != 0 {
		t.Fatalf("floorArrays(nil) = %v / %v, want two empty arrays", scopes, levels)
	}
	scopes, levels := floorArrays(map[string]backends.Sensitivity{"b": backends.SensPublic, "a": backends.SensCredentials})
	if strings.Join(scopes, ",") != "a,b" || strings.Join(levels, ",") != "credentials,public" {
		t.Fatalf("floorArrays = %v / %v, want [a b] / [credentials public]", scopes, levels)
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
