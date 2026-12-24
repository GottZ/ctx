// The census of the prompt builders, per function (#745, point 1). It used to
// hold a FILE: a second builder in a listed file, a builder that renders
// foreign text through a package-local helper, a listed test that does not
// call its builder, and a pass that only stands in a comment all stayed
// green. Here the module is parsed (go/ast) and read as a graph of functions
// and the functions they reference, so what is held is the builder itself.
//
// What the graph does not see, by construction: a method of another package
// (without types a call x.M() names no package; within one package every
// method of that name counts), a function reached through an interface or a
// function value handed across packages. Each such case ends in a function
// nobody seems to call, which the census reports, so it errs towards red.
//
// No DB, no build tag: runs under `go test -short`.
package promptguard_test

import (
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testtree"
)

const modulePath = "github.com/GottZ/ctx"

// guardFuncs render foreign text into a prompt.
var guardFuncs = map[string]bool{
	"promptguard.Wrap": true, "promptguard.GuardText": true, "promptguard.GuardLine": true, "promptguard.Neutralize": true,
}

// fn is one function, or one package-level variable with its initializer, as
// the census reads it.
type fn struct {
	key string // "<dir below the module root>.<Name>" or "<dir>.<Recv>.<Method>"
	dir string
	pos string
	// uses are the names it references, with how often: "promptguard.Fit" for a function,
	// constant or type of another package, the bare name for one of its own
	// (a method as ".Name"), "Whole:" for a key of a composite literal.
	uses map[string]int
	// calls are the names it calls, spelled as in uses.
	calls map[string]int
	refs  []string // the functions of the module it references, resolved
}

// module is the parsed module: the production functions, and the functions of
// the test files by directory.
type module struct {
	prod  map[string]*fn
	tests map[string]*fn
	// byName finds the functions of one directory by name ("Name", or ".Name"
	// for a method).
	byName map[string][]string
}

// parseModule parses sources, keyed by their path below the module root.
func parseModule(sources map[string][]byte) (*module, error) {
	m := &module{prod: map[string]*fn{}, tests: map[string]*fn{}, byName: map[string][]string{}}
	fset := token.NewFileSet()
	for _, file := range slices.Sorted(maps.Keys(sources)) {
		f, err := goparser.ParseFile(fset, file, sources[file], goparser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		dir, isTest := path.Dir(file), strings.HasSuffix(file, "_test.go")
		imports := map[string]string{} // local name -> package name
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			name := path.Base(p)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			if rel, ok := strings.CutPrefix(p, modulePath+"/"); ok {
				imports[name] = rel
			}
		}
		into := m.prod
		if isTest {
			into = m.tests
		}
		add := func(recv, name string, at token.Pos, body ast.Node) {
			key, short := dir+"."+name, name
			if recv != "" {
				key, short = dir+"."+recv+"."+name, "."+name
			}
			n := into[key]
			if n == nil {
				n = &fn{key: key, dir: dir, pos: fset.Position(at).String(), uses: map[string]int{}, calls: map[string]int{}}
				into[key] = n
				m.byName[dir+"\x00"+short] = append(m.byName[dir+"\x00"+short], key)
			}
			n.read(body, imports)
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Body == nil {
					continue
				}
				recv := ""
				if d.Recv != nil && len(d.Recv.List) > 0 {
					recv = recvName(d.Recv.List[0].Type)
				}
				add(recv, d.Name.Name, d.Pos(), d.Body)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if v, ok := spec.(*ast.ValueSpec); ok && len(v.Values) > 0 {
						for _, name := range v.Names {
							for _, val := range v.Values {
								add("", name.Name, v.Pos(), val)
							}
						}
					}
				}
			}
		}
	}
	for _, set := range []map[string]*fn{m.prod, m.tests} {
		for _, n := range set {
			seen := map[string]bool{}
			for u := range n.uses {
				for _, k := range m.resolve(n.dir, u) {
					if k != n.key && !seen[k] {
						seen[k] = true
						n.refs = append(n.refs, k)
					}
				}
			}
			slices.Sort(n.refs)
		}
	}
	return m, nil
}

