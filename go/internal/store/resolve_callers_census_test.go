package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const storeImportPath = "github.com/GottZ/ctx/internal/store"

// resolveSecretCallers are the files outside this package that may call
// ResolveSecret: the server's own readers, each under a name it built. Every
// name a caller chose goes through ResolveRefSecret, which refuses the
// server-managed names (a project's forge token and webhook key, an OAuth
// client secret). A new caller of ResolveSecret is a new door until it is
// judged: route it through ResolveRefSecret, or add it here with the reason.
var resolveSecretCallers = map[string]string{
	"internal/handler/webhook_github.go": "the webhook verifier: the project row's webhook_secret_ref, written only by the webhook lifecycle",
	"internal/handler/auth_sso.go":       "SSO: OAuthProviderSecretName of a registered provider",
}

// TestResolveSecretCallers parses every non-test .go file of the module (the
// parser ignores build constraints) and finds each reference to
// store.ResolveSecret — outside this package through any name of its import,
// inside it anywhere but its declaration and ResolveRefSecret.
func TestResolveSecretCallers(t *testing.T) {
	root := censusModuleRoot(t)
	fset := token.NewFileSet()
	found := map[string][]int{}
	parsed := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata" || name == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		parsed[rel] = true
		for _, pos := range resolveSecretRefs(f, filepath.Dir(rel) == "internal/store") {
			found[rel] = append(found[rel], fset.Position(pos).Line)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("census walk %s: %v", root, err)
	}
	// A census over a wrong root finds nothing and passes.
	for _, must := range []string{"internal/store/sealbox.go", "internal/settings/reload.go", "internal/handler/webhook_github.go", "internal/handler/auth_sso.go"} {
		if !parsed[must] {
			t.Fatalf("census did not parse %s under %s — wrong module root?", must, root)
		}
	}
	files := make([]string, 0, len(found))
	for f := range found {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		if _, ok := resolveSecretCallers[f]; !ok {
			t.Errorf("%s:%v calls store.ResolveSecret — a name a caller chose goes through store.ResolveRefSecret; a server-side reader under a name it built goes into resolveSecretCallers with the reason", f, found[f])
		}
	}
	for f := range resolveSecretCallers {
		if len(found[f]) == 0 {
			t.Errorf("resolveSecretCallers lists %s, which calls store.ResolveSecret no more — drop the entry", f)
		}
	}
}

// TestResolveSecretCensusDetects probes the census: one source per shape a
// reference can take.
func TestResolveSecretCensusDetects(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inStore bool
		src     string
		want    int
	}{
		{"qualified call", false, `package x
import "github.com/GottZ/ctx/internal/store"
func f() { _, _ = store.ResolveSecret(nil, nil, nil, "", "") }`, 1},
		{"aliased import, function value", false, `package x
import s "github.com/GottZ/ctx/internal/store"
var g = s.ResolveSecret`, 1},
		{"dot import", false, `package x
import . "github.com/GottZ/ctx/internal/store"
func f() { _, _ = ResolveSecret(nil, nil, nil, "", "") }`, 1},
		{"ResolveRefSecret is the way, no finding", false, `package x
import "github.com/GottZ/ctx/internal/store"
func f() { _, _ = store.ResolveRefSecret(nil, nil, nil, "", "") }`, 0},
		{"another package's ResolveSecret does not count", false, `package x
import store "example.com/other"
func f() { store.ResolveSecret() }`, 0},
		{"inside the package: only ResolveRefSecret may call it", true, `package store
func ResolveSecret(a, b, c any, d, e string) ([]byte, error) { return nil, nil }
func ResolveRefSecret(a, b, c any, d, e string) ([]byte, error) { return ResolveSecret(a, b, c, d, e) }
func other() { _, _ = ResolveSecret(nil, nil, nil, "", "") }`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), "probe.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(resolveSecretRefs(f, tc.inStore)); got != tc.want {
				t.Errorf("census found %d reference(s), want %d", got, tc.want)
			}
		})
	}
}

// resolveSecretRefs returns the position of every reference to
// store.ResolveSecret in f: a selector on a name of the store import (default,
// alias) or, under a dot import or inside the package, the bare identifier —
// except its declaration and inside ResolveRefSecret.
func resolveSecretRefs(f *ast.File, inStore bool) []token.Pos {
	qualifiers := map[string]bool{}
	bare := inStore
	for _, imp := range f.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err != nil || p != storeImportPath {
			continue
		}
		switch {
		case imp.Name == nil:
			qualifiers["store"] = true
		case imp.Name.Name == ".":
			bare = true
		case imp.Name.Name != "_":
			qualifiers[imp.Name.Name] = true
		}
	}
	if len(qualifiers) == 0 && !bare {
		return nil
	}
	var refs []token.Pos
	for _, decl := range f.Decls {
		skip := map[*ast.Ident]bool{}
		if fd, ok := decl.(*ast.FuncDecl); ok {
			skip[fd.Name] = true
			if inStore && fd.Recv == nil && fd.Name.Name == "ResolveRefSecret" {
				continue
			}
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				skip[n.Sel] = true
				if x, ok := n.X.(*ast.Ident); ok && qualifiers[x.Name] && n.Sel.Name == "ResolveSecret" {
					refs = append(refs, n.Pos())
				}
			case *ast.Ident:
				if bare && !skip[n] && n.Name == "ResolveSecret" {
					refs = append(refs, n.Pos())
				}
			}
			return true
		})
	}
	return refs
}

// censusModuleRoot walks up from the test's working directory to go.mod.
func censusModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}
