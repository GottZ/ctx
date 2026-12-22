package handler

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
)

// TestBeyondHomeKeysAreTheOnesReadBeyondTheHome: a setting a tenant can set
// (tenancy:"tenant-overridable") of which a row counts for more than the
// requests of the keys homed at its scope has to be on settings.BeyondHome, or
// a key of another tenant homed there sets it for that tenant's background
// runs, webhooks or other keys. The test reads the module with its types and
// finds every read of such a setting's field of config.Config, whatever the
// variable or the parameter is called that holds the configuration or a group
// of it, and every call of a converter of the config package that reads some.
//
// A read is one of a request's own configuration when it is in this package or
// in cmd/ctxd, in a file that takes no configuration of a named scope
// (SnapshotForTenant, SnapshotForTenantResolved). Every other read counts as
// one beyond the home, the background's first: its key has to be on the list,
// and every key on the list has to have one. A read of the _global
// configuration (Snapshot().…) is of no scope's row. A new file here that
// takes a named scope's configuration has to say below whose it is.
//
// A read of the settings rows themselves is TestTenantWideKeysAreTheOnesReadPerTenant's.
func TestBeyondHomeKeysAreTheOnesReadBeyondTheHome(t *testing.T) {
	takesNamedScope := map[string]string{
		"internal/handler/webhook_github.go":        "the project's scope: the delivery has no key",
		"internal/handler/settings_scope.go":        "the scope ?scope= names, for the settings API's answer",
		"internal/handler/digest.go":                "the caller's home scope",
		"internal/handler/backfill_owner_floor.go":  "the caller's home scope",
		"internal/handler/embed_migration_probe.go": "_global",
	}
	c := readSettingsReaders(t)
	for _, file := range slices.Sorted(maps.Keys(c.named)) {
		if c.requests(file) && takesNamedScope[file] == "" {
			t.Errorf("%s takes the configuration of a named scope: whose is it, and does a setting read from it reach further than requests of keys homed there (settings.BeyondHome)?", file)
		}
	}
	for file := range takesNamedScope {
		if !c.named[file] {
			t.Errorf("%s takes no configuration of a named scope: the census looks in the wrong place", file)
		}
	}

	beyond := map[string][]string{}
	for key, files := range c.files {
		for _, file := range slices.Sorted(maps.Keys(files)) {
			if !c.requests(file) || c.named[file] {
				beyond[key] = append(beyond[key], file)
			}
		}
	}
	for _, info := range config.Keys() {
		switch files := beyond[info.Key]; {
		case info.Tenancy != "tenant-overridable" || info.Key == settings.OptOutKey: // the archive's writer reads its rows in SQL
		case len(files) > 0 && !settings.BeyondHome(info.Key):
			t.Errorf("%s is read in %v, for more than the requests of the keys homed at a scope: put it on the list of settings.BeyondHome, or a key of another tenant homed there sets it", info.Key, files)
		case len(files) == 0 && settings.BeyondHome(info.Key):
			t.Errorf("%s is on the list of settings.BeyondHome, and no code reads it beyond the requests of the keys homed at a scope", info.Key)
		case c.files[info.Key] == nil && !c.global[info.Key]:
			t.Errorf("%s: no reader found: the census looks in the wrong place", info.Key)
		}
	}
}

// settingsReaders are the reads of the settings a tenant can set, by file
// (path below the module).
type settingsReaders struct {
	files  map[string]map[string]bool // key → the files that read it
	global map[string]bool            // the keys read from the _global configuration
	named  map[string]bool            // the files that take a named scope's configuration
}

// requests reports whether file serves requests: it reads the configuration of
// the caller's home scope unless it names another one (named).
func (c settingsReaders) requests(file string) bool {
	return strings.HasPrefix(file, "internal/handler/") || strings.HasPrefix(file, "cmd/ctxd/")
}

const modulePath = "github.com/GottZ/ctx/"

func readSettingsReaders(t *testing.T) settingsReaders {
	t.Helper()
	m := &moduleTypes{fset: token.NewFileSet(), pkgs: map[string]*typedPackage{}}
	conf := m.check(t, "internal/config")
	cfg, _ := conf.pkg.Scope().Lookup("Config").Type().(*types.Named)
	if cfg == nil {
		t.Fatal("internal/config has no type Config")
	}
	keyOf := map[types.Object]string{}
	tenantFields(cfg, keyOf)

	c := settingsReaders{files: map[string]map[string]bool{}, global: map[string]bool{}, named: map[string]bool{}}
	isConfig := func(typ types.Type) bool {
		if tuple, ok := typ.(*types.Tuple); ok && tuple.Len() > 0 {
			typ = tuple.At(0).Type()
		}
		p, ok := typ.(*types.Pointer)
		return ok && types.Identical(p.Elem(), cfg)
	}
	// taken is the name of the method that hands out the configuration x reads
	// from, "" when x does not start at such a call.
	var taken func(tp *typedPackage, x ast.Expr) string
	taken = func(tp *typedPackage, x ast.Expr) string {
		switch x := ast.Unparen(x).(type) {
		case *ast.SelectorExpr:
			return taken(tp, x.X)
		case *ast.CallExpr:
			if sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr); ok && isConfig(tp.info.TypeOf(x)) {
				return sel.Sel.Name
			}
		}
		return ""
	}

	// The converters of the config package: what each of them reads, those it
	// calls included. The validation reads every value and hands on none.
	converts := map[*types.Func]map[string]bool{}
	for again := true; again; {
		again = false
		for _, file := range conf.files {
			if filepath.Base(m.fset.Position(file.Pos()).Filename) == "validate.go" {
				continue
			}
			for _, decl := range file.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				fn := conf.info.Defs[fd.Name].(*types.Func)
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					for key := range readBy(conf, sel, keyOf, converts) {
						if converts[fn] == nil {
							converts[fn] = map[string]bool{}
						}
						again = again || !converts[fn][key]
						converts[fn][key] = true
					}
					return true
				})
			}
		}
	}

	for _, dir := range moduleDirs(t) {
		if dir == "internal/config" {
			continue
		}
		tp := m.check(t, dir)
		for _, file := range tp.files {
			name := dir + "/" + filepath.Base(m.fset.Position(file.Pos()).Filename)
			ast.Inspect(file, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && strings.HasPrefix(taken(tp, call), "SnapshotForTenant") {
					c.named[name] = true
				}
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				for key := range readBy(tp, sel, keyOf, converts) {
					if taken(tp, sel.X) == "Snapshot" {
						c.global[key] = true
						continue
					}
					if c.files[key] == nil {
						c.files[key] = map[string]bool{}
					}
					c.files[key][name] = true
				}
				return true
			})
		}
	}
	return c
}

