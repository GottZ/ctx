package testtree

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// ownTreeWalks are the test files that walk a directory of their own, which
// no other test process writes in.
var ownTreeWalks = map[string]string{
	"internal/cli/statusline_backend_test.go": "the cache root of the test, a t.TempDir",
	"internal/testtree/testtree_test.go":      "the probe: the plain walk beside WalkDir over a t.TempDir",
}

// TestTestsWalkTheSourceTreeWithWalkDir: a test that walks the module's
// source tree does it with WalkDir. Seven walks in five test files were passed
// over when the censuses moved to it (#828) and stayed red whenever a
// directory was removed under them. Read are the calls as they are written in
// _test.go files: filepath.WalkDir, filepath.Walk and fs.WalkDir.
func TestTestsWalkTheSourceTreeWithWalkDir(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	plain := map[string]bool{"filepath.WalkDir": true, "filepath.Walk": true, "fs.WalkDir": true}
	fset, found := token.NewFileSet(), map[string]bool{}
	err = WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "testdata") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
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
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && plain[x.Name+"."+sel.Sel.Name] {
				if found[rel] = true; ownTreeWalks[rel] == "" {
					t.Errorf("%s: %s.%s; a walk of the source tree is testtree.WalkDir, a walk of the test's own directory is named in ownTreeWalks", fset.Position(n.Pos()), x.Name, sel.Sel.Name)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for file := range ownTreeWalks {
		if !found[file] {
			t.Errorf("%s: named in ownTreeWalks and walks no more", file)
		}
	}
}
