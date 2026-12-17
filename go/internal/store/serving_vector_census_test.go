package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The census of the serving vector column (harrier W1d). A vector reaches
// context_blocks.embedding through exactly one function, writeServingVectors
// in internal/store/embedding_space.go, which checks — in the write's
// transaction, under a lock that orders it against a confirm's or a
// rollback's swap — that the vector's model is the one the column holds. A
// second way to write the column would skip that check and could put another
// model's space into it, with the same length and without an error. The
// census reads every non-test Go file of the module (the parser ignores build
// constraints) and every migration, and reports each way to write a vector
// into the column other than that one:
//
//   - a SQL assignment to embedding whose value is not NULL and not the
//     keep-or-drop form CASE WHEN … THEN embedding END (an UPDATE's SET, an
//     ON CONFLICT … DO UPDATE, a trigger's NEW.embedding :=), outside the one
//     sanctioned SET list storeEmbeddingSet;
//   - a tuple SET naming embedding, an INSERT INTO context_blocks that names
//     embedding or has no column list, a COPY into context_blocks, a
//     CopyFrom naming context_blocks, a column renamed TO embedding;
//   - the bare string "embedding" (a column name handed to SQL built at run
//     time) outside the cutover's renames and the model alias kind;
//   - a reference to storeEmbeddingSet outside writeServingVectors.
//
// What stays out, on purpose: the cutover's RENAME of the columns (the swap
// itself, internal/events/embed_cutover.go), and writes of embedding_next,
// which is not the serving column (the migration arm guards it with
// migrationUnswapped).
func TestServingVectorWritesCensus(t *testing.T) {
	root := servingCensusRoot(t)
	fset := token.NewFileSet()
	var findings []string
	seen := map[string]int{}
	files := 0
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
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go"):
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			files++
			findings = append(findings, servingVectorGoWrites(fset, f, rel, seen)...)
		case strings.HasPrefix(rel, "migrations/") && strings.HasSuffix(path, ".sql"):
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files++
			for _, fd := range servingVectorSQLWrites(string(body)) {
				findings = append(findings, rel+": "+fd)
			}
			if servingNullAssignment.MatchString(strings.ToLower(string(body))) {
				seen["migration NULL assignment"]++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("census walk %s: %v", root, err)
	}
	t.Logf("census: %d files read, %d way(s) to write the serving vector column outside writeServingVectors", files, len(findings))
	if len(findings) > 0 {
		t.Errorf("these write context_blocks.embedding without the serving space check — route them through store.StoreEmbeddingFrom / StoreEmbeddingIfUnchanged (writeServingVectors):\n  %s",
			strings.Join(findings, "\n  "))
	}
	// A census that reads the wrong tree finds nothing and passes, so it has
	// to have met the known sites: the sanctioned SET list and its one user,
	// the cutover's renames and its sweep, the keep-or-drop of a content
	// change, and the trigger of migration 176.
	for _, must := range []string{
		"storeEmbeddingSet declared in internal/store/embedding_space.go",
		"storeEmbeddingSet used in writeServingVectors",
		`"embedding" in internal/events/embed_cutover.go`,
		"NULL assignment in internal/events/embed_cutover.go",
		"CASE keep assignment in internal/store/blocks.go",
		"migration NULL assignment",
	} {
		if seen[must] == 0 {
			t.Errorf("census did not meet %q under %s (%d files read) — wrong root, or the site moved: %v", must, root, files, seen)
		}
	}
}

