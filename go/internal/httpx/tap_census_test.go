package httpx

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

	"github.com/GottZ/ctx/internal/testtree"
)

// The model POST census of the call archive (issue #677). The archive taps
// every model call at one place, DoRetryOnce; a new model POST that goes
// around it is not recorded and nobody notices. This census walks every
// non-test .go file of the module and counts, per file, the POST requests it
// builds (http.NewRequest / http.NewRequestWithContext with http.MethodPost
// or "POST", http.Post, http.PostForm) and its DoRetryOnce calls. A file
// that builds a POST is either tapped — exactly as many DoRetryOnce calls as
// POST builds — or listed below with the reason it is no model call. A new
// file with a POST, or one more POST in a listed file, is red until it is
// classified.
//
// Not covered, stated rather than assumed: a request whose method is a
// variable (the CLI's and the forge client's c.Do(method, …) — none of them
// reaches a model), and a client.Post on a variable client.
var postExempt = map[string]struct {
	n   int
	why string
}{
	"internal/cli/client.go":       {2, "the ctx CLI calling ctxd's API (Post, and Stream for a pack export), not a model"},
	"internal/cli/ingest.go":       {1, "the ctx CLI calling ctxd's ingest API, not a model"},
	"internal/goldset/generate.go": {1, "an operator's bench tool (ctx-goldset) outside ctxd, with its own recording"},
	"internal/goldbench/client.go": {1, "an operator's bench tool (ctx-goldbench) outside ctxd, with its own -dump-outputs"},
	"internal/handler/auth_sso.go": {1, "the OAuth token exchange of single sign-on, not a model"},
	"internal/handler/chat.go":     {1, "an in-process request to ctxd's own /api/query handler"},
	"internal/handler/mcp.go":      {1, "an in-process request to ctxd's own /api/query handler"},
}

func TestModelPostsGoThroughTheTap(t *testing.T) {
	root := moduleRoot(t)
	fset := token.NewFileSet()
	posts := map[string]int{}
	taps := map[string]int{}
	err := testtree.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", "node_modules", "web", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				x, _ := fn.X.(*ast.Ident)
				name := fn.Sel.Name
				switch {
				case x != nil && x.Name == "http" && (name == "NewRequest" || name == "NewRequestWithContext"):
					idx := 0
					if name == "NewRequestWithContext" {
						idx = 1
					}
					if idx < len(call.Args) && isPost(call.Args[idx]) {
						posts[rel]++
					}
				case x != nil && x.Name == "http" && (name == "Post" || name == "PostForm"):
					posts[rel]++
				case x != nil && x.Name == "httpx" && name == "DoRetryOnce":
					taps[rel]++
				}
			case *ast.Ident:
				if fn.Name == "doTapped" && rel == "internal/httpx/retry.go" {
					taps[rel]++
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var bad []string
	files := make([]string, 0, len(posts))
	for f := range posts {
		files = append(files, f)
	}
	sort.Strings(files)
	tapped := 0
	for _, f := range files {
		if ex, ok := postExempt[f]; ok {
			if posts[f] != ex.n {
				bad = append(bad, f+": "+strconv.Itoa(posts[f])+" POST build(s), the exemption names "+strconv.Itoa(ex.n)+" ("+ex.why+")")
			}
			continue
		}
		if taps[f] != posts[f] {
			bad = append(bad, f+": "+strconv.Itoa(posts[f])+" POST build(s), "+strconv.Itoa(taps[f])+" httpx.DoRetryOnce call(s) — every model POST goes through the tap (or is exempt with its reason)")
			continue
		}
		tapped++
	}
	for f := range postExempt {
		if posts[f] == 0 {
			bad = append(bad, f+": exempt but builds no POST any more — a stale exemption")
		}
	}
	if len(bad) > 0 {
		t.Errorf("model POST census:\n\t%s", strings.Join(bad, "\n\t"))
	}
	if tapped < 6 {
		t.Errorf("only %d tapped files found — the census lost its anchor", tapped)
	}
}

func isPost(e ast.Expr) bool {
	switch v := e.(type) {
	case *ast.SelectorExpr:
		x, _ := v.X.(*ast.Ident)
		return x != nil && x.Name == "http" && v.Sel.Name == "MethodPost"
	case *ast.BasicLit:
		s, err := strconv.Unquote(v.Value)
		return err == nil && s == "POST"
	}
	return false
}

func moduleRoot(t *testing.T) string {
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
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

// TestDoRetryOnceCallersNameAWire: every wire constant is used by a caller,
// and no two callers of a different kind share one (one place to look up
// what a row's wire means).
func TestDoRetryOnceCallersNameAWire(t *testing.T) {
	root := moduleRoot(t)
	used := map[string][]string{}
	fset := token.NewFileSet()
	err := testtree.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		rel, _ := filepath.Rel(root, path)
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "DoRetryOnce" || len(call.Args) != 4 {
				return true
			}
			if w, ok := call.Args[3].(*ast.SelectorExpr); ok {
				used[w.Sel.Name] = append(used[w.Sel.Name], filepath.ToSlash(rel))
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"WireOllamaChat", "WireOpenAIChat", "WireOpenAIChatStream", "WireOpenAIChatRaw",
		"WireOpenAIChatRawStrm", "WireAnthropic", "WireAnthropicStream", "WireOllamaEmbed", "WireOpenAIEmbed", "WireRerank"} {
		if len(used[w]) != 1 {
			t.Errorf("%s is named by %d caller(s) %v, want exactly 1", w, len(used[w]), used[w])
		}
	}
}
