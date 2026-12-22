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

	"github.com/GottZ/ctx/internal/testtree"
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
// into the column other than that one. SQL is read with its comments removed,
// its identifier quotes dropped and its case folded, and a Go string built by
// + from literals and other operands is read as one text:
//
//   - a SQL assignment to embedding whose value is not NULL and not the
//     keep-or-drop form CASE WHEN … THEN embedding END with one branch (an
//     UPDATE's SET, an ON CONFLICT … DO UPDATE, a trigger's NEW.embedding :=),
//     outside the one sanctioned SET list storeEmbeddingSet;
//   - a tuple SET naming embedding, an INSERT INTO context_blocks that names
//     embedding or has no column list, a MERGE INTO context_blocks, a COPY
//     into context_blocks, a CopyFrom naming context_blocks, a column renamed
//     TO embedding, the column name as SQL data ('embedding', for EXECUTE
//     format or jsonb_build_object) other than the model alias kind, a
//     json(b)_populate_record (a whole row written from a document);
//   - the bare string "embedding" (a column name handed to SQL built at run
//     time) outside the cutover's renames and the model alias kind;
//   - a reference to storeEmbeddingSet outside writeServingVectors;
//   - on the caller's side: an EmbeddingSource literal outside
//     EmbeddingSourceOf and the seeding form StoreEmbedding (its fields are
//     unexported, so outside the package only the zero value can be written,
//     which is refused), and a call of the seeding form StoreEmbedding in
//     production code (it names no proof and no tenant).
//
// What stays out, on purpose: the cutover's RENAME of the columns (the swap
// itself, internal/events/embed_cutover.go), and writes of embedding_next,
// which is not the serving column (the migration arm guards it with
// migrationUnswapped). Not seen: SQL text assembled from pieces none of which
// names the column (|| in dynamic PL/pgSQL, a table name in a variable for
// CopyFrom), an ALTER COLUMN embedding TYPE … USING …, a PL/pgSQL variable
// named embedding, a backend row built field by field before
// EmbeddingSourceOf, and a caller that changes the tenant field of a source
// inside this package.
func TestServingVectorWritesCensus(t *testing.T) {
	root := servingCensusRoot(t)
	fset := token.NewFileSet()
	var findings []string
	seen := map[string]int{}
	files := 0
	err := testtree.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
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
			known := servingDataKnown[rel]
			for _, fd := range servingVectorSQLWrites(string(body)) {
				if known > 0 && strings.HasPrefix(fd, servingDataFinding) {
					known--
					seen["known SQL data in an applied migration"]++
					continue
				}
				findings = append(findings, rel+": "+fd)
			}
			if servingNullAssignment.MatchString(servingNormalize(string(body))) {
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
		t.Errorf("these write context_blocks.embedding without the serving space check — route them through store.StoreEmbeddingFrom / StoreEmbeddingIfUnchanged with store.EmbeddingSourceOf (writeServingVectors):\n  %s",
			strings.Join(findings, "\n  "))
	}
	// A census that reads the wrong tree finds nothing and passes, so it has
	// to have met the known sites: the sanctioned SET list and its one user,
	// the source of a row and the seeding form, the cutover's renames and its
	// sweep, the keep-or-drop of a content change, and the trigger of
	// migration 176.
	for _, must := range []string{
		"storeEmbeddingSet declared in internal/store/embedding_space.go",
		"storeEmbeddingSet used in writeServingVectors",
		"EmbeddingSource literal in EmbeddingSourceOf",
		"EmbeddingSource literal in StoreEmbedding",
		`"embedding" in cutoverColumnRenames`,
		"NULL assignment in internal/events/embed_cutover.go",
		"CASE keep assignment in internal/store/blocks.go",
		"migration NULL assignment",
		"known SQL data in an applied migration",
	} {
		if seen[must] == 0 {
			t.Errorf("census did not meet %q under %s (%d files read) — wrong root, or the site moved: %v", must, root, files, seen)
		}
	}
}

