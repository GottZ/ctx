package store

import (
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
)

// TestNamesOnlyNeverRanked pins which `types` lists send a full-text search to
// the title first (#343): registered types that query never ranks, and nothing
// else beside them.
func TestNamesOnlyNeverRanked(t *testing.T) {
	pol := func(name, kind string, isDefault bool) blocktype.Policy {
		return blocktype.Policy{Name: name, Scope: "_global", IsDefault: isDefault, Retrieval: blocktype.RetrievalPolicy{Kind: kind}}
	}
	set, err := blocktype.NewSet([]blocktype.Policy{
		pol("knowledge", blocktype.RetrievalFullPass, true),
		pol("audit-trail", blocktype.RetrievalDamped, false),
		pol("checkpoint", blocktype.RetrievalExcluded, false),
		pol("system-meta", blocktype.RetrievalExcluded, false),
	})
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	for _, tc := range []struct {
		name  string
		set   *blocktype.Set
		types []string
		want  bool
	}{
		{"one never-ranked type", set, []string{"checkpoint"}, true},
		{"two of them", set, []string{"system-meta", "checkpoint"}, true},
		{"no types", set, nil, false},
		{"a ranked type", set, []string{"knowledge"}, false},
		{"a damped type is ranked", set, []string{"audit-trail"}, false},
		{"a ranked type beside a never-ranked one", set, []string{"checkpoint", "knowledge"}, false},
		{"an unknown name", set, []string{"checkpoint", "nope"}, false},
		{"no registry", nil, []string{"checkpoint"}, false},
	} {
		if got := namesOnlyNeverRanked(tc.set, tc.types); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestSearchTitleStatementBindsTheCallersVisibility holds the parts of the
// statement by title that decide who sees a row, for every form of a call. The
// rows themselves are the matrix test's (handler,
// TestSearchExactTitleShowsOnlyWhatTheSearchShowed); this one fails without a
// database when a form loses one of them.
func TestSearchTitleStatementBindsTheCallersVisibility(t *testing.T) {
	cluster := "11111111-2222-4333-8444-555555555555"
	full := searchParams{Title: "T", ReadScopes: []string{"a", "b"}, GrantedBlockIDs: []string{"g"}, Tags: []string{"x"}, TagsAll: []string{"y"},
		Types: []string{"checkpoint"}, TypesExclude: []string{"insight"}, Cluster: &cluster}
	for _, category := range []string{"", "c"} {
		for _, compact := range []bool{true, false} {
			p := full
			p.Category, p.Compact = category, compact
			sql, args := searchStatementFor(p, listIndexes{scope: true, category: true})
			for _, part := range []string{`scope = rs.scope AND`, "id = ANY(", "IS NOT TRUE", "tags &&", "tags @>", "type_name = ANY(", "NOT (type_name = ANY("} {
				if strings.Count(sql, part) == 0 {
					t.Errorf("category %q, compact %v: no %q in\n%s", category, compact, part, sql)
				}
			}
			if n := strings.Count(sql, "NOT is_archived"); n != 2 {
				t.Errorf("category %q, compact %v: NOT is_archived %d times, want it in both arms\n%s", category, compact, n, sql)
			}
			if scopes, ok := args[0].([]string); !ok || len(scopes) != 2 {
				t.Errorf("$1 = %v, want the read scopes", args[0])
			}

			// Under a ceiling: the admitted scopes, the level, no grant arm.
			p.Sensitivity = &SearchSensitivityCeiling{Max: backends.SensPublic, Floor: map[string]backends.Sensitivity{"b": backends.SensInternal}}
			sql, args = searchStatementFor(p, listIndexes{})
			if scopes, ok := args[0].([]string); !ok || len(scopes) != 1 || scopes[0] != "a" {
				t.Errorf("$1 under a public ceiling = %v, want the one scope floored no higher", args[0])
			}
			if strings.Contains(sql, "UNION ALL") || !strings.Contains(sql, "sensitivity = ANY(") {
				t.Errorf("under a ceiling: a grant arm, or no level filter\n%s", sql)
			}
		}
	}
}