// resolve names the functions a used name can be. A name of another package
// carries that package's directory ("internal/llm:Name").
func (m *module) resolve(dir, use string) []string {
	if d, name, ok := strings.Cut(use, ":"); ok && name != "" {
		return m.byName[d+"\x00"+name]
	}
	return m.byName[dir+"\x00"+use]
}

func recvName(t ast.Expr) string {
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if i, ok := t.(*ast.IndexExpr); ok {
		t = i.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return "?"
}

// read collects what node references and calls. Comments are no part of the
// tree, so a name in one is neither.
func (n *fn) read(node ast.Node, imports map[string]string) {
	name := func(e ast.Expr) (pkg, spelled string) {
		switch x := e.(type) {
		case *ast.Ident:
			return "", x.Name
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				if d, ok := imports[id.Name]; ok {
					return d, x.Sel.Name
				}
			}
			return "", "." + x.Sel.Name
		}
		return "", ""
	}
	add := func(set map[string]int, pkg, spelled string) {
		switch {
		case spelled == "":
		case pkg == "":
			set[spelled]++
		default:
			set[pkg+":"+spelled]++
			set[path.Base(pkg)+"."+spelled]++
		}
	}
	var visit func(ast.Node) bool
	visit = func(x ast.Node) bool {
		switch e := x.(type) {
		case *ast.CallExpr:
			pkg, spelled := name(e.Fun)
			add(n.calls, pkg, spelled)
		case *ast.SelectorExpr:
			pkg, spelled := name(e)
			add(n.uses, pkg, spelled)
			if pkg == "" {
				ast.Inspect(e.X, visit)
			}
			return false
		case *ast.CompositeLit:
			// A key with its literal's type: "ChainCall.WindowFallback:".
			if _, typ := name(e.Type); typ != "" {
				for _, el := range e.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						if id, ok := kv.Key.(*ast.Ident); ok {
							n.uses[typ+"."+id.Name+":"]++
						}
					}
				}
			}
		case *ast.KeyValueExpr:
			if id, ok := e.Key.(*ast.Ident); ok {
				n.uses[id.Name+":"]++
				ast.Inspect(e.Value, visit)
				return false
			}
		case *ast.Ident:
			n.uses[e.Name]++
		}
		return true
	}
	ast.Inspect(node, visit)
}

// closure is start and every function reachable from it, within the given
// sets of functions.
func closure(start *fn, sets ...map[string]*fn) map[string]*fn {
	out := map[string]*fn{}
	work := []*fn{start}
	for len(work) > 0 {
		n := work[len(work)-1]
		work = work[:len(work)-1]
		if n == nil || out[n.key] != nil {
			continue
		}
		out[n.key] = n
		for _, r := range n.refs {
			for _, set := range sets {
				work = append(work, set[r])
			}
		}
	}
	return out
}

func anyUses(fns map[string]*fn, name string) bool {
	for _, n := range fns {
		if n.uses[name] > 0 {
			return true
		}
	}
	return false
}

func anyCalls(fns map[string]*fn, name string) bool {
	for _, n := range fns {
		if n.calls[name] > 0 {
			return true
		}
	}
	return false
}

func reachesGuard(n *fn, fns map[string]*fn) bool {
	for g := range guardFuncs {
		if anyUses(closure(n, fns), g) {
			return true
		}
	}
	return false
}

// censusLists are the closed lists a module is held to (budget_gate_test.go).
type censusLists struct {
	builders   []promptBuilder
	none       map[string]string // no prompt builders
	wire       []string          // the functions that send a prompt
	notCallers map[string]string // users of those that are no pipeline's caller
	uses       []censusUse       // functions and what they have to use
}

