package events

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

// TestArmGroupWait: wait joins the group, and at the end of its context names
// each arm still running once, however many goroutines it has.
func TestArmGroupWait(t *testing.T) {
	var g armGroup
	if left := g.wait(context.Background()); left != nil {
		t.Errorf("an empty group left %v", left)
	}
	release := make(chan struct{})
	for _, name := range []string{"dream", "dream", "a quick one", "backfill"} {
		g.start(name, func() {
			if name != "a quick one" {
				<-release
			}
		})
	}
	for { // the quick one returns by itself
		g.mu.Lock()
		n := len(g.running)
		g.mu.Unlock()
		if n == 2 {
			break
		}
	}
	over, cancel := context.WithCancel(context.Background())
	cancel()
	if left := g.wait(over); !slices.Equal(left, []string{"backfill", "dream"}) {
		t.Errorf("left at the end of the context: %v, want backfill and dream", left)
	}
	close(release)
	if left := g.wait(context.Background()); left != nil {
		t.Errorf("left after every arm returned: %v", left)
	}
}

// TestRunStartsItsArmsInAGroup: a goroutine Run starts with a bare go statement
// is one nobody waits for at the shutdown (issue #369, point 12).
func TestRunStartsItsArmsInAGroup(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "scheduler.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Name.Name != "Run" {
			continue
		}
		found = true
		ast.Inspect(fn, func(n ast.Node) bool {
			if g, ok := n.(*ast.GoStmt); ok {
				t.Errorf("%s: Run starts a goroutine with go; start it with s.arms.start, so that Wait joins it", fset.Position(g.Pos()))
			}
			return true
		})
	}
	if !found {
		t.Fatal("scheduler.go declares no Run, nothing is checked")
	}
}
