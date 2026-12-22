package handler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/settings"
)

// eachSourceFile parses every Go file of the module that is no test and calls
// visit with its path below internal/ (or cmd/…) and its syntax tree.
func eachSourceFile(t *testing.T, visit func(path string, file *ast.File)) {
	t.Helper()
	for _, root := range []string{"..", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			visit(strings.TrimPrefix(filepath.ToSlash(path), "../"), file)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestWriteLimitHasOneReader: Query.RateLimitWrite of a configuration is the
// value of one scope. A key's write budget also counts the rows at its
// tenant's other scopes, and only settings.ReadWriteBudget reads those
// (requestWriteLimit for a request), so a reader that takes the field from a
// snapshot misses the tenant's limit. The test finds the field by its name in
// the syntax tree, so a reader that takes it through a variable of its own
// (q := cfg.Query; q.RateLimitWrite) is one as well. A field of the same name
// in another struct needs a line here.
func TestWriteLimitHasOneReader(t *testing.T) {
	want := map[string]int{
		"settings/write_budget.go": 2, // ReadWriteBudget, the values below every row
	}
	got := map[string]int{}
	eachSourceFile(t, func(path string, file *ast.File) {
		ast.Inspect(file, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "RateLimitWrite" {
				got[path]++
			}
			return true
		})
	})
	for file, n := range got {
		if n != want[file] {
			t.Errorf("%s reads RateLimitWrite %d times, want %d: a key's budget is requestWriteLimit's", file, n, want[file])
		}
	}
	for file, n := range want {
		if got[file] == 0 {
			t.Errorf("%s: %d reads expected and none found: the census looks in the wrong place", file, n)
		}
	}
}

// TestTenantWideKeysAreTheOnesReadPerTenant: a setting of which a row at one
// scope counts for the whole tenant is on settings.TenantWideKeys, or the
// settings API lets a key of another tenant write it and does not show the
// owner its rows. Such a reader finds the rows of a tenant's scopes in one of
// two ways, and both are counted here: a statement that names
// context_settings and context_tenant_scopes, and a call of a store function
// around one. A new one needs its key on that list and a line here.
func TestTenantWideKeysAreTheOnesReadPerTenant(t *testing.T) {
	want := map[string][]string{
		"callarchive/record/writer.go": {"SQL"},                                                           // optedOutSQL
		"settings/write_budget.go":     {"TenantSettingRows"},                                             // ReadWriteBudget
		"settings/tenant_floor.go":     {"ConfigScopeOwnedScopes", "ScopeOwnerConfigs", "TenantScopesOf"}, // OwnerFloor, OwnerFloorEveryScope, OwnerAuditMin
		"settings/tenant_wide.go":      {"TenantSettingRows"},                                             // ReadTenantView, the settings API's view of the keys
		"store/scope_owner.go":         {"SQL"},                                                           // the statements of the store functions
	}
	readers := []string{"ConfigScopeOwnedScopes", "ScopeOwnerConfigs", "TenantScopesOf", "TenantSettingRows"}
	settingsTable, scopesTable := regexp.MustCompile(`\bcontext_settings\b`), regexp.MustCompile(`\bcontext_tenant_scopes\b`)
	got := map[string][]string{}
	eachSourceFile(t, func(path string, file *ast.File) {
		add := func(what string) {
			if !slices.Contains(got[path], what) {
				got[path] = append(got[path], what)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				if n.Kind == token.STRING && settingsTable.MatchString(n.Value) && scopesTable.MatchString(n.Value) {
					add("SQL")
				}
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && slices.Contains(readers, sel.Sel.Name) {
					add(sel.Sel.Name)
				}
			}
			return true
		})
		slices.Sort(got[path])
	})
	for file, what := range got {
		if !slices.Equal(what, want[file]) {
			t.Errorf("%s reads a tenant's settings rows by %v, want %v: is its key on settings.TenantWideKeys (%v)?", file, what, want[file], settings.TenantWideKeys())
		}
	}
	for file := range want {
		if got[file] == nil {
			t.Errorf("%s: no reader found: the census looks in the wrong place", file)
		}
	}
}
