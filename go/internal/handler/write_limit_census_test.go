package handler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/testtree"
)

// eachSourceFile parses every Go file of the module that is no test and calls
// visit with its path below internal/ (or cmd/…) and its syntax tree.
func eachSourceFile(t *testing.T, visit func(path string, file *ast.File)) {
	t.Helper()
	for _, root := range []string{"..", "../../cmd"} {
		err := testtree.WalkDir(root, func(path string, d os.DirEntry, err error) error {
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
// scope counts for the whole tenant has to be on settings.TenantWideKeys, or
// the settings API lets a key of another tenant write it and does not show the
// owner its rows. The test does not know which key a reader counts; it finds
// every place that reads the settings rows of several scopes, so a new one
// turns it red and asks the question: a statement that names context_settings
// and context_tenant_scopes, and a call of a store function that takes scopes,
// with the key it is called with where it takes one.
func TestTenantWideKeysAreTheOnesReadPerTenant(t *testing.T) {
	want := map[string][]string{
		// The readers of the keys on the list.
		"callarchive/record/writer.go": {"SQL"}, // optedOutSQL: OptOutKey
		"settings/write_budget.go":     {"TenantSettingRows(WriteBudgetKey)"},
		"settings/tenant_floor.go": {"ConfigScopeOwnedScopes", "ScopeOwnerConfigs(AuditMinKey)", "ScopeOwnerConfigs(ScopeFloorKey)",
			"ScopedSettingRows", "TenantScopesOf", "TenantSettingRows(ScopeFloorKey)"}, // the last three and the first: ScopeFloorKey
		"settings/tenant_wide.go": {"ScopedSettingRows", "TenantSettingRows(key)"}, // /health's look at the rows, the settings API's view of the keys
		// _global and one scope: that scope's own configuration.
		"settings/reload.go":              {"LoadSettingOverridesMulti"},
		"handler/settings.go":             {"LoadSettingOverridesMulti", "LoadSettingOverridesMulti", "LoadSettingOverridesMulti"},
		// Not what holds for a tenant: the references to a _global secret, and
		// the boot's lists of rows on keys that count no more.
		"handler/sealbox.go":   {"LoadSettingOverridesMulti"},
		"../cmd/ctxd/main.go":  {"SettingRowsForKeys", "SettingRowsForKeys", "SettingRowsForKeys"},
		"store/scope_owner.go": {"SQL", "SQL"}, // the statements of the store functions
	}
	// The store functions, and the position of the key among their arguments.
	readers := map[string]int{"ConfigScopeOwnedScopes": -1, "LoadSettingOverridesMulti": -1, "ScopeOwnerConfigs": 2, "ScopedSettingRows": -1, "SettingRowsForKeys": -1,
		"TenantScopesOf": -1, "TenantSettingRows": 2}
	settingsTable, scopesTable := regexp.MustCompile(`\bcontext_settings\b`), regexp.MustCompile(`\bcontext_tenant_scopes\b`)
	got := map[string][]string{}
	eachSourceFile(t, func(path string, file *ast.File) {
		add := func(what string) {
			got[path] = append(got[path], what)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				if n.Kind == token.STRING && settingsTable.MatchString(n.Value) && scopesTable.MatchString(n.Value) {
					add("SQL")
				}
			case *ast.CallExpr:
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if !ok {
					break
				}
				at, reads := readers[sel.Sel.Name]
				if !reads {
					break
				}
				what := sel.Sel.Name
				if at >= 0 && at < len(n.Args) {
					what += "(" + types.ExprString(n.Args[at]) + ")"
				}
				add(what)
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

// TestRequestPathsAskWhatBindsTheKey: settings.OwnerFloor answers what the
// owner of a scope sets. What the key's own tenant sets for a scope another
// tenant shares is callerFloor's, and a request path that folds the owners in
// without it sends below that floor (rule 1 of issue #750). The test finds the
// functions that fold the owners in and the AuthResults a handler builds
// itself: a new one turns it red and asks the question. One that runs for a key
// takes its floor from callerFloor, and an AuthResult without the key's tenant
// keeps the key's own beside it (askingKey).
func TestRequestPathsAskWhatBindsTheKey(t *testing.T) {
	want := map[string]string{
		"backfill_owner_floor.go backfillFloor":      "of the query path, whose callers start from callerFloor",
		"backfill_owner_floor.go searchCeilingFloor": "calls callerFloor",
		"chat.go toolFloor":                          "calls callerFloor",
		"query.go granteeScopeFloor":                 "of the query path, over the grantee's own scopes",
		"synthesize.go dailyFloor":                   "calls callerFloor",
		"embed_migration_probe.go migrationFloor":    "the operator's migration, for no key",
		"chat.go RunQuery: AuthResult":               "without the tenant, askingKey keeps the key",
	}
	got := map[string]bool{}
	eachSourceFile(t, func(path string, file *ast.File) {
		name, ok := strings.CutPrefix(path, "handler/")
		if !ok {
			return
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if f := types.ExprString(n.Fun); strings.HasPrefix(f, "settings.OwnerFloor") {
						got[name+" "+fn.Name.Name] = true
					}
				case *ast.CompositeLit:
					// One with a key in it: the others are refusals.
					if n.Type != nil && types.ExprString(n.Type) == "auth.AuthResult" && len(n.Elts) > 1 {
						got[name+" "+fn.Name.Name+": AuthResult"] = true
					}
				}
				return true
			})
		}
	})
	for where := range got {
		if want[where] == "" {
			t.Errorf("%s folds the owners' floors in, or builds an AuthResult, and is not named here: does it ask callerFloor what binds the key?", where)
		}
	}
	for where := range want {
		if !got[where] {
			t.Errorf("%s: not found, the census looks in the wrong place", where)
		}
	}
}