// readBy are the keys sel reads: the setting's own when sel is its field, those
// of a converter of the config package when sel names one.
func readBy(tp *typedPackage, sel *ast.SelectorExpr, keyOf map[types.Object]string, converts map[*types.Func]map[string]bool) map[string]bool {
	obj := tp.info.Uses[sel.Sel]
	if s := tp.info.Selections[sel]; s != nil {
		obj = s.Obj()
	}
	if key, ok := keyOf[obj]; ok {
		return map[string]bool{key: true}
	}
	if fn, ok := obj.(*types.Func); ok {
		return converts[fn]
	}
	return nil
}

// tenantFields adds the fields of typ, a struct of the config package, that are
// settings a tenant can set, those of the structs in it included.
func tenantFields(typ types.Type, keyOf map[types.Object]string) {
	st, ok := typ.Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i := range st.NumFields() {
		tag := reflect.StructTag(st.Tag(i))
		if key := tag.Get("key"); key != "" && tag.Get("tenancy") == "tenant-overridable" {
			keyOf[st.Field(i)] = key
		}
		if n, ok := st.Field(i).Type().(*types.Named); ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == modulePath+"internal/config" {
			tenantFields(n, keyOf)
		}
	}
}

// builtFile reports whether the Go file at name is part of this build and no test.
func builtFile(name string) (bool, error) {
	if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
		return false, nil
	}
	return build.Default.MatchFile(filepath.Dir(name), filepath.Base(name))
}

// moduleDirs are the directories of the module that hold a package of this
// build, below internal and cmd.
func moduleDirs(t *testing.T) []string {
	t.Helper()
	var dirs []string
	for _, root := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join("../..", root), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if built, err := builtFile(p); err != nil || !built {
				return err
			}
			dir, err := filepath.Rel("../..", filepath.Dir(p))
			if dir = filepath.ToSlash(dir); !slices.Contains(dirs, dir) {
				dirs = append(dirs, dir)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return dirs
}

// moduleTypes type-checks packages of the module from their source. A package
// of the module resolves to its own types wherever it is imported; every other
// import is an empty stand-in, and what depends on one stays untyped.
type moduleTypes struct {
	fset *token.FileSet
	pkgs map[string]*typedPackage
	err  error
}

func (m *moduleTypes) check(t *testing.T, dir string) *typedPackage {
	t.Helper()
	if _, err := m.Import(modulePath + dir); err != nil || m.err != nil {
		t.Fatalf("type-check %s: %v %v", dir, err, m.err)
	}
	return m.pkgs[dir]
}

// Import implements types.Importer.
func (m *moduleTypes) Import(importPath string) (*types.Package, error) {
	dir, own := strings.CutPrefix(importPath, modulePath)
	if !own {
		p := types.NewPackage(importPath, path.Base(importPath))
		p.MarkComplete()
		return p, nil
	}
	if tp := m.pkgs[dir]; tp != nil {
		return tp.pkg, nil
	}
	tp := &typedPackage{fset: m.fset, info: &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{}, Types: map[ast.Expr]types.TypeAndValue{}}}
	names, err := filepath.Glob(filepath.Join("../..", dir, "*.go"))
	for _, name := range names {
		built, matchErr := builtFile(name)
		if err = cmp.Or(err, matchErr); err != nil || !built {
			continue
		}
		file, parseErr := parser.ParseFile(m.fset, name, nil, parser.SkipObjectResolution)
		err = parseErr
		tp.files = append(tp.files, file)
	}
	if err == nil && len(tp.files) == 0 {
		err = fmt.Errorf("%s holds no Go file of this build", dir)
	}
	if err != nil {
		m.err = cmp.Or(m.err, err)
		return nil, err
	}
	conf := types.Config{Importer: m, Error: func(error) {}}
	tp.pkg, _ = conf.Check(importPath, m.fset, tp.files, tp.info)
	m.pkgs[dir] = tp
	return tp.pkg, nil
}
