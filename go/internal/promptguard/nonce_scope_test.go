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

	"github.com/GottZ/ctx/internal/testtree"
)

// nonceScopes maps every production function that references NewNonce to the
// scope its nonce has.
var nonceScopes = map[string]string{
	// The decide series: one nonce for every pair of one source block's run.
	"dream.evaluateRelationshipsDecide": "series: the dream-eval decide pairs of one source block",
	"dream.confirmRecurrences":          "series: the dream-recurrence decide pairs of one source block (a generating pair builds its own)",

	// One prompt build each.
	"dream.buildEvalPrompt":           "build: the generating link evaluation, also as decide fallback",
	"dream.buildEvalRequest":          "build: the generating link evaluation — its call and the cap retry send the one rendering (#680: the nonce goes to the call archive)",
	"dream.buildRecurrencePrompt":     "build: the generating recurrence confirm, also as decide fallback",
	"dream.confirmRecurrence":         "build: one generating recurrence confirm (#680: the nonce goes to the call archive)",
	"dream.askVerdict":                "build: one guard-verdict call — each order of each pair draws its own",
	"events.Scheduler.distillOneCall": "build: one distill call — the body and its variants render with it",
	"llm.Synthesize":                  "build: one synthesis — the body and the variants its chain picks",
	"llm.buildPrompt":                 "build: BuildPrompt",
	"llm.BuildPromptVariant":          "build: the goldbench's variant rendering",
	"llm.TranslateRecordingBlock":     "build: one recording chunk",
	"rrf.buildRerankJudgePrompt":      "build: one rerank judge prompt",
	"rrf.Rerank":                      "build: one rerank judge prompt (#680: the nonce goes to the call archive)",
	"topiclabel.labelOne":             "build: one cluster label prompt",
	"goldbench.axisClusterLabel":      "bench: one case",
	"goldbench.axisLinksDecide":       "bench: one case = one decide series, as production sends it",
	"goldbench.axisRecurrenceDecide":  "bench: one case",
	"dream.BenchEvalShown":            "bench: one prompt build that is counted, never sent (#745)",
}

// takesNonce are the builders that must NOT draw a nonce: they render one
// pair of a series and get the series' nonce handed in.
var takesNonce = []string{"dream.buildDecideEvalPrompt", "dream.buildDecideRecurrencePrompt",
	// The pure builders whose inputs the call archive keeps (#680).
	"dream.buildEvalPromptWith", "dream.buildRecurrencePromptWith", "rrf.buildRerankJudgePromptWith", "llm.buildPromptWith"}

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
	if err := testtree.WalkDir(root, walk); err != nil {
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
			t.Errorf("%s: %s draws its own nonce — it takes the one its caller drew (a pair of a decide series, or a pure builder whose inputs the call archive keeps)", pos, n)
		}
	}
}

// seriesNonceHandoff names, per decide series function (nonceScopes'
// "series"), the one pair function its nonce may be handed to.
var seriesNonceHandoff = map[string]string{
	"evaluateRelationshipsDecide": "decideOnePair",
	"confirmRecurrences":          "confirmRecurrenceDecide",
}

// TestDecideSeriesNonceLivesInItsSeries pins the series exception to one run
// of one source block: in each series function, nonce is defined exactly once,
// by nonce := promptguard.NewNonce(), never assigned again or shadowed, and
// read only as an argument of the series' pair function. A nonce kept past
// the run — in a cache on the Router, the Scheduler or the package, keyed by
// the block — or handed to another call (a generating fallback, the other
// series of the same block) needs a second reference to nonce, which is red
// here: the behaviour tests see one run, not the run after it.
func TestDecideSeriesNonceLivesInItsSeries(t *testing.T) {
	dir, err := filepath.Abs("../dream")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := goparser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, goparser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Recv != nil {
				continue
			}
			pair, ok := seriesNonceHandoff[fn.Name.Name]
			if !ok {
				continue
			}
			seen[fn.Name.Name] = true
			checkSeriesNonce(t, fset, fn, pair)
		}
	}
	for name := range seriesNonceHandoff {
		if !seen[name] {
			t.Errorf("dream.%s not found — the series moved; move this pin with it", name)
		}
	}
}

// checkSeriesNonce is the pin for one series function fn whose nonce may go
// to pair only.
func checkSeriesNonce(t *testing.T, fset *token.FileSet, fn *ast.FuncDecl, pair string) {
	t.Helper()
	allowed := map[*ast.Ident]bool{}
	defs, handed := 0, 0
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			if s.Tok != token.DEFINE || len(s.Lhs) != 1 || len(s.Rhs) != 1 {
				return true
			}
			id, ok := s.Lhs[0].(*ast.Ident)
			if !ok || id.Name != "nonce" {
				return true
			}
			call, ok := s.Rhs[0].(*ast.CallExpr)
			if !ok || len(call.Args) != 0 {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "NewNonce" {
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == "promptguard" {
					allowed[id] = true
					defs++
				}
			}
		case *ast.CallExpr:
			if id, ok := s.Fun.(*ast.Ident); ok && id.Name == pair {
				for _, a := range s.Args {
					if arg, ok := a.(*ast.Ident); ok && arg.Name == "nonce" {
						allowed[arg] = true
						handed++
					}
				}
			}
		}
		return true
	})
	if defs != 1 {
		t.Errorf("dream.%s: %d definitions nonce := promptguard.NewNonce(), want exactly 1 — one nonce per run of the series", fn.Name.Name, defs)
	}
	if handed == 0 {
		t.Errorf("dream.%s: nonce is never handed to %s", fn.Name.Name, pair)
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "nonce" && !allowed[id] {
			t.Errorf("%s: dream.%s uses nonce other than defining it once from NewNonce and handing it to %s — "+
				"an assignment, a shadow, or a reference that lets the series' nonce outlive its run or reach another prompt",
				fset.Position(id.Pos()), fn.Name.Name, pair)
		}
		return true
	})
}
