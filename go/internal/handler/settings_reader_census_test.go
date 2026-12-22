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
// runs, webhooks or model keys. The test reads the module with its types and
// finds every read of such a setting's field of config.Config, whatever the
// variable or the parameter is called that holds the configuration or a group
// of it, and every call of a converter of the config package that reads some.
//
// A read is one for the request of a key at its home scope when it is in this
// package, in a function no configuration of a named scope reaches
// (SnapshotForTenant, SnapshotForTenantResolved; handed on as an argument or a
// result). Every other read counts as one beyond the home, the background's
// first: its key has to be on the list, and every key on the list has to have
// one. cmd/ctxd is such a place: the model API takes its configuration there,
// for a model key at the scope of its consumer, which has no home. A read of
// the _global configuration (Snapshot().…, or the one of GlobalScope) is of no
// scope's row. A new file here that takes a named scope's configuration has to
// say below whose it is.
//
// Not seen: a configuration that comes back out of a type of the standard
// library (atomic.Pointer), one kept in a field between two functions of this
// package, and a request of a model key served in this package. A read of the
// settings rows themselves is TestTenantWideKeysAreTheOnesReadPerTenant's.
func TestBeyondHomeKeysAreTheOnesReadBeyondTheHome(t *testing.T) {
	takesNamedScope := map[string]string{
		"internal/handler/webhook_github.go":       "the project's scope: the delivery has no key",
		"internal/handler/settings_scope.go":       "the scope ?scope= names, for the settings API's answer",
		"internal/handler/digest.go":               "the caller's home scope",
		"internal/handler/backfill_owner_floor.go": "the caller's home scope",
	}
	c := readSettingsReaders(t)
	for _, file := range slices.Sorted(maps.Keys(c.named)) {
		if takesNamedScope[file] == "" {
			t.Errorf("%s takes the configuration of a named scope: whose is it, and does a setting read from it reach further than requests of keys homed there (settings.BeyondHome)?", file)
		}
	}
	for file := range takesNamedScope {
		if !c.named[file] {
			t.Errorf("%s takes no configuration of a named scope: the census looks in the wrong place", file)
		}
	}
	// A read by the setting's name: the census sees no key in it.
	if got, want := slices.Sorted(maps.Keys(c.rendered)), []string{"internal/handler/settings.go", "internal/handler/settings_scope.go"}; !slices.Equal(got, want) {
		t.Errorf("config.RenderValue is called in %v, want the settings API's %v alone: read the field, or the census misses the setting", got, want)
	}
	for _, info := range config.Keys() {
		switch files := slices.Sorted(maps.Keys(c.beyond[info.Key])); {
		case info.Tenancy != "tenant-overridable" || info.Key == settings.OptOutKey: // the archive's writer reads its rows in SQL
		case len(files) > 0 && !settings.BeyondHome(info.Key):
			t.Errorf("%s is read in %v, for more than the requests of the keys homed at a scope: put it on the list of settings.BeyondHome, or a key of another tenant homed there sets it", info.Key, files)
		case len(files) == 0 && settings.BeyondHome(info.Key):
			t.Errorf("%s is on the list of settings.BeyondHome, and no code reads it beyond the requests of the keys homed at a scope", info.Key)
		case !c.read[info.Key]:
			t.Errorf("%s: no reader found: the census looks in the wrong place", info.Key)
		}
	}
}

// settingsReaders are the reads of the settings a tenant can set. A file is
// its path below the module.
type settingsReaders struct {
	beyond   map[string]map[string]bool // key → the files that read it beyond the home
	read     map[string]bool            // the keys read anywhere
	named    map[string]bool            // the files of this package that take a named scope's configuration
	rendered map[string]bool            // the files that read a setting by its name (config.RenderValue)
}

