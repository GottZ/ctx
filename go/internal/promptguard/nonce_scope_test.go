package promptguard

// The scope of a nonce, as a gate. NewNonce's contract is "fresh per prompt
// build" with ONE named exception — the dream decide series, whose pairs of
// one source block share a nonce (dream/decide_eval.go
// evaluateRelationshipsDecide carries the reasoning). An exception that
// lives in prose only spreads by copy; here every production call of
// NewNonce is classified by the function it sits in, so a new call site —
// or an old builder that starts drawing its own nonce again, or stops — is
// red until someone says which scope it is. The scan walks the whole module
// (testdata excluded) and counts every reference to NewNonce — a call or the
// function as a value, under any import name, in a function or at package
// level. What it cannot see is whether a function listed as a build really
// draws once per build; that is the behaviour tests' job.

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// nonceScopes maps every production function that references NewNonce to the
// scope its nonce has.
var nonceScopes = map[string]string{
	// The decide series: one nonce for every pair of one source block's run.
	"dream.evaluateRelationshipsDecide": "series: the dream-eval decide pairs of one source block",
	"dream.confirmRecurrences":          "series: the dream-recurrence decide pairs of one source block (a generating pair builds its own)",

	// One prompt build each.
	"dream.buildEvalPrompt":           "build: the generating link evaluation, also as decide fallback",
	"dream.buildRecurrencePrompt":     "build: the generating recurrence confirm, also as decide fallback",
	"events.Scheduler.distillOneCall": "build: one distill call — the body and its variants render with it",
	"llm.Synthesize":                  "build: one synthesis — the body and the variants its chain picks",
	"llm.buildPrompt":                 "build: BuildPrompt",
	"llm.BuildPromptVariant":          "build: the goldbench's variant rendering",
	"llm.TranslateRecordingBlock":     "build: one recording chunk",
	"rrf.buildRerankJudgePrompt":      "build: one rerank judge prompt",
	"topiclabel.labelOne":             "build: one cluster label prompt",
	"goldbench.axisClusterLabel":      "bench: one case",
	"goldbench.axisLinksDecide":       "bench: one case = one decide series, as production sends it",
	"goldbench.axisRecurrenceDecide":  "bench: one case",
}

// takesNonce are the builders that must NOT draw a nonce: they render one
// pair of a series and get the series' nonce handed in.
var takesNonce = []string{"dream.buildDecideEvalPrompt", "dream.buildDecideRecurrencePrompt"}

func TestNewNonceCallSitesHaveAKnownScope(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	fset := token.NewFileSet()
	walk := func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := goparser.ParseFile(fset, path, nil, goparser.SkipObjectResolution)
		if err != nil {
			return err
		}
		// The name the file reaches promptguard under: its own package, the
		// import's default name, an alias, or "." for a dot import (NewNonce
		// is then a bare identifier).
		local := ""
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "github.com/GottZ/ctx/internal/promptguard" {
				local = "promptguard"
				if imp.Name != nil {
					local = imp.Name.Name
				}
			}
		}
		isNewNonce := func(n ast.Node) bool {
			switch e := n.(type) {
			case *ast.SelectorExpr:
				x, ok := e.X.(*ast.Ident)
				return ok && local != "" && x.Name == local && e.Sel.Name == "NewNonce"
			case *ast.Ident:
				return e.Name == "NewNonce" && (f.Name.Name == "promptguard" || local == ".")
			}
			return false
		}
		// Every reference — a call or the function as a value — counts, in a
		// function body or at package level.
		for _, decl := range f.Decls {
			name := f.Name.Name + ".<package level>"
			var body ast.Node = decl
			if fn, ok := decl.(*ast.FuncDecl); ok {
				if fn.Body == nil {
					continue
				}
				body = fn.Body
				name = f.Name.Name + "." + fn.Name.Name
				if fn.Recv != nil && len(fn.Recv.List) > 0 {
					rt := fn.Recv.List[0].Type
					if star, ok := rt.(*ast.StarExpr); ok {
						rt = star.X
					}
					if id, ok := rt.(*ast.Ident); ok {
						name = f.Name.Name + "." + id.Name + "." + fn.Name.Name
					}
				}
			}
			ast.Inspect(body, func(n ast.Node) bool {
				if n != nil && isNewNonce(n) {
					found[name] = fset.Position(n.Pos()).String()
					return false
				}
				return true
			})
		}
		return nil
	}
	if err := filepath.WalkDir(root, walk); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if _, ok := nonceScopes[n]; !ok {
			t.Errorf("%s: %s reaches NewNonce and has no scope in nonceScopes — a prompt build (fresh), or a series, and why", found[n], n)
		}
	}
	for n := range nonceScopes {
		if _, ok := found[n]; !ok {
			t.Errorf("nonceScopes names %s, which reaches NewNonce no more — drop or move the entry", n)
		}
	}
	for _, n := range takesNonce {
		if pos, ok := found[n]; ok {
			t.Errorf("%s: %s draws its own nonce — it renders one pair of a decide series and takes the series' nonce", pos, n)
		}
	}
}