// censusPrompts holds the prompt builders of m to the closed lists and
// returns what is wrong, one line each:
//
//   - every function that renders foreign text (a reference to a guard
//     function, or to a function that does) is a listed builder, listed as no
//     builder, or a helper every user of which ends in one of those. The
//     sender of a builder is no exception: a second rendering beside the
//     listed one is reported through it;
//   - every function that calls a wire function makes the call of a listed
//     builder's sender, or is listed as none, whether it renders foreign text
//     or not, and a llm.ChainCall names the operator's fallback window;
//   - a listed builder renders foreign text, calls its pass, and is reached
//     by its sender, which names the budget constant and derives it from the
//     window of the rows itself, not through another pipeline it calls;
//   - every named test exists and reaches the function whose worst case it is
//     listed for.
func censusPrompts(m *module, lists censusLists) []string {
	builders, none := lists.builders, lists.none
	bad := censusCalls(m, lists)
	listed := map[string]bool{}
	for _, b := range builders {
		listed[b.builder] = true
	}
	for k := range none {
		listed[k] = true
	}

	users := map[string][]string{}
	for _, n := range m.prod {
		for _, r := range n.refs {
			users[r] = append(users[r], n.key)
		}
	}
	// via[f] is the function f renders foreign text through ("" for a guard
	// function itself). A listed function ends the spread.
	via := map[string]string{}
	var work []string
	for _, n := range m.prod {
		for g := range guardFuncs {
			if n.uses[g] > 0 {
				via[n.key] = ""
			}
		}
		if _, ok := via[n.key]; ok {
			work = append(work, n.key)
		}
	}
	slices.Sort(work)
	for len(work) > 0 {
		k := work[0]
		work = work[1:]
		if listed[k] {
			continue
		}
		slices.Sort(users[k])
		for _, u := range users[k] {
			if _, seen := via[u]; !seen {
				via[u] = k
				work = append(work, u)
			}
		}
		if len(users[k]) == 0 {
			chain := k
			for h := via[k]; h != ""; h = via[h] {
				chain += " > " + h
			}
			bad = append(bad, fmt.Sprintf("%s: %s renders foreign text into a prompt and no listed builder stands on the way (%s) — list the builder with its "+
				"budget, its pass, the function that sends it and the test that renders its worst case (promptBuilders), or say why it is none (notPromptBuilders)",
				m.prod[k].pos, k, chain))
		}
	}

	for _, b := range builders {
		builder, sender := m.prod[b.builder], m.prod[b.sender]
		if builder == nil || sender == nil {
			bad = append(bad, fmt.Sprintf("%s: the builder %s or its sender %s does not exist", b.pipeline, b.builder, b.sender))
			continue
		}
		own, sent := closure(builder, m.prod), closure(sender, m.prod)
		if !reachesGuard(builder, m.prod) {
			bad = append(bad, b.builder+": listed as a prompt builder and renders no foreign text any more — a stale line")
		}
		if sent[b.builder] == nil {
			bad = append(bad, b.sender+": listed as the sender of "+b.builder+" and does not reach it")
		}
		where := own
		if b.pass.bySender() {
			where = sent
		}
		if !anyCalls(where, string(b.pass)) && !anyUses(where, string(b.pass)) {
			bad = append(bad, b.builder+": its budget pass "+string(b.pass)+" is gone")
		}
		if b.budget != "" && !anyUses(sent, "promptguard."+b.budget) {
			bad = append(bad, b.sender+": does not name the budget promptguard."+b.budget)
		}
		if caller := m.prod[b.call]; sender.uses[b.window] == 0 && (caller == nil || caller.uses[b.window] == 0) {
			bad = append(bad, b.sender+": the budget is not derived from the window of the rows that serve the call ("+b.window+")")
		}
		target := b.builder
		if b.tested != "" {
			target = b.tested
		}
		for _, test := range b.tests {
			dir, name, _ := strings.Cut(test, ":")
			tn := m.tests["internal/"+dir+"."+name]
			switch {
			case tn == nil:
				bad = append(bad, b.builder+": the worst-case test "+test+" does not exist")
			case closure(tn, m.tests, m.prod)[target] == nil:
				bad = append(bad, b.builder+": the worst-case test "+test+" does not reach "+target)
			}
		}
	}
	for k := range none {
		switch n := m.prod[k]; {
		case n == nil:
			bad = append(bad, k+": listed as no prompt builder and does not exist")
		case !reachesGuard(n, m.prod):
			bad = append(bad, k+": listed as no prompt builder but renders no foreign text any more — a stale line")
		}
	}
	slices.Sort(bad)
	return slices.Compact(bad)
}