// TestServingVectorCensusDetects probes the census itself: a census that
// cannot see a write passes forever. The later groups are the forms two
// independent reviews of W1d found the census blind for.
func TestServingVectorCensusDetects(t *testing.T) {
	const x = "internal/x/x.go"
	for _, tc := range []struct {
		name, rel, src string
		want           int
	}{
		{"an UPDATE with a parameter", x, "package x\nconst q = `UPDATE context_blocks SET embedding = $1 WHERE id = $2`", 1},
		{"a copy of embedding_next", x, "package x\nconst q = `UPDATE context_blocks SET embed_model = embed_model_next, embedding = embedding_next`", 1},
		{"an upsert", x, "package x\nconst q = `INSERT INTO context_blocks (id) VALUES ($1) ON CONFLICT (id) DO UPDATE SET embedding = EXCLUDED.embedding`", 1},
		{"a tuple SET", x, "package x\nconst q = `UPDATE context_blocks SET (embedding, embed_model) = ($1, $2)`", 1},
		{"an INSERT naming the column", x, "package x\nconst q = `INSERT INTO context_blocks (title, embedding) VALUES ($1, $2)`", 1},
		{"an INSERT without a column list", x, "package x\nconst q = `INSERT INTO context_blocks SELECT * FROM staged`", 1},
		{"a COPY", x, "package x\nconst q = `COPY context_blocks FROM STDIN`", 1},
		{"a rename onto the column", x, "package x\nconst q = `ALTER TABLE context_blocks RENAME COLUMN v TO embedding`", 1},
		{"the column name for SQL built at run time", x, "package x\nvar col = \"embedding\"", 1},
		{"CopyFrom into the table", x, "package x\nfunc f(c interface{ CopyFrom(a, b any) }) { c.CopyFrom([]string{\"context_blocks\"}, nil) }", 1},
		{"the sanctioned SET list elsewhere", "internal/store/other.go", "package store\nconst storeEmbeddingSet = `embedding = $2, embed_model = $3`", 1},
		{"the SET list used outside the checked write", servingWriteFile,
			"package store\nconst storeEmbeddingSet = `embedding = $2`\nfunc writeServingVectors() { _ = storeEmbeddingSet }\nfunc other() { _ = `UPDATE context_blocks SET ` + storeEmbeddingSet }", 1},
		{"a source by hand outside EmbeddingSourceOf", "internal/store/other.go", "package store\nfunc f() { _ = EmbeddingSource{model: \"m\", tenant: true} }", 1},
		{"the zero source outside the package", x, "package x\nimport \"github.com/GottZ/ctx/internal/store\"\nvar s = store.EmbeddingSource{}", 1},
		{"the seeding form in production code", x, "package x\nimport \"github.com/GottZ/ctx/internal/store\"\nfunc f() { _ = store.StoreEmbedding(nil, nil, \"\", \"m\", nil) }", 1},
		// Forms of the review of W1d (2026-12-17).
		{"a quoted column", x, "package x\nconst q = `UPDATE context_blocks SET \"embedding\" = $2 WHERE id = $1`", 1},
		{"a comment before the assignment", x, "package x\nconst q = `UPDATE context_blocks SET embedding /* v */ = $2 WHERE id = $1`", 1},
		{"a CASE with a second branch", x, "package x\nconst q = `UPDATE context_blocks b SET embedding = CASE WHEN v.id IS NOT NULL THEN v.vec WHEN true THEN embedding END FROM v WHERE b.id = v.id`", 1},
		{"a CASE with an ELSE", x, "package x\nconst q = `UPDATE context_blocks SET embedding = CASE WHEN keep THEN embedding ELSE $2 END`", 1},
		{"a MERGE", x, "package x\nconst q = `MERGE INTO context_blocks b USING s ON b.id = s.id WHEN NOT MATCHED THEN INSERT (id, title, content, embedding) VALUES (s.id, s.t, s.c, s.v)`", 1},
		{"a quoted table", x, "package x\nconst q = `INSERT INTO \"context_blocks\" (id, embedding) VALUES ($1, $2)`", 1},
		{"the column name joined from pieces", x, "package x\nimport \"fmt\"\nvar q = fmt.Sprintf(`UPDATE context_blocks SET %s = $2 WHERE id = $1`, \"embed\"+\"ding\")", 1},
		{"an assignment split over two literals", x, "package x\nvar q = `UPDATE context_blocks SET embedding ` + `= $2 WHERE id = $1`", 1},
		{"the SET list joined with a WHERE stays sanctioned only in the checked write", servingWriteFile,
			"package store\nconst storeEmbeddingSet = `embedding = $2`\nfunc writeServingVectors() { _ = `UPDATE context_blocks SET ` + storeEmbeddingSet + ` WHERE id = $1` }", 0},
		// Forms of the second review of W1d (2026-12-17).
		{"a comment marker inside a string literal", x, "package x\nconst q = `UPDATE context_blocks SET title = 'a--b', embedding = $2 WHERE id = $1`", 1},
		{"a block comment opened inside one literal", x, "package x\nconst q = `UPDATE context_blocks SET title = '/*', embedding = $2, content = '*/' WHERE id = $1`", 1},
		{"a CASE whose second branch follows THEN(", x, "package x\nconst q = `UPDATE context_blocks SET embedding = CASE WHEN v.id IS NOT NULL THEN(v.vec) WHEN true THEN embedding END`", 1},
		{"a tuple after another assignment", x, "package x\nconst q = `UPDATE context_blocks SET embed_model = $3, (embedding, embedding_stale) = ($2, false) WHERE id = $1`", 1},
		{"the column name in capitals", x, "package x\nvar col = \"Embedding\"", 1},
		{"the column name with a blank", x, "package x\nvar col = \"embedding \"", 1},
		{"a source of a row made up on the spot", x, "package x\nimport (\n\"github.com/GottZ/ctx/internal/backends\"\n\"github.com/GottZ/ctx/internal/store\"\n)\nvar s = store.EmbeddingSourceOf(&backends.Backend{Scope: \"t1\"}, \"embed\")", 1},
		{"the column name elsewhere in the cutover", servingSwapFile, "package events\nvar col = \"embedding\"", 1},
		// What stays quiet.
		{"the checked write itself", servingWriteFile,
			"package store\nconst storeEmbeddingSet = `embedding = $2`\nfunc writeServingVectors() { _ = `UPDATE context_blocks SET ` + storeEmbeddingSet }", 0},
		{"NULL is no vector", x, "package x\nconst q = `UPDATE context_blocks SET embedding = NULL, embed_model = NULL`", 0},
		{"keep or drop is no new vector", x, "package x\nconst q = `UPDATE context_blocks SET embedding = CASE WHEN r.keep THEN embedding END`", 0},
		{"the _next pair is not the serving column", x, "package x\nconst q = `UPDATE context_blocks SET embedding_next = $2, embed_model_next = $3`", 0},
		{"a comparison is no write", x, "package x\nconst q = `SELECT 1 FROM context_blocks WHERE embedding <=> $1 < 0.1 AND embedding_stale = false`", 0},
		{"an INSERT with a column list without it", x, "package x\nconst q = `INSERT INTO context_blocks (title, content) VALUES ($1, $2)`", 0},
		{"JSON field names are no column", x, "package x\ntype T struct{ E []float32 `json:\"embedding\"` }", 0},
		{"a JSON answer built from pieces", x, "package x\nvar s = `{\"object\":\"embedding\",\"index\":` + \"1\" + `,\"embedding\":`", 0},
		{"the model alias kind in SQL", x, "package x\nconst q = `SELECT 1 FROM context_model_aliases a WHERE a.kind = 'embedding'`", 0},
		{"the cutover's renames", servingSwapFile, "package events\nvar cutoverColumnRenames = [][2]string{{\"embedding\", \"embedding_old\"}}", 0},
		{"a string literal with an apostrophe and a comment", x, "package x\nconst q = `UPDATE context_blocks SET title = 'it''s' -- embedding = $2\n WHERE id = $1`", 0},
		{"the source of a row", servingWriteFile, "package store\nfunc EmbeddingSourceOf() EmbeddingSource { return EmbeddingSource{model: \"m\"} }", 0},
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
		{"a quoted data fix", "UPDATE context_blocks SET \"embedding\" = embedding_old;", 1},
		{"dynamic SQL in PL/pgSQL", "EXECUTE format('UPDATE context_blocks SET %I = $1 WHERE id = $2', 'embedding') USING v, id;", 1},
		{"a row from a document", "NEW := jsonb_populate_record(NEW, jsonb_build_object('embedding', NEW.embedding_next));", 2},
		{"a SELECT INTO the new row", "SELECT v INTO NEW.embedding FROM staged WHERE id = NEW.id;", 1},
		{"a trigger dropping it", "BEGIN\n  NEW.embedding        := NULL;\nEND", 0},
		{"a comment naming an assignment", "-- the backfill sets embedding = $2 later\nSELECT 1;", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := servingVectorSQLWrites(tc.sql); len(got) != tc.want {
				t.Errorf("census found %d way(s) %v, want %d", len(got), got, tc.want)
			}
		})
	}
}