// handlerFunc is a function of this package: the keys it reads, whether it
// takes a named scope's configuration, the functions it hands a configuration
// to and the ones it gets one from.
type handlerFunc struct {
	file       string
	reads      map[string]bool
	named      bool
	gives, got []*types.Func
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
	keyOf, groups := map[types.Object]string{}, map[types.Object]bool{}
	tenantFields(cfg, keyOf, groups)
	converts := settingConverters(m, conf, keyOf)

	c := settingsReaders{beyond: map[string]map[string]bool{}, read: map[string]bool{}, named: map[string]bool{}, rendered: map[string]bool{}}
	beyond := func(key, file string) {
		if c.beyond[key] == nil {
			c.beyond[key] = map[string]bool{}
		}
		c.beyond[key][file] = true
	}
	// carries: a value of typ is a configuration or a group of one that holds
	// such settings.
	carries := func(typ types.Type) bool {
		if tuple, ok := typ.(*types.Tuple); ok && tuple.Len() > 0 {
			typ = tuple.At(0).Type()
		}
		if p, ok := typ.(*types.Pointer); ok {
			typ = p.Elem()
		}
		n, ok := typ.(*types.Named)
		return ok && groups[n.Obj()]
	}
	// taken is the name of the method that hands out the configuration x reads
	// from, "" when x does not start at such a call. The one of GlobalScope is
	// that of Snapshot.
	var taken func(tp *typedPackage, x ast.Expr) string
	taken = func(tp *typedPackage, x ast.Expr) string {
		switch x := ast.Unparen(x).(type) {
		case *ast.SelectorExpr:
			return taken(tp, x.X)
		case *ast.CallExpr:
			if sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr); ok && carries(tp.info.TypeOf(x)) {
				if n := len(x.Args); n > 0 && strings.HasSuffix(types.ExprString(x.Args[n-1]), "GlobalScope") {
					return "Snapshot"
				}
				return sel.Sel.Name
			}
		}
		return ""
	}

	own := map[*types.Func]*handlerFunc{}
	for _, dir := range moduleDirs(t) {
		if dir == "internal/config" {
			continue
		}
		tp := m.check(t, dir)
		for _, file := range tp.files {
			name := dir + "/" + filepath.Base(m.fset.Position(file.Pos()).Filename)
			for _, decl := range file.Decls {
				// Outside this package, and in it outside a function, a read is
				// one beyond the home.
				var f *handlerFunc
				if fd, ok := decl.(*ast.FuncDecl); ok && dir == "internal/handler" {
					f = &handlerFunc{file: name, reads: map[string]bool{}}
					own[tp.info.Defs[fd.Name].(*types.Func)] = f
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.CallExpr:
						if f == nil {
							break
						}
						if strings.HasPrefix(taken(tp, n), "SnapshotForTenant") {
							f.named, c.named[name] = true, true
						}
						fn := tp.callee(n)
						if fn == nil || fn.Pkg() != tp.pkg {
							break
						}
						if carries(tp.info.TypeOf(n)) {
							f.got = append(f.got, fn)
						}
						if slices.ContainsFunc(n.Args, func(arg ast.Expr) bool { return carries(tp.info.TypeOf(arg)) }) {
							f.gives = append(f.gives, fn)
						}
					case *ast.SelectorExpr:
						if fn, ok := tp.info.Uses[n.Sel].(*types.Func); ok && fn.Pkg() == conf.pkg && fn.Name() == "RenderValue" {
							c.rendered[name] = true
						}
						for key := range readBy(tp, n, keyOf, converts) {
							c.read[key] = true
							switch {
							case taken(tp, n.X) == "Snapshot":
							case f != nil:
								f.reads[key] = true
							default:
								beyond(key, name)
							}
						}
					}
					return true
				})
			}
		}
	}

	// A named scope's configuration goes on with the calls that hand it over.
	for again := true; again; {
		again = false
		reach := func(f *handlerFunc) {
			if f != nil && !f.named {
				f.named, again = true, true
			}
		}
		for _, f := range own {
			if f.named {
				for _, fn := range f.gives {
					reach(own[fn])
				}
			} else if slices.ContainsFunc(f.got, func(fn *types.Func) bool { return own[fn] != nil && own[fn].named }) {
				reach(f)
			}
		}
	}
	for _, f := range own {
		if f.named {
			for key := range f.reads {
				beyond(key, f.file)
			}
		}
	}
	return c
}

// settingConverters are the functions of the config package that read settings
// a tenant can set, with the keys, those of the functions they call included.
// The validation reads every value and hands on none.
func settingConverters(m *moduleTypes, conf *typedPackage, keyOf map[types.Object]string) map[*types.Func]map[string]bool {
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
					var keys map[string]bool
					switch n := n.(type) {
					case *ast.SelectorExpr:
						keys = readBy(conf, n, keyOf, converts)
					case *ast.Ident:
						called, _ := conf.info.Uses[n].(*types.Func)
						keys = converts[called]
					}
					for key := range keys {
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
	return converts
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
// settings a tenant can set, those of the structs in it included, to keyOf, and
// the types that hold them to groups.
func tenantFields(typ *types.Named, keyOf map[types.Object]string, groups map[types.Object]bool) {
	st, ok := typ.Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i := range st.NumFields() {
		tag := reflect.StructTag(st.Tag(i))
		if key := tag.Get("key"); key != "" && tag.Get("tenancy") == "tenant-overridable" {
			keyOf[st.Field(i)] = key
			groups[typ.Obj()] = true
		}
		if n, ok := st.Field(i).Type().(*types.Named); ok && n.Obj().Pkg() == typ.Obj().Pkg() {
			tenantFields(n, keyOf, groups)
			groups[typ.Obj()] = groups[typ.Obj()] || groups[n.Obj()]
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