// TestServingVectorCensusDetects probes the census itself: a census that
// cannot see a write passes forever.
func TestServingVectorCensusDetects(t *testing.T) {
	for _, tc := range []struct {
		name, rel, src string
		want           int
	}{
		{"an UPDATE with a parameter", "internal/x/x.go", "package x\nconst q = `UPDATE context_blocks SET embedding = $1 WHERE id = $2`", 1},
		{"a copy of embedding_next", "internal/x/x.go", "package x\nconst q = `UPDATE context_blocks SET embed_model = embed_model_next, embedding = embedding_next`", 1},
		{"an upsert", "internal/x/x.go", "package x\nconst q = `INSERT INTO context_blocks (id) VALUES ($1) ON CONFLICT (id) DO UPDATE SET embedding = EXCLUDED.embedding`", 1},
		{"a tuple SET", "internal/x/x.go", "package x\nconst q = `UPDATE context_blocks SET (embedding, embed_model) = ($1, $2)`", 1},
		{"an INSERT naming the column", "internal/x/x.go", "package x\nconst q = `INSERT INTO context_blocks (title, embedding) VALUES ($1, $2)`", 1},
		{"an INSERT without a column list", "internal/x/x.go", "package x\nconst q = `INSERT INTO context_blocks SELECT * FROM staged`", 1},
		{"a COPY", "internal/x/x.go", "package x\nconst q = `COPY context_blocks FROM STDIN`", 1},
		{"a rename onto the column", "internal/x/x.go", "package x\nconst q = `ALTER TABLE context_blocks RENAME COLUMN v TO embedding`", 1},
		{"the column name for SQL built at run time", "internal/x/x.go", "package x\nvar col = \"embedding\"", 1},
		{"CopyFrom into the table", "internal/x/x.go", "package x\nfunc f(c interface{ CopyFrom(a, b any) }) { c.CopyFrom([]string{\"context_blocks\"}, nil) }", 1},
		{"the sanctioned SET list elsewhere", "internal/store/other.go", "package store\nconst storeEmbeddingSet = `embedding = $2, embed_model = $3`", 1},
		{"the SET list used outside the checked write", "internal/store/embedding_space.go",
			"package store\nconst storeEmbeddingSet = `embedding = $2`\nfunc writeServingVectors() { _ = storeEmbeddingSet }\nfunc other() { _ = `UPDATE context_blocks SET ` + storeEmbeddingSet }", 1},
		{"the checked write itself", "internal/store/embedding_space.go",
			"package store\nconst storeEmbeddingSet = `embedding = $2`\nfunc writeServingVectors() { _ = `UPDATE context_blocks SET ` + storeEmbeddingSet }", 0},
		{"NULL is no vector", "internal/x/x.go", "package x\nconst q = `UPDATE context_blocks SET embedding = NULL, embed_model = NULL`", 0},
		{"keep or drop is no new vector", "internal/x/x.go", "package x\nconst q = `UPDATE context_blocks SET embedding = CASE WHEN r.keep THEN embedding END`", 0},
		{"the _next pair is not the serving column", "internal/x/x.go", "package x\nconst q = `UPDATE context_blocks SET embedding_next = $2, embed_model_next = $3`", 0},
		{"a comparison is no write", "internal/x/x.go", "package x\nconst q = `SELECT 1 FROM context_blocks WHERE embedding <=> $1 < 0.1 AND embedding_stale = false`", 0},
		{"an INSERT with a column list without it", "internal/x/x.go", "package x\nconst q = `INSERT INTO context_blocks (title, content) VALUES ($1, $2)`", 0},
		{"JSON field names are no column", "internal/x/x.go", "package x\ntype T struct{ E []float32 `json:\"embedding\"` }", 0},
		{"the cutover's renames", "internal/events/embed_cutover.go", "package events\nvar r = [][2]string{{\"embedding\", \"embedding_old\"}}", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, tc.rel, tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := servingVectorGoWrites(fset, f, tc.rel, map[string]int{}); len(got) != tc.want {
				t.Errorf("census found %d way(s) %v, want %d", len(got), got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name, sql string
		want      int
	}{
		{"a trigger setting a vector", "CREATE FUNCTION f() RETURNS trigger AS $$ BEGIN NEW.embedding := NEW.embedding_next; RETURN NEW; END $$ LANGUAGE plpgsql;", 1},
		{"a data fix", "UPDATE context_blocks SET embedding = embedding_old WHERE embed_model = 'x';", 1},
		{"a trigger dropping it", "BEGIN\n  NEW.embedding        := NULL;\nEND", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := servingVectorSQLWrites(tc.sql); len(got) != tc.want {
				t.Errorf("census found %d way(s) %v, want %d", len(got), got, tc.want)
			}
		})
	}
}

const (
	servingWriteFile = "internal/store/embedding_space.go"
	servingWriteFunc = "writeServingVectors"
	servingSetConst  = "storeEmbeddingSet"
)

var (
	// An assignment to the column: not preceded by a name character (that
	// would be another column, x_embedding), the value after it. := is the
	// PL/pgSQL form.
	servingAssignment = regexp.MustCompile(`(?:^|[^a-z0-9_])embedding\s*:?=\s*`)
	// Values that put no vector there: NULL, or the keep-or-drop form of a
	// content change (InvalidateEmbeddingTx).
	servingNullValue  = regexp.MustCompile(`^null\b`)
	servingKeepValue  = regexp.MustCompile(`^case\s+when\s+[^;]*?\s+then\s+embedding\s+end\b`)
	servingTupleSet   = regexp.MustCompile(`set\s*\(([^)]*)\)\s*=`)
	servingInsert     = regexp.MustCompile(`insert\s+into\s+(?:public\.)?context_blocks\b\s*(\([^)]*\))?`)
	servingCopy       = regexp.MustCompile(`\bcopy\s+(?:public\.)?context_blocks\b`)
	servingRenameOnto = regexp.MustCompile(`rename\s+column\s+\S+\s+to\s+embedding\b`)
	servingColumnWord = regexp.MustCompile(`\bembedding\b`)
	servingSpaces     = regexp.MustCompile(`\s+`)
	// servingNullAssignment is the dropped form, for the census's proof that
	// it read the sites it knows.
	servingNullAssignment = regexp.MustCompile(`(?:^|[^a-z0-9_])embedding\s*:?=\s*null\b`)
)

// servingVectorSQLWrites names each way text writes a vector into the
// serving column. text is SQL: a migration or a string literal.
func servingVectorSQLWrites(text string) []string {
	s := servingSpaces.ReplaceAllString(strings.ToLower(text), " ")
	var out []string
	for _, m := range servingAssignment.FindAllStringIndex(s, -1) {
		value := s[m[1]:]
		if !servingNullValue.MatchString(value) && !servingKeepValue.MatchString(value) {
			out = append(out, "assigns a value to embedding: "+servingSnippet(s, m[0]))
		}
	}
	for _, m := range servingTupleSet.FindAllStringSubmatch(s, -1) {
		if servingColumnWord.MatchString(m[1]) {
			out = append(out, "a tuple SET names embedding: "+m[0])
		}
	}
	for _, m := range servingInsert.FindAllStringSubmatch(s, -1) {
		switch {
		case m[1] == "":
			out = append(out, "an INSERT INTO context_blocks without a column list: "+m[0])
		case servingColumnWord.MatchString(m[1]):
			out = append(out, "an INSERT INTO context_blocks names embedding: "+m[0])
		}
	}
	for _, m := range servingCopy.FindAllString(s, -1) {
		out = append(out, "a COPY into context_blocks: "+m)
	}
	for _, m := range servingRenameOnto.FindAllString(s, -1) {
		out = append(out, "renames a column to embedding: "+m)
	}
	return out
}

func servingSnippet(s string, at int) string {
	end := at + 60
	if end > len(s) {
		end = len(s)
	}
	return strings.TrimSpace(s[at:end])
}

// servingVectorGoWrites names each way a Go file (rel, slash-separated from
// the module root) writes a vector into the serving column, and counts the
// sanctioned and the known harmless sites in seen.
func servingVectorGoWrites(fset *token.FileSet, f *ast.File, rel string, seen map[string]int) []string {
	var out []string
	at := func(pos token.Pos, what string) {
		out = append(out, rel+":"+strconv.Itoa(fset.Position(pos).Line)+": "+what)
	}
	// The sanctioned SET list: the value of storeEmbeddingSet in the file of
	// the checked write. Its literal, its declaration and its uses inside the
	// checked write are the one way in.
	sanctioned := map[*ast.BasicLit]bool{}
	decls := map[*ast.Ident]bool{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name != servingSetConst {
					continue
				}
				decls[name] = true
				if rel != servingWriteFile || i >= len(vs.Values) {
					continue
				}
				if lit, ok := vs.Values[i].(*ast.BasicLit); ok {
					sanctioned[lit] = true
					seen["storeEmbeddingSet declared in "+servingWriteFile]++
				}
			}
		}
	}
	inChecked := map[*ast.Ident]bool{}
	if rel == servingWriteFile {
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == servingWriteFunc && fd.Body != nil {
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok && id.Name == servingSetConst {
						inChecked[id] = true
						seen["storeEmbeddingSet used in "+servingWriteFunc]++
					}
					return true
				})
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			if n.Name == servingSetConst && !decls[n] && !inChecked[n] {
				at(n.Pos(), "uses storeEmbeddingSet outside "+servingWriteFunc)
			}
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "CopyFrom" {
				for _, arg := range n.Args {
					ast.Inspect(arg, func(m ast.Node) bool {
						if lit, ok := m.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if v, err := strconv.Unquote(lit.Value); err == nil && v == "context_blocks" {
								at(lit.Pos(), "CopyFrom into context_blocks")
							}
						}
						return true
					})
				}
			}
		case *ast.BasicLit:
			if n.Kind != token.STRING {
				return true
			}
			v, err := strconv.Unquote(n.Value)
			if err != nil {
				return true
			}
			if v == "embedding" {
				switch rel {
				case "internal/events/embed_cutover.go":
					seen[`"embedding" in `+rel]++
				case "internal/modelalias/registry.go": // the alias kind, not a column
				default:
					at(n.Pos(), `names the column "embedding" for SQL built at run time`)
				}
				return true
			}
			lower := strings.ToLower(v)
			if servingNullAssignment.MatchString(lower) {
				seen["NULL assignment in "+rel]++
			}
			if strings.Contains(lower, "then embedding end") {
				seen["CASE keep assignment in "+rel]++
			}
			if sanctioned[n] {
				return true
			}
			for _, w := range servingVectorSQLWrites(v) {
				at(n.Pos(), w)
			}
		}
		return true
	})
	return out
}

// servingCensusRoot is the module root: the go.mod above the package
// directory (go test runs in it; runtime.Caller is a module path under
// -trimpath).
func servingCensusRoot(t *testing.T) string {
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
			t.Fatal("no go.mod above the package directory")
		}
		dir = parent
	}
}