const (
	servingWriteFile  = "internal/store/embedding_space.go"
	servingWriteFunc  = "writeServingVectors"
	servingSetConst   = "storeEmbeddingSet"
	servingSourceType = "EmbeddingSource"
	servingSourceFunc = "EmbeddingSourceOf"
	servingSeedFile   = "internal/store/blocks.go"
	servingSeedFunc   = "StoreEmbedding"
	servingSwapFile   = "internal/events/embed_cutover.go"
	servingRenamesVar = "cutoverColumnRenames"
	// servingJoinHole stands for a non-literal operand of a joined string.
	servingJoinHole = " \x00 "
	// servingDataFinding opens the finding of the column name as SQL data.
	servingDataFinding = "names the column as SQL data (EXECUTE format, a document): "
)

// servingDataKnown are the applied migrations (immutable) that name
// 'embedding' as data without writing the column, with how often: the
// status list of a CHECK (113), the alias kinds of a CHECK (162), the index
// columns whose definitions migration 183 compares before it drops an index.
var servingDataKnown = map[string]int{
	"migrations/113_baseline.sql":              1,
	"migrations/162_model_aliases.sql":         1,
	"migrations/183_guard_pending_dropped.sql": 1,
}

var (
	// An assignment to the column: not preceded by a name character (that
	// would be another column, x_embedding), the value after it. := is the
	// PL/pgSQL form.
	servingAssignment = regexp.MustCompile(`(?:^|[^a-z0-9_])embedding\s*:?=\s*`)
	// Values that put no vector there: NULL, or the keep-or-drop form of a
	// content change (InvalidateEmbeddingTx) with exactly one branch.
	servingNullValue      = regexp.MustCompile(`^null\b`)
	servingKeepValue      = regexp.MustCompile(`^case\s+when\s+[^;]*?\s+then\s+embedding\s+end\b`)
	servingWhen           = regexp.MustCompile(`\bwhen\b`)
	servingElse           = regexp.MustCompile(`\belse\b`)
	servingTupleSet       = regexp.MustCompile(`(?:\bset|,)\s*\(([^)]*)\)\s*=`)
	servingInsert         = regexp.MustCompile(`insert\s+into\s+(?:public\.)?context_blocks\b\s*(\([^)]*\))?`)
	servingMerge          = regexp.MustCompile(`\bmerge\s+into\s+(?:public\.)?context_blocks\b`)
	servingCopy           = regexp.MustCompile(`\bcopy\s+(?:public\.)?context_blocks\b`)
	servingRenameOnto     = regexp.MustCompile(`rename\s+column\s+\S+\s+to\s+embedding\b`)
	servingColumnData     = regexp.MustCompile(`'embedding'`)
	servingAliasKind      = regexp.MustCompile(`kind\s*=\s*$`)
	servingPopulateRecord = regexp.MustCompile(`\bjsonb?_populate_record`)
	servingIntoNew        = regexp.MustCompile(`\binto\s+new\.embedding\b`)
	servingColumnWord     = regexp.MustCompile(`\bembedding\b`)
	servingSpaces         = regexp.MustCompile(`\s+`)
	// servingNullAssignment is the dropped form, for the census's proof that
	// it read the sites it knows.
	servingNullAssignment = regexp.MustCompile(`(?:^|[^a-z0-9_])embedding\s*:?=\s*null\b`)
)