// censusCalls holds the functions that make a model call to the lists, and
// the functions of lists.uses to what they have to use.
func censusCalls(m *module, lists censusLists) []string {
	var bad []string
	wire, callers := map[string]bool{}, map[string]promptBuilder{}
	for _, w := range lists.wire {
		wire[w] = true
		if m.prod[w] == nil {
			bad = append(bad, w+": listed as a wire function and does not exist")
		}
	}
	for _, b := range lists.builders {
		call := b.call
		if call == "" {
			call = b.sender
		}
		callers[call] = b
	}
	calls := map[string]int{}
	for _, n := range m.prod {
		// The literal of another package is its call: a method on it carries no
		// package here. A wire function handed on as a value counts as well.
		calls[n.key] = n.uses["llm.ChainCall"]
		for name, times := range n.uses {
			if slices.ContainsFunc(m.resolve(n.dir, name), func(k string) bool { return k != n.key && wire[k] }) {
				calls[n.key] += times
			}
		}
		if calls[n.key] == 0 {
			continue
		}
		b, listed := callers[n.key]
		if _, ok := lists.notCallers[n.key]; !listed && !ok {
			bad = append(bad, fmt.Sprintf("%s: %s makes a model call and is the caller of no listed prompt — list its builder (promptBuilders), "+
				"or say why it is none (notPromptCallers)", n.pos, n.key))
		}
		if listed && calls[n.key] > 1 {
			bad = append(bad, fmt.Sprintf("%s: %s makes %d model calls and is listed for one prompt — a second prompt needs a function and a line of its own",
				n.pos, n.key, calls[n.key]))
		}
		if listed && n.uses["ChainCall"]+n.uses["llm.ChainCall"] > 0 && b.pass != passRefuse && n.uses[windowOfCall] == 0 {
			bad = append(bad, n.key+": its ChainCall does not name the window of a row that declares none (WindowFallback)")
		}
	}
	for k := range callers {
		if m.prod[k] != nil && calls[k] == 0 {
			bad = append(bad, k+": listed as the caller of a prompt and makes no model call")
		}
	}
	for k := range lists.notCallers {
		if calls[k] == 0 {
			bad = append(bad, k+": listed as no caller of a prompt and makes no model call any more — a stale line")
		}
	}
	for _, u := range lists.uses {
		if n := m.prod[u.fn]; n == nil || n.uses[u.name] < max(u.times, 1) {
			bad = append(bad, u.fn+": does not use "+u.name+" any more, which the lists rely on")
		}
	}
	return bad
}

