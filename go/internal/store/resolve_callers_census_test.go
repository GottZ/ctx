package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testtree"
)

const storeImportPath = "github.com/GottZ/ctx/internal/store"

// resolveSecretCallers are the files outside this package that may call
// ResolveSecret: the server's own readers, each under a name it built. Every
// name a caller chose goes through ResolveRefSecret, which refuses the
// server-managed names (a project's forge token and webhook key, an OAuth
// client secret). A new caller of ResolveSecret is a new door until it is
// judged: route it through ResolveRefSecret, or add it here with the reason.
// Each entry carries the number of references the file holds, so another
// one in a listed file counts as new too.
var resolveSecretCallers = map[string]censusEntry{
	"internal/handler/webhook_github.go": {1, "the webhook verifier: the project row's webhook_secret_ref, written only by the webhook lifecycle"},
	"internal/handler/auth_sso.go":       {1, "SSO: OAuthProviderSecretName of a registered provider"},
}

// censusEntry is one allowed file of a census: how many findings it holds
// and why they are allowed.
type censusEntry struct {
	n   int
	why string
}

// boxOpenCallers are the files that may call (*sealbox.Box).Open — the one
// way to plaintext besides ResolveSecret, for a reader that loads nonce and
// ciphertext itself. Each opens a secret under a name the server built, or
// all of them for no caller. The census goes by name, so a field named Open
// is listed as well.
var boxOpenCallers = map[string]censusEntry{
	"internal/store/sealbox.go":   {1, "ResolveSecret, the single read by (name, scope); ResolveRefSecret refuses the server-managed names in front of it"},
	"internal/forge/sync.go":      {1, "the forge sync opens the project's token as store.ProjectToken read it; token_secret is written only by SetToken under ForgeTokenSecretName"},
	"internal/settings/sweep.go":  {1, "the master-key re-encrypt sweep: opens every row to seal it again, sends nothing"},
	"cmd/ctxd/sealbox.go":         {1, "break-glass -secret-decrypt: one sealed line from stdin on the host, no database"},
	"internal/sealbox/sealbox.go": {1, "cipher.AEAD.Open inside Box.Open itself"},
	"internal/handler/usage.go":   {1, "a struct field named Open (the open reservations of a consumer), no method"},
}

// TestResolveSecretCallers parses every non-test .go file of the module (the
// parser ignores build constraints) and finds each reference to
// store.ResolveSecret — outside this package through any name of its import,
// inside it anywhere but its declaration and ResolveRefSecret.
func TestResolveSecretCallers(t *testing.T) {
	found := censusWalk(t, func(rel string, f *ast.File) []token.Pos {
		return resolveSecretRefs(f, path.Dir(rel) == "internal/store")
	})
	censusJudge(t, found, resolveSecretCallers, "store.ResolveSecret",
		"a name a caller chose goes through store.ResolveRefSecret; a server-side reader under a name it built goes into resolveSecretCallers with the reason")
}

// TestBoxOpenCallers finds every call of a method named Open with the four
// arguments of (*sealbox.Box).Open (five when a method expression is called
// with the receiver), and every Open method value. Without
// type information it goes by name and arity: a four-argument Open of
// another type counts as well (today only the AEAD inside the sealbox
// package), and a new decrypting function added inside internal/sealbox
// itself is not seen — that package is the one this census trusts.
func TestBoxOpenCallers(t *testing.T) {
	found := censusWalk(t, func(_ string, f *ast.File) []token.Pos { return boxOpenRefs(f) })
	censusJudge(t, found, boxOpenCallers, "(*sealbox.Box).Open",
		"a name a caller chose goes through store.ResolveRefSecret; a server-side reader under a name it built goes into boxOpenCallers with the reason")
}

// censusWalk parses every non-test .go file of the module and returns, per
// file relative to the module root, the lines refs reports.
func censusWalk(t *testing.T, refs func(rel string, f *ast.File) []token.Pos) map[string][]int {
	t.Helper()
	root := censusModuleRoot(t)
	fset := token.NewFileSet()
	found := map[string][]int{}
	parsed := map[string]bool{}
	err := testtree.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); file != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata" || name == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		parsed[rel] = true
		for _, pos := range refs(rel, f) {
			found[rel] = append(found[rel], fset.Position(pos).Line)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("census walk %s: %v", root, err)
	}
	// A census over a wrong root finds nothing and passes.
	for _, must := range []string{"internal/store/sealbox.go", "internal/settings/reload.go", "internal/handler/webhook_github.go", "cmd/ctxd/sealbox.go"} {
		if !parsed[must] {
			t.Fatalf("census did not parse %s under %s — wrong module root?", must, root)
		}
	}
	return found
}

// censusJudge fails for every file whose findings allowed does not list in
// that number, and for every listed file that holds fewer.
func censusJudge(t *testing.T, found map[string][]int, allowed map[string]censusEntry, what, advice string) {
	t.Helper()
	files := make([]string, 0, len(found))
	for f := range found {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		if e, ok := allowed[f]; !ok || len(found[f]) > e.n {
			t.Errorf("%s:%v calls %s (allowed: %d) — %s", f, found[f], what, e.n, advice)
		}
	}
	for f, e := range allowed {
		if len(found[f]) < e.n {
			t.Errorf("the census allows %s %d reference(s) to %s, it holds %d — lower the entry", f, e.n, what, len(found[f]))
		}
	}
}

// TestBoxOpenCensusDetects probes the Open census.
func TestBoxOpenCensusDetects(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		want int
	}{
		{"a call on a box variable", `package x
func f() { _, _, _ = box.Open("n", "s", nil, nil) }`, 1},
		{"a call on whatever hands out a box", `package x
func f() { _, _, _ = h.sealboxOrNil().Open("n", "s", nil, nil) }`, 1},
		{"a method value", `package x
var g = box.Open`, 1},
		{"a method expression", `package x
import "github.com/GottZ/ctx/internal/sealbox"
var g = (*sealbox.Box).Open`, 1},
		{"a method expression called with the receiver", `package x
import "github.com/GottZ/ctx/internal/sealbox"
func f(box *sealbox.Box) { _, _, _ = (*sealbox.Box).Open(box, "n", "s", nil, nil) }`, 1},
		{"os.Open and other Opens of another arity do not count", `package x
import "os"
func f() { _, _ = os.Open("p"); _, _ = toolboot.Open(ctx, nil); _ = fsys.Open("p") }`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), "probe.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(boxOpenRefs(f)); got != tc.want {
				t.Errorf("census found %d reference(s), want %d", got, tc.want)
			}
		})
	}
}

// boxOpenRefs returns the position of every call of a method named Open with
// four arguments (five: a method expression called with its receiver) and of
// every Open selector that is not called (a method value or expression).
func boxOpenRefs(f *ast.File) []token.Pos {
	called := map[*ast.SelectorExpr]int{}
	ast.Inspect(f, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
				called[sel] = len(c.Args)
			}
		}
		return true
	})
	var refs []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Open" {
			return true
		}
		if args, isCall := called[sel]; !isCall || args == 4 || args == 5 {
			refs = append(refs, sel.Pos())
		}
		return true
	})
	return refs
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