// servingNormalize folds SQL text to the form the rules read: comments
// outside string literals removed, identifier quotes dropped, lower case,
// whitespace collapsed.
func servingNormalize(text string) string {
	s := strings.ReplaceAll(servingStripComments(text), `"`, "")
	return servingSpaces.ReplaceAllString(strings.ToLower(s), " ")
}

// servingStripComments removes -- and /* */ comments outside '…' literals
// (a doubled apostrophe inside one closes and reopens it, which reads the
// same). Inside a literal they are text: `title = 'a--b', embedding = $2`
// keeps its assignment.
func servingStripComments(text string) string {
	var b strings.Builder
	quoted := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case quoted:
			b.WriteByte(c)
			quoted = c != '\''
		case c == '\'':
			quoted = true
			b.WriteByte(c)
		case c == '-' && i+1 < len(text) && text[i+1] == '-':
			end := strings.IndexByte(text[i:], '\n')
			if end < 0 {
				return b.String()
			}
			i += end - 1
			b.WriteByte(' ')
		case c == '/' && i+1 < len(text) && text[i+1] == '*':
			end := strings.Index(text[i+2:], "*/")
			if end < 0 {
				return b.String()
			}
			i += end + 3
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// servingVectorSQLWrites names each way text writes a vector into the
// serving column. text is SQL: a migration or a (joined) string literal.
func servingVectorSQLWrites(text string) []string {
	s := servingNormalize(text)
	var out []string
	for _, m := range servingAssignment.FindAllStringIndex(s, -1) {
		value := s[m[1]:]
		keep := servingKeepValue.FindString(value)
		if keep != "" && (len(servingWhen.FindAllString(keep, -1)) != 1 || servingElse.MatchString(keep)) {
			keep = ""
		}
		if !servingNullValue.MatchString(value) && keep == "" {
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
	for _, re := range []struct {
		re   *regexp.Regexp
		what string
	}{
		{servingMerge, "a MERGE into context_blocks"},
		{servingCopy, "a COPY into context_blocks"},
		{servingRenameOnto, "renames a column to embedding"},
		{servingPopulateRecord, "writes a row from a document"},
		{servingIntoNew, "selects into NEW.embedding"},
	} {
		for _, m := range re.re.FindAllString(s, -1) {
			out = append(out, re.what+": "+m)
		}
	}
	for _, m := range servingColumnData.FindAllStringIndex(s, -1) {
		if !servingAliasKind.MatchString(s[:m[0]]) {
			out = append(out, servingDataFinding+servingSnippet(s, max(0, m[0]-40)))
		}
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

// servingJoined flattens a chain of + over strings: the literals' text, a
// hole for every other operand, and the literals it consumed.
func servingJoined(e ast.Expr, lits map[*ast.BasicLit]bool, chains map[*ast.BinaryExpr]bool) (string, bool) {
	switch n := e.(type) {
	case *ast.ParenExpr:
		return servingJoined(n.X, lits, chains)
	case *ast.BinaryExpr:
		if n.Op != token.ADD {
			return servingJoinHole, false
		}
		chains[n] = true
		l, lok := servingJoined(n.X, lits, chains)
		r, rok := servingJoined(n.Y, lits, chains)
		return l + r, lok || rok
	case *ast.BasicLit:
		if n.Kind != token.STRING {
			return servingJoinHole, false
		}
		v, err := strconv.Unquote(n.Value)
		if err != nil {
			return servingJoinHole, false
		}
		lits[n] = true
		return v, true
	}
	return servingJoinHole, false
}

// servingVectorGoWrites names each way a Go file (rel, slash-separated from
// the module root) writes a vector into the serving column, and counts the
// sanctioned and the known harmless sites in seen.
func servingVectorGoWrites(fset *token.FileSet, f *ast.File, rel string, seen map[string]int) []string {
	var out []string
	at := func(pos token.Pos, what string) {
		out = append(out, rel+":"+strconv.Itoa(fset.Position(pos).Line)+": "+what)
	}
	inStore := f.Name.Name == "store"
	// The sanctioned SET list: the value of storeEmbeddingSet in the file of
	// the checked write. Its literal, its declaration and its uses inside the
	// checked write are the one way in.
	sanctioned := map[*ast.BasicLit]bool{}
	renames := map[*ast.BasicLit]bool{}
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
				if rel == servingSwapFile && name.Name == servingRenamesVar && i < len(vs.Values) {
					ast.Inspect(vs.Values[i], func(m ast.Node) bool {
						if lit, ok := m.(*ast.BasicLit); ok {
							renames[lit] = true
						}
						return true
					})
				}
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
	// Where the code may name the SET list or build a source by hand: the
	// checked write, EmbeddingSourceOf, and the seeding form.
	allowedIdent := map[*ast.Ident]bool{}
	allowedSource := map[*ast.CompositeLit]bool{}
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Recv != nil || fd.Body == nil {
			continue
		}
		switch {
		case rel == servingWriteFile && fd.Name.Name == servingWriteFunc:
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == servingSetConst {
					allowedIdent[id] = true
					seen["storeEmbeddingSet used in "+servingWriteFunc]++
				}
				return true
			})
		case rel == servingWriteFile && fd.Name.Name == servingSourceFunc,
			rel == servingSeedFile && fd.Name.Name == servingSeedFunc:
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if cl, ok := n.(*ast.CompositeLit); ok && servingIsSource(cl.Type, inStore) {
					allowedSource[cl] = true
					seen["EmbeddingSource literal in "+fd.Name.Name]++
				}
				return true
			})
		}
	}
	joinedLits := map[*ast.BasicLit]bool{}
	chains := map[*ast.BinaryExpr]bool{}
	scan := func(lit *ast.BasicLit, pos token.Pos, v string) {
		if strings.EqualFold(strings.TrimSpace(v), "embedding") {
			switch {
			case lit != nil && renames[lit]:
				seen[`"embedding" in cutoverColumnRenames`]++
			case rel == "internal/modelalias/registry.go" && v == "embedding": // the alias kind, not a column
			default:
				at(pos, `names the column "embedding" for SQL built at run time`)
			}
			return
		}
		lower := strings.ToLower(v)
		if servingNullAssignment.MatchString(lower) {
			seen["NULL assignment in "+rel]++
		}
		if strings.Contains(lower, "then embedding end") {
			seen["CASE keep assignment in "+rel]++
		}
		for _, w := range servingVectorSQLWrites(v) {
			at(pos, w)
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			if n.Name == servingSetConst && !decls[n] && !allowedIdent[n] {
				at(n.Pos(), "uses storeEmbeddingSet outside "+servingWriteFunc)
			}
		case *ast.CompositeLit:
			if servingIsSource(n.Type, inStore) && !allowedSource[n] {
				at(n.Pos(), "builds an EmbeddingSource by hand — take it from the answering row (EmbeddingSourceOf)")
			}
		case *ast.CallExpr:
			if servingCalls(n.Fun, servingSourceFunc, inStore) && len(n.Args) > 0 && servingMadeUp(n.Args[0]) {
				at(n.Pos(), "takes the source of a row made up on the spot — EmbeddingSourceOf names the row that answered")
			}
			if servingCalls(n.Fun, servingSeedFunc, inStore) {
				at(n.Pos(), "calls the seeding form StoreEmbedding in production code — StoreEmbeddingFrom with EmbeddingSourceOf")
			}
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
		case *ast.BinaryExpr:
			// A string built by + is read as one text, its literals once.
			if n.Op != token.ADD || chains[n] {
				return true
			}
			if v, ok := servingJoined(n, joinedLits, chains); ok {
				scan(nil, n.Pos(), strings.TrimSpace(v))
			}
		case *ast.BasicLit:
			if n.Kind != token.STRING || sanctioned[n] || joinedLits[n] {
				return true
			}
			if v, err := strconv.Unquote(n.Value); err == nil {
				scan(n, n.Pos(), v)
			}
		}
		return true
	})
	return out
}

// servingIsSource reports whether a composite literal's type is
// EmbeddingSource (store.EmbeddingSource outside the package).
func servingIsSource(typ ast.Expr, inStore bool) bool {
	switch t := typ.(type) {
	case *ast.Ident:
		return inStore && t.Name == servingSourceType
	case *ast.SelectorExpr:
		return t.Sel.Name == servingSourceType
	}
	return false
}

// servingMadeUp reports whether e is a composite literal or its address — a
// backend row written into the call instead of the one that answered.
func servingMadeUp(e ast.Expr) bool {
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		e = u.X
	}
	_, ok := e.(*ast.CompositeLit)
	return ok
}

// servingCalls reports whether fun names the function name of this package
// (inside it) or a package's function name (outside it).
func servingCalls(fun ast.Expr, name string, inStore bool) bool {
	switch f := fun.(type) {
	case *ast.Ident:
		return inStore && f.Name == name
	case *ast.SelectorExpr:
		x, ok := f.X.(*ast.Ident)
		return ok && x.Name == "store" && f.Sel.Name == name
	}
	return false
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