// moduleSources reads the Go files below internal and cmd, but this package's
// own (it is the guard).
func moduleSources(t *testing.T) map[string][]byte {
	t.Helper()
	root := moduleRoot(t)
	out := map[string][]byte{}
	for _, top := range []string{"internal", "cmd"} {
		err := testtree.WalkDir(filepath.Join(root, top), func(p string, d os.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if d.Name() == "testdata" || rel == "internal/promptguard" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".go") {
				return nil
			}
			src, rerr := os.ReadFile(p)
			out[rel] = src
			return rerr
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}
	return out
}

// censusBase is a small module with one listed builder: the shape of the real
// ones. Each mutation of TestPromptCensusCatches changes one of its files.
var censusBase = map[string]string{
	"internal/p/builder.go": `package p
import "github.com/GottZ/ctx/internal/promptguard"
import "github.com/GottZ/ctx/internal/llm"
func line(s string) string { return promptguard.GuardLine(s) }
func prompt(s string, budget int) string {
	fitted, _ := promptguard.Fit(0, nil, budget)
	return line(s) + fitted
}
func Send(s string) { llm.ChainCall{User: prompt(s, llm.PromptRows{}.Budget(promptguard.BudgetP)), WindowFallback: 1}.Do() }
`,
	"internal/p/builder_test.go": `package p
import "testing"
func render(s string) string { return prompt(s, 1) }
func TestWorstCase(t *testing.T) { _ = render("x") }
func TestOther(t *testing.T) { _ = line("x") }
`,
	"internal/llm/rows.go": `package llm
type PromptRows struct{}
func (PromptRows) Budget(c int) int { return c }
func HoldingRows() {}
type ChainCall struct { User string; WindowFallback int }
func (ChainCall) Do() { HoldingRows(); wire() }
func wire() {}
`,
}

func censusVerdict(t *testing.T, edit map[string]string, none map[string]string, tests ...string) []string {
	t.Helper()
	src := map[string][]byte{}
	for f, s := range censusBase {
		src[f] = []byte(s)
	}
	for f, s := range edit {
		src[f] = []byte(s)
	}
	m, err := parseModule(src)
	if err != nil {
		t.Fatal(err)
	}
	return censusPrompts(m, censusLists{none: none,
		builders: []promptBuilder{{pipeline: "p", builder: "internal/p.prompt", sender: "internal/p.Send",
			budget: "BudgetP", pass: passFit, window: windowRows, tests: append([]string{"p:TestWorstCase"}, tests...)}},
		wire:       []string{"internal/llm.wire", "internal/llm.ChainCall.Do"},
		notCallers: map[string]string{"internal/llm.ChainCall.Do": "wire"},
		uses:       []censusUse{{fn: "internal/llm.ChainCall.Do", name: "HoldingRows"}}})
}

// TestPromptCensusCatches: each way a prompt can lose its budget, or a list
// its truth, is one line of the census. The first five are the mutations the
// per-file census stayed green on (#745).
func TestPromptCensusCatches(t *testing.T) {
	if bad := censusVerdict(t, nil, nil); len(bad) > 0 {
		t.Fatalf("the base is red: %v", bad)
	}
	builder := censusBase["internal/p/builder.go"]
	for _, tc := range []struct {
		name  string
		edit  map[string]string
		none  map[string]string
		tests []string
		want  string
	}{
		{name: "a second builder in the listed file",
			edit: map[string]string{"internal/p/builder.go": builder + "func Second(s string) string { return promptguard.GuardText(s) }\n"},
			want: "internal/p.Second renders foreign text"},
		{name: "a second builder through a local helper",
			edit: map[string]string{"internal/p/second.go": "package p\nfunc second(s string) string { return line(s) }\nfunc SendSecond(s string) string { return second(s) }\n"},
			want: "internal/p.SendSecond > internal/p.second > internal/p.line"},
		{name: "a second builder beside the listed one in its sender",
			edit: map[string]string{"internal/p/builder.go": strings.Replace(builder, "func Send(s string) {", "func Send(s string) { _ = line(s);", 1)},
			want: "internal/p.Send renders foreign text"},
		{name: "a builder through a helper of another package",
			edit: map[string]string{"internal/q/q.go": "package q\nimport \"github.com/GottZ/ctx/internal/p\"\nfunc Build(s string) string { return p.Line(s) }\n",
				"internal/p/export.go": "package p\nfunc Line(s string) string { return line(s) }\n"},
			want: "internal/q.Build > internal/p.Line > internal/p.line"},
		{name: "the guard as a value",
			edit: map[string]string{"internal/p/value.go": "package p\nimport \"github.com/GottZ/ctx/internal/promptguard\"\nfunc Value() func(string) string { f := promptguard.GuardText; return f }\n"},
			want: "internal/p.Value renders foreign text"},
		{name: "a listed test that does not reach the builder", tests: []string{"p:TestOther"},
			want: "the worst-case test p:TestOther does not reach internal/p.prompt"},
		{name: "a listed test that does not exist", tests: []string{"p:TestGone"},
			want: "the worst-case test p:TestGone does not exist"},
		{name: "the pass is a comment",
			edit: map[string]string{"internal/p/builder.go": strings.Replace(builder, "fitted, _ := promptguard.Fit(0, nil, budget)", "fitted := \"\" // promptguard.Fit(0, nil, budget)", 1)},
			want: "its budget pass promptguard.Fit is gone"},
		{name: "the window is not asked for",
			edit: map[string]string{"internal/p/builder.go": strings.Replace(builder, "llm.PromptRows{}.Budget(promptguard.BudgetP)", "llm.Rows(promptguard.BudgetP)", 1)},
			want: "the budget is not derived from the window"},
		{name: "the window is asked for by a helper of another pipeline alone",
			edit: map[string]string{"internal/p/builder.go": strings.Replace(builder, "llm.PromptRows{}.Budget(promptguard.BudgetP)", "other(promptguard.BudgetP)", 1),
				"internal/p/other.go": "package p\nimport \"github.com/GottZ/ctx/internal/llm\"\nfunc other(c int) int { return llm.PromptRows{}.Budget(c) }\n"},
			want: "the budget is not derived from the window"},
		{name: "a model call past the guard",
			edit: map[string]string{"internal/p/raw.go": "package p\nimport \"github.com/GottZ/ctx/internal/llm\"\nfunc Raw(s string) { llm.ChainCall{User: s, WindowFallback: 1}.Do() }\n"},
			want: "internal/p.Raw makes a model call and is the caller of no listed prompt"},
		{name: "a second model call beside the listed one",
			edit: map[string]string{"internal/p/builder.go": strings.Replace(builder, "func Send(s string) {", "func Send(s string) { llm.ChainCall{User: s, WindowFallback: 1}.Do();", 1)},
			want: "internal/p.Send makes 2 model calls"},
		{name: "a call without the operator's window",
			edit: map[string]string{"internal/p/builder.go": strings.Replace(builder, ", WindowFallback: 1", "", 1)},
			want: "internal/p.Send: its ChainCall does not name the window"},
		{name: "a walk that leaves no row out",
			edit: map[string]string{"internal/llm/rows.go": strings.Replace(censusBase["internal/llm/rows.go"], "HoldingRows(); wire()", "wire()", 1)},
			want: "internal/llm.ChainCall.Do: does not use HoldingRows any more"},
		{name: "another budget",
			edit: map[string]string{"internal/p/builder.go": strings.Replace(builder, "promptguard.BudgetP", "promptguard.BudgetQ", 1)},
			want: "does not name the budget promptguard.BudgetP"},
		{name: "a builder that renders nothing",
			edit: map[string]string{"internal/p/builder.go": strings.Replace(builder, "return promptguard.GuardLine(s)", "return s", 1)},
			want: "internal/p.prompt: listed as a prompt builder and renders no foreign text any more"},
		{name: "a stale entry of the other list", none: map[string]string{"internal/llm.PromptRows.Budget": "x"},
			want: "internal/llm.PromptRows.Budget: listed as no prompt builder but renders no foreign text any more"},
	} {
		bad := censusVerdict(t, tc.edit, tc.none, tc.tests...)
		if len(bad) == 0 || !strings.Contains(strings.Join(bad, "\n"), tc.want) {
			t.Errorf("%s: census %q, want a line with %q", tc.name, bad, tc.want)
		}
	}
}
